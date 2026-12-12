package phone

import (
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mevdschee/websip-server/internal/audio"
	"github.com/mevdschee/websip-server/internal/rtp"
	"github.com/mevdschee/websip-server/internal/sdp"
	"github.com/mevdschee/websip-server/internal/sip"
)

// The payload numbers offered. The static ones are fixed by RFC 3551; the two
// dynamic ones are the values every softphone happens to use, which makes a
// packet capture easier to read.
const (
	opusPayload         uint8 = 111
	dtmfPayload         uint8 = 101
	pcmuPayload         uint8 = 0
	pcmaPayload         uint8 = 8
	comfortNoisePayload uint8 = 13
)

// codecChoice is what the two ends settled on.
type codecChoice struct {
	name   string
	pt     uint8
	dtmfPT uint8
}

// call is one telephone call: the dialog, the audio port, and the codec the
// two ends agreed on. A phone holds at most one, whichever account it came in
// on, because there is one microphone and one earpiece at this end of it.
type call struct {
	ln  *line
	sip *sip.Call
	rtp *rtp.Session

	// d is the browser carrying the audio. It is nil for an incoming call
	// until somebody answers, because until then the call is in front of every
	// browser on the account and none of them owns it.
	dmu sync.Mutex
	d   *Device

	// answer is built when the offer arrives and read when the browser picks
	// up, which is why an incoming call can be answered in one message.
	answer []byte

	inbound bool
	number  string
	name    string

	mu      sync.Mutex
	codec   codecChoice
	state   string // incoming, calling, ringing, early, up
	flowing bool   // audio has somewhere to go

	// The browser counts loss from gaps in the sequence, so the far end's own
	// numbering is carried across rather than replaced. RTP wraps at 16 bits
	// and the browser's field is 32, so the wraps are counted here.
	seqMu   sync.Mutex
	seqHigh uint32
	lastSeq uint16
	seenSeq bool

	// And the browser's numbering of what it sends, which decides where in
	// the outgoing stream each frame belongs.
	in inbound

	sentFirst  bool
	closeOnce  sync.Once
	finishOnce sync.Once
}

// pending is an incoming call with no page open to take it. The caller has
// been told we are ringing and the handsets have been pushed; what happens
// next is either a browser arriving to answer, or the timer giving up.
type pending struct {
	call  *sip.Call
	offer []byte
	timer *time.Timer
}

// device is the browser carrying this call, or nil while it is still ringing
// on all of them.
func (c *call) device() *Device {
	c.dmu.Lock()
	defer c.dmu.Unlock()
	return c.d
}

// claim gives an incoming call to the first browser that answers it. The rest
// are told it went elsewhere.
func (c *call) claim(d *Device) bool {
	c.dmu.Lock()
	if c.d != nil {
		c.dmu.Unlock()
		return false
	}
	c.d = d
	c.dmu.Unlock()
	return true
}

func (p *pending) stop() {
	if p.timer != nil {
		p.timer.Stop()
	}
}

func (c *call) setState(state string) {
	c.mu.Lock()
	c.state = state
	c.mu.Unlock()
}

func (c *call) current() (codecChoice, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.codec, c.flowing
}

func (c *call) describe() (state, codec string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state, c.codec.name
}

// message is what one browser is told about this call. The account id and the
// label are that browser's own: with a shared registration each of them dials
// by its own index and may call the account something different.
func (c *call) message(d *Device) callMsg {
	state, codec := c.describe()
	m := callMsg{
		Type: "call", State: state,
		Number: c.number, Name: c.name, Codec: codec,
	}
	if a := d.acctFor(c.ln); a != nil {
		m.Account, m.Label = a.id, a.label()
	} else {
		m.Label = c.ln.acct.Label()
	}
	return m
}

func (c *call) remoteString() string {
	if a := c.rtp.Remote(); a != nil {
		return a.String()
	}
	return ""
}

// close takes the audio down. The dialog is the caller's to end.
func (c *call) close() {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.flowing = false
		c.mu.Unlock()
		c.rtp.Close()
	})
}

func (c *call) hangup(reason string) {
	c.ln.log.Info("sip: hanging up", "reason", reason)
	if c.sip != nil {
		c.sip.Hangup()
	}
	c.finish(reason)
}

// finish takes the call down at this end and tells whoever was on it, or, for
// a call nobody had answered yet, everybody it was ringing. Every way a call
// can end goes through here, so none of them can forget to say so.
func (c *call) finish(reason string) {
	c.finishOnce.Do(func() {
		c.close()
		if d := c.device(); d != nil {
			d.mu.Lock()
			if d.call == c {
				d.call = nil
			}
			d.mu.Unlock()
			d.send(callMsg{Type: "call", State: "idle", Detail: reason})
			return
		}
		for _, d := range c.ln.devices() {
			d.send(callMsg{Type: "call", State: "idle", Detail: reason})
		}
	})
}

// ---------------------------------------------------- what the page asks ---

// dial places a call from one of this browser's accounts.
func (d *Device) dial(accountID, target string) {
	target = strings.TrimSpace(target)
	if target == "" {
		return
	}
	a := d.account(accountID)
	if a == nil || !a.ln.Load().usable() {
		d.note("there is no account here that can place a call")
		return
	}
	l := a.ln.Load()
	d.mu.Lock()
	onCall := d.call != nil
	d.mu.Unlock()
	if onCall {
		d.note("this phone is already on a call")
		return
	}
	if l.busy() {
		// Somebody else on this account got there first, which with a shared
		// registration is a thing that can now happen.
		d.note("that line is already on a call")
		return
	}
	ph := l.phone()
	if ph == nil {
		d.note("that account is not up")
		return
	}

	sess, err := d.m.openMedia(l)
	if err != nil {
		l.log.Info("sip: could not open a media port", "err", err)
		d.note("there is no free audio port on this server")
		return
	}
	c := &call{
		ln: l, d: d, rtp: sess, number: target, state: "calling",
		// Offer everything, and let the far end pick. Opus first, because
		// then nothing anywhere touches the audio.
		codec: codecChoice{name: audio.CodecOpus, pt: opusPayload, dtmfPT: dtmfPayload},
	}
	sc, err := ph.Dial(target, l.offer(d.m.hostFor(l, sess), sess.Port()))
	if err != nil {
		sess.Close()
		l.log.Info("sip: could not place the call", "target", target, "err", err)
		d.note(err.Error())
		return
	}
	c.sip = sc
	if !l.adopt(c) {
		// The far end had already refused by the time the dial returned, so
		// there is nothing to put in front of anybody; the ending is reported.
		return
	}
	l.log.Info("sip: dialling", "target", target)
	c.report()
}

// answer picks up the call ringing on this browser. With a shared account it
// may be ringing on several, and only the first one through here gets it.
func (d *Device) answer() {
	c := d.ringing()
	if c == nil {
		return
	}
	if !c.claim(d) {
		d.send(callMsg{Type: "call", State: "idle",
			Detail: "answered on another device"})
		return
	}
	d.mu.Lock()
	d.call = c
	d.mu.Unlock()

	c.setState("up")
	c.mu.Lock()
	c.flowing = true
	c.mu.Unlock()
	c.sip.Answer(c.answer)
	_, codec := c.describe()
	c.ln.log.Info("sip: a browser picked up", "codec", codec, "phone", short(d.id))
	// Everybody else on the account stops ringing, because it has been taken.
	c.tellOthers(d, "answered on another device")
	c.report()
}

// ringing is the call being offered to this browser, if there is one.
func (d *Device) ringing() *call {
	d.mu.Lock()
	if d.call != nil {
		d.mu.Unlock()
		return nil
	}
	accounts := append([]*acct(nil), d.accounts...)
	d.mu.Unlock()
	for _, a := range accounts {
		if a.ln.Load() == nil {
			continue
		}
		a.ln.Load().mu.Lock()
		c := a.ln.Load().call
		a.ln.Load().mu.Unlock()
		if c == nil || c.device() != nil {
			continue
		}
		if state, _ := c.describe(); state == "incoming" {
			return c
		}
	}
	return nil
}

// hangup is the red key, whichever end the call came from.
func (d *Device) hangup() {
	d.mu.Lock()
	c := d.call
	d.mu.Unlock()
	if c != nil {
		c.hangup("the browser hung up")
		return
	}
	// Not on a call, so this is refusing one that is ringing. The account is
	// shared, so refusing it here only takes this browser out of the ring.
	if r := d.ringing(); r != nil {
		r.decline(d)
	}
}

// digits sends the tones an IVR asks for.
func (d *Device) digits(digits string) {
	d.mu.Lock()
	c := d.call
	d.mu.Unlock()
	if c == nil {
		return
	}
	if chosen, _ := c.current(); chosen.dtmfPT != 0 {
		c.rtp.DTMF(digits)
		c.ln.log.Info("sip: sent keypad tones", "digits", digits)
		return
	}
	// Nothing was negotiated for tones in the audio stream, so ask the far end
	// to take them out of band instead.
	if ph := c.ln.phone(); ph != nil {
		ph.DTMFInfo(digits)
		c.ln.log.Info("sip: sent keypad tones as SIP INFO", "digits", digits)
	}
}

// toCall takes a packet the browser encoded and puts it on the wire.
func (d *Device) toCall(pkt audio.Packet) {
	d.mu.Lock()
	c := d.call
	d.mu.Unlock()
	if c == nil {
		return
	}
	c.fromBrowser(pkt)
}

// callFor finds the call a SIP event belongs to, or nil if it is about one
// this line has already let go of.
func (l *line) callFor(sc *sip.Call) *call {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.call != nil && l.call.sip == sc {
		return l.call
	}
	return nil
}

// report tells everybody who should know where the call stands: the browser
// carrying it, or every browser it is ringing on.
func (c *call) report() {
	if d := c.device(); d != nil {
		d.send(c.message(d))
		return
	}
	for _, d := range c.ln.devices() {
		if d.free() {
			d.send(c.message(d))
		}
	}
}

// tellOthers puts every browser but one back on the hook.
func (c *call) tellOthers(keep *Device, reason string) {
	for _, d := range c.ln.devices() {
		if d == keep {
			continue
		}
		d.send(callMsg{Type: "call", State: "idle", Detail: reason})
	}
}

// decline takes one browser out of the ring without ending the call, so a
// shared account goes on ringing everywhere else.
func (c *call) decline(d *Device) {
	c.ln.log.Info("sip: a browser declined the call", "phone", short(d.id))
	d.send(callMsg{Type: "call", State: "idle", Detail: "declined here"})
}

// reportIdle tells this browser there is no call, which it needs after one it
// was not the one to answer.
func (d *Device) reportIdle() {
	d.send(callMsg{Type: "call", State: "idle"})
}

// ------------------------------------------------------- a call arriving ---

// incoming decides who, if anybody, a call can be put in front of.
func (l *line) incoming(sc *sip.Call, offer []byte) {
	if l.busy() {
		// One registration, one call. A second is refused rather than silently
		// taken, because a call answered by nobody is worse than a caller who
		// hears the tone and rings back.
		l.log.Info("sip: a call arrived while this account was busy")
		sc.Reject(486, "")
		return
	}

	// Whether there is anything here that can carry this call is settled
	// before anybody is woken, so a call that was never going to work is
	// refused where it stands rather than lighting up telephones on its way
	// to failing.
	session, stream, choice, ok := l.choose(sc, offer)
	if !ok {
		return
	}

	// The push goes out even when a page is open. On a handset a page that is
	// not the thing on screen is asleep within seconds, and a sleeping page
	// cannot make a sound; the notification is what puts the call in front of
	// somebody.
	reached := l.wake(sc)

	// Every browser on this account that is open and not already on a call.
	var free []*Device
	for _, d := range l.devices() {
		if d.free() {
			free = append(free, d)
		}
	}
	if len(free) == 0 {
		l.hold(sc, offer, reached)
		return
	}
	l.ring(sc, session, stream, choice, free)
}

// choose reads the caller's session description and settles on a codec,
// refusing the call itself when there is nothing in it that can be carried.
func (l *line) choose(sc *sip.Call, offer []byte) (
	session *sdp.Session, stream sdp.Media, choice codecChoice, ok bool) {
	var err error
	if session, err = sdp.Parse(offer); err != nil {
		l.log.Info("sip: could not read the caller's session description", "err", err)
		sc.Reject(488, "")
		return
	}
	if stream, ok = session.Audio(); !ok {
		sc.Reject(488, "")
		return
	}
	if choice, ok = chooseCodec(stream, codecsOf(l.acct)); !ok {
		l.log.Info("sip: no codec in common with the caller", "offered", offeredNames(stream))
		l.trace("refused a call: no codec in common, it offered " + offeredNames(stream))
		sc.Reject(488, "")
		return
	}
	return session, stream, choice, true
}

// wake notifies every browser on this account and reports how many it went to.
// The account's name goes with the caller id, because a person with more than
// one line needs to know which of them is ringing, and each browser is told
// the name it gave the account itself.
func (l *line) wake(sc *sip.Call) int {
	p := l.m.cfg.Pusher
	if p == nil {
		return 0
	}
	reached := 0
	for _, d := range l.devices() {
		name := l.acct.Label()
		if a := d.acctFor(l); a != nil {
			name = a.label()
		}
		reached += p.Ring(d.id, sc.Remote.Display, sc.Remote.URI.User, name)
	}
	if reached == 0 {
		// Worth a line of its own. A telephone that is silent because nobody
		// ever subscribed looks exactly like one that is silent because the
		// push was refused, and only one of them is this server's doing.
		l.log.Info("push: nobody is subscribed to this account, so nothing was sent")
	}
	return reached
}

// hold keeps a call ringing while the handsets that were pushed come back to
// take it. Nothing is answered and no audio port is opened: this is the caller
// hearing ringback while a telephone in somebody's pocket lights up.
func (l *line) hold(sc *sip.Call, offer []byte, reached int) {
	if reached == 0 {
		// Every page is gone and there is no way to reach any of them, which
		// from the caller's side is the same as being out.
		sc.Reject(480, "")
		return
	}
	l.mu.Lock()
	if l.call != nil || l.pending != nil {
		l.mu.Unlock()
		sc.Reject(486, "")
		return
	}
	wait := l.m.cfg.RingWait
	l.pending = &pending{
		call: sc, offer: offer,
		timer: time.AfterFunc(wait, func() { l.giveUp(sc) }),
	}
	l.mu.Unlock()

	l.log.Info("sip: nobody is here, waking the handsets",
		"from", sc.Remote.URI.User, "pushed", reached, "wait", wait)
	sc.Ring()

	// A page may have opened between the check above and the note being left
	// here, in which case there is nobody coming to read it. Both ends of that
	// race take the call out from under the lock, so only one of them gets it.
	for _, d := range l.devices() {
		if d.free() {
			l.resume()
			return
		}
	}
}

// giveUp is the held call running out of time. A caller listening to ringback
// that nobody is going to answer should be told so, rather than left there.
func (l *line) giveUp(sc *sip.Call) {
	l.mu.Lock()
	p := l.pending
	if p == nil || p.call != sc {
		l.mu.Unlock()
		return
	}
	l.pending = nil
	l.mu.Unlock()
	l.log.Info("sip: nobody came to the telephone")
	sc.Reject(480, "")
}

// resume picks up a held call, now that there is a page to answer it.
func (l *line) resume() {
	l.mu.Lock()
	p := l.pending
	l.pending = nil
	l.mu.Unlock()
	if p == nil {
		return
	}
	p.stop()

	var free []*Device
	for _, d := range l.devices() {
		if d.free() {
			free = append(free, d)
		}
	}
	if len(free) == 0 {
		// Whoever it was has gone again. Put the note back and let the timer
		// that is no longer running be replaced by the caller giving up.
		l.mu.Lock()
		if l.call == nil && l.pending == nil {
			wait := l.m.cfg.RingWait
			l.pending = &pending{call: p.call, offer: p.offer,
				timer: time.AfterFunc(wait, func() { l.giveUp(p.call) })}
		}
		l.mu.Unlock()
		return
	}
	l.log.Info("sip: a handset came back to a call that was still ringing")
	session, stream, choice, ok := l.choose(p.call, p.offer)
	if !ok {
		return
	}
	l.ring(p.call, session, stream, choice, free)
}

// ring puts an incoming call in front of every browser that could take it,
// which is what makes them ring. The first one to answer gets it.
func (l *line) ring(sc *sip.Call, session *sdp.Session, stream sdp.Media,
	choice codecChoice, free []*Device) {
	sess, err := l.m.openMedia(l)
	if err != nil {
		l.log.Info("sip: could not open a media port", "err", err)
		sc.Reject(503, "")
		return
	}
	c := &call{
		ln: l, sip: sc, rtp: sess, codec: choice,
		inbound: true, state: "incoming",
		number: sc.Remote.URI.User, name: sc.Remote.Display,
	}
	sess.SetDTMFPayload(choice.dtmfPT)
	c.pointAt(session, stream)

	// The answer goes out when a browser picks up, but it has to be built now,
	// while the offer that shaped it is in hand.
	c.answer = sdp.Offer{
		Address:   l.m.hostFor(l, sess),
		Port:      sess.Port(),
		SessionID: uint64(sess.Port()),
		Version:   1,
		Formats:   answerFormats(choice),
		Ptime:     l.m.cfg.Audio.FrameMs,
	}.Build()

	if !l.adopt(c) {
		return // the caller gave up while we were getting ready
	}
	l.log.Info("sip: ringing", "from", sc.Remote.URI.User,
		"codec", choice.name, "phones", len(free))
	sc.Ring()
	for _, d := range free {
		d.send(c.message(d))
	}
}

// adopt makes a call this line's one call and starts its audio.
//
// It reports false when the call ended while this was being set up, which is
// not as unlikely as it sounds: a switch that refuses a number answers before
// the dial that asked has returned.
func (l *line) adopt(c *call) bool {
	l.mu.Lock()
	over := c.sip != nil && l.endedEarly == c.sip.ID
	l.endedEarly = ""
	if over {
		l.mu.Unlock()
		l.log.Info("sip: the call was over before it reached a phone")
		c.close()
		return false
	}
	if l.call != nil {
		l.mu.Unlock()
		c.close()
		return false
	}
	l.call = c
	l.mu.Unlock()

	if d := c.device(); d != nil {
		d.mu.Lock()
		d.call = c
		d.mu.Unlock()
	}
	go c.rtp.Receive(c.fromNetwork)
	return true
}

// ended is the dialog finishing, from either end.
func (l *line) ended(sc *sip.Call, reason string) {
	l.mu.Lock()
	c := l.call
	attached := c != nil && c.sip == sc
	if p := l.pending; p != nil && p.call == sc {
		// The caller gave up while the handsets were still being woken.
		p.stop()
		l.pending = nil
	}
	if attached {
		l.call = nil
	} else {
		l.endedEarly = sc.ID
	}
	l.mu.Unlock()

	l.log.Info("sip: call ended", "reason", reason, "attached", attached)
	l.trace("call ended: " + reason)
	if attached {
		c.finish(reason)
	}
}

// ---------------------------------------------------------------- media ----

func (m *Manager) openMedia(l *line) (*rtp.Session, error) {
	var bind net.IP
	if ph := l.phone(); ph != nil {
		bind = ph.LocalIP()
	}
	return rtp.Listen(bind, m.cfg.RTPLow, m.cfg.RTPHigh)
}

// hostFor is the address to put in a session description: where the far end
// should send its audio.
func (m *Manager) hostFor(l *line, sess *rtp.Session) string {
	if h := m.cfg.PublicHost; h != "" {
		if host, _, err := net.SplitHostPort(h); err == nil {
			return host
		}
		return h
	}
	if ph := l.phone(); ph != nil {
		if h := ph.MediaHost(); h != "" {
			return h
		}
	}
	if ip := sess.LocalIP(); ip != nil && !ip.IsUnspecified() {
		return ip.String()
	}
	return "127.0.0.1"
}

// applyAnswer reads the far end's description and points the audio at it.
func (c *call) applyAnswer(answer []byte) bool {
	session, err := sdp.Parse(answer)
	if err != nil {
		c.ln.log.Info("sip: could not read the answer", "err", err)
		return false
	}
	stream, ok := session.Audio()
	if !ok || stream.Port == 0 {
		return false
	}
	// The answer names exactly one codec: whichever of ours it accepted.
	choice, ok := chooseCodec(stream, codecsOf(c.ln.acct))
	if !ok {
		c.ln.log.Info("sip: the answer chose a codec we cannot carry",
			"chosen", offeredNames(stream))
		return false
	}
	c.mu.Lock()
	c.codec, c.flowing = choice, true
	c.mu.Unlock()
	c.rtp.SetDTMFPayload(choice.dtmfPT)
	c.pointAt(session, stream)
	return true
}

// pointAt aims the RTP session at the address in a description. The first
// packet that actually arrives may correct it, which is what gets audio
// through a NAT that rewrote the address on the way out.
func (c *call) pointAt(session *sdp.Session, stream sdp.Media) {
	host := session.ConnectionAddress(stream)
	if host == "" || stream.Port == 0 {
		return
	}
	addr, err := net.ResolveUDPAddr("udp4", net.JoinHostPort(host, strconv.Itoa(stream.Port)))
	if err != nil {
		return
	}
	c.rtp.SetRemote(addr)
}

// fromBrowser puts a packet the browser encoded on the wire.
func (c *call) fromBrowser(pkt audio.Packet) {
	codec, flowing := c.current()
	if !flowing {
		return
	}
	// The browser may still be sending the previous codec for a packet or two
	// after the far end chose a different one. Those are not translatable, and
	// a receiver handed the wrong thing makes a far worse noise than a gap.
	if pkt.Type != audio.Type(codec.name) {
		return
	}
	// Where this frame belongs is decided by the number the browser put on it,
	// not by the order it turned up in.
	samples := c.samples(codec, pkt)
	skip, ok := c.in.step(pkt.Sequence, samples)
	if !ok {
		return
	}
	if skip > 0 {
		c.rtp.Skip(skip)
	}
	marker := !c.sentFirst
	c.sentFirst = true
	if err := c.rtp.Send(codec.pt, marker, samples, pkt.Payload); err != nil {
		c.ln.log.Debug("sip: could not send audio", "err", err)
	}
}

// inbound is the browser's own numbering of the audio it sends.
//
// Nothing reads it while a WebSocket carries the audio: a WebSocket delivers
// every frame, in the order they were sent, or it delivers nothing ever again.
// A datagram transport promises neither, and the RTP stream going out to the
// telephone network is built from these frames, one for one. A frame that
// never arrived is still time that passed, and a frame that arrives after its
// successor is worth less than one that never arrives at all: there is nowhere
// left to put it, and putting it in anyway means the far end hears two pieces
// of speech in the wrong order.
type inbound struct {
	mu   sync.Mutex
	seen bool
	seq  uint32
	// dur is how long the last frame was, which is the only estimate there is
	// of how long the ones that did not arrive were.
	dur uint32
}

// resync is the gap past which a jump is read as a browser that has started
// counting again rather than as missing audio. It is the figure the page uses
// for the same judgement on the way back, and it is what keeps a sequence
// number that makes no sense from becoming twenty seconds of silence in the
// middle of a call.
const resync = 1000

// step reports how far the stream clock has to move before this frame, and
// whether the frame is worth sending at all.
func (in *inbound) step(seq, samples uint32) (skip uint32, ok bool) {
	in.mu.Lock()
	defer in.mu.Unlock()
	if !in.seen {
		in.seen, in.seq, in.dur = true, seq, samples
		return 0, true
	}
	// Unsigned subtraction and a signed read of it, so that the wrap at four
	// billion is a step of one rather than a step backwards.
	gap := int32(seq - in.seq)
	switch {
	case gap == 0:
		return 0, false // the same frame twice
	case gap < 0:
		// It has arrived after its successor. Close behind is a frame that is
		// merely late, and the stream has already moved past where it would
		// have gone. Far behind is not a late frame at all: it is the page
		// numbering from the start again, which is what a call picked back up
		// on a new socket looks like from here, and refusing that one is a
		// call that never speaks again.
		if in.seq-seq < resync {
			return 0, false
		}
	case gap > 1 && gap < resync:
		// The frames that did not arrive were as long as the last one that
		// did. Both ends run one frame size for the length of a call, so this
		// is exact everywhere except a line that is already in trouble.
		skip = uint32(gap-1) * in.dur
	}
	in.seq, in.dur = seq, samples
	return skip, true
}

// restart forgets where the page had got to, because it is not the same page
// any more. A browser that reconnects builds its audio again from nothing and
// numbers it from the start, and measuring that against what the last socket
// was sending would silence the call for as long as it took the new numbering
// to climb past the old.
func (in *inbound) restart() {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.seen = false
}

// samples is how far one payload advances the RTP clock.
func (c *call) samples(codec codecChoice, pkt audio.Packet) uint32 {
	if codec.name != audio.CodecOpus {
		// One byte is one sample at 8 kHz, which is the whole of G.711.
		return uint32(len(pkt.Payload))
	}
	// Opus runs on a 48 kHz clock whatever it was coded at, and the packet
	// said how long it is without being decoded.
	if pkt.Opus.Duration > 0 {
		return uint32(pkt.Opus.Duration.Milliseconds()) * 48
	}
	return uint32(c.ln.m.cfg.Audio.FrameMs) * 48
}

// fromNetwork takes a packet off the wire and hands it to the browser.
func (c *call) fromNetwork(pkt rtp.Packet) {
	codec, _ := c.current()
	switch {
	case codec.dtmfPT != 0 && pkt.PayloadType == codec.dtmfPT:
		// Somebody at the far end is pressing keys. Nothing here acts on them,
		// but a call that appears to do nothing is worth a line in the log.
		if len(pkt.Payload) >= 4 && pkt.Marker {
			c.ln.log.Info("sip: keypad tone from the far end", "event", pkt.Payload[0])
		}
		return
	case pkt.PayloadType == comfortNoisePayload:
		// Silence, described rather than sent. There is nothing to relay.
		return
	case pkt.PayloadType != codec.pt:
		return
	}
	if len(pkt.Payload) == 0 {
		return
	}
	if d := c.device(); d != nil {
		d.sendAudio(audio.Frame(audio.Type(codec.name), c.extend(pkt.Sequence), pkt.Payload))
	}
}

// extend widens the far end's 16 bit sequence number into the 32 bit one the
// browser reads, so that the share of packets it reports as lost reflects what
// the telephone network actually lost rather than restarting every eleven
// minutes.
func (c *call) extend(seq uint16) uint32 {
	c.seqMu.Lock()
	defer c.seqMu.Unlock()
	if !c.seenSeq {
		c.seenSeq = true
		c.lastSeq = seq
		return c.seqHigh<<16 | uint32(seq)
	}
	// A large backward step is a wrap; a small one is reordering, which UDP
	// does and which must not be counted as sixty five thousand packets.
	if seq < c.lastSeq && uint16(c.lastSeq-seq) > 0x8000 {
		c.seqHigh++
	}
	c.lastSeq = seq
	return c.seqHigh<<16 | uint32(seq)
}

// ---------------------------------------------------------------- codecs ---

// chooseCodec picks from what the far end offered, in the order this account
// asked for. Opus first by default: it is what the browser already speaks, so
// choosing it means nothing anywhere has to touch the audio. Then A-law,
// which is what Europe uses, then mu-law.
func chooseCodec(m sdp.Media, prefs []string) (codecChoice, bool) {
	c := codecChoice{}
	if f, ok := m.FindByName("telephone-event", 8000); ok {
		c.dtmfPT = uint8(f.Payload)
	}
	for _, want := range prefs {
		name, rate := "", 8000
		switch want {
		case audio.CodecOpus:
			name, rate = "opus", 48000
		case audio.CodecPCMA:
			name = "PCMA"
		case audio.CodecPCMU:
			name = "PCMU"
		default:
			continue
		}
		if f, ok := m.FindByName(name, rate); ok {
			c.name, c.pt = want, uint8(f.Payload)
			return c, true
		}
	}
	return c, false
}

// offerFormats is everything this account can carry, in the order it would
// rather have them.
func offerFormats(prefs []string, bitrate int) []sdp.Format {
	if bitrate <= 0 {
		bitrate = 16000
	}
	var out []sdp.Format
	for _, want := range prefs {
		switch want {
		case audio.CodecOpus:
			out = append(out, sdp.Format{
				Payload: int(opusPayload), Name: "opus", Rate: 48000, Channels: 2,
				// The rtpmap always says two channels for Opus; the fmtp is
				// where a mono call is actually asked for.
				FMTP: fmt.Sprintf("useinbandfec=1;maxaveragebitrate=%d;stereo=0;sprop-stereo=0", bitrate),
			})
		case audio.CodecPCMA:
			out = append(out, sdp.Format{Payload: int(pcmaPayload), Name: "PCMA", Rate: 8000})
		case audio.CodecPCMU:
			out = append(out, sdp.Format{Payload: int(pcmuPayload), Name: "PCMU", Rate: 8000})
		}
	}
	out = append(out, sdp.Format{
		Payload: int(dtmfPayload), Name: "telephone-event", Rate: 8000, FMTP: "0-16",
	})
	return out
}

// answerFormats names the one codec chosen, keeping the far end's own payload
// numbers, which are the only ones it will recognise.
func answerFormats(c codecChoice) []sdp.Format {
	var out []sdp.Format
	switch c.name {
	case audio.CodecOpus:
		out = append(out, sdp.Format{
			Payload: int(c.pt), Name: "opus", Rate: 48000, Channels: 2,
			FMTP: "useinbandfec=1;stereo=0;sprop-stereo=0",
		})
	case audio.CodecPCMA:
		out = append(out, sdp.Format{Payload: int(c.pt), Name: "PCMA", Rate: 8000})
	case audio.CodecPCMU:
		out = append(out, sdp.Format{Payload: int(c.pt), Name: "PCMU", Rate: 8000})
	}
	if c.dtmfPT != 0 {
		out = append(out, sdp.Format{
			Payload: int(c.dtmfPT), Name: "telephone-event", Rate: 8000, FMTP: "0-16",
		})
	}
	return out
}

// offeredNames lists what the far end proposed, for a log line that explains a
// refusal instead of merely recording one.
func offeredNames(m sdp.Media) string {
	var names []string
	for _, pt := range m.Payloads {
		if f, ok := m.Format(pt); ok {
			names = append(names, f.Name)
			continue
		}
		names = append(names, strconv.Itoa(pt))
	}
	return strings.Join(names, ",")
}

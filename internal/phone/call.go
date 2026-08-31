package phone

import (
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mevdschee/websocket-audio-server/internal/audio"
	"github.com/mevdschee/websocket-audio-server/internal/rtp"
	"github.com/mevdschee/websocket-audio-server/internal/sdp"
	"github.com/mevdschee/websocket-audio-server/internal/sip"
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
	d    *Device
	acct *account
	sip  *sip.Call
	rtp  *rtp.Session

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

	sentFirst bool
	closeOnce sync.Once
}

// pending is an incoming call with no page open to take it. The caller has
// been told we are ringing and the handset has been pushed; what happens next
// is either a browser arriving to answer, or the timer giving up.
type pending struct {
	acct  *account
	call  *sip.Call
	offer []byte
	timer *time.Timer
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

// message is the whole of what the dialer is told about this call.
func (c *call) message() callMsg {
	state, codec := c.describe()
	return callMsg{
		Type: "call", State: state, Account: c.acct.id, Label: c.acct.label(),
		Number: c.number, Name: c.name, Codec: codec,
	}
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
	c.d.log.Info("sip: hanging up", "reason", reason)
	if c.sip != nil {
		c.sip.Hangup()
	}
	c.close()
}

// ---------------------------------------------------- what the page asks ---

// dial places a call from one of this phone's accounts.
func (d *Device) dial(accountID, target string) {
	target = strings.TrimSpace(target)
	if target == "" {
		return
	}
	a := d.account(accountID)
	if a == nil || !a.usable() {
		d.note("there is no account here that can place a call")
		return
	}
	d.mu.Lock()
	busy := d.call != nil || d.pending != nil
	d.mu.Unlock()
	if busy {
		d.note("this phone is already on a call")
		return
	}
	ph := a.phone()
	if ph == nil {
		d.note("that account is not up")
		return
	}

	sess, err := d.openMedia(a)
	if err != nil {
		a.log.Info("sip: could not open a media port", "err", err)
		d.note("there is no free audio port on this server")
		return
	}
	c := &call{
		d: d, acct: a, rtp: sess, number: target, state: "calling",
		// Offer everything, and let the far end pick. Opus first, because
		// then nothing anywhere touches the audio.
		codec: codecChoice{name: audio.CodecOpus, pt: opusPayload, dtmfPT: dtmfPayload},
	}
	sc, err := ph.Dial(target, a.offer(d.hostFor(a, sess), sess.Port()))
	if err != nil {
		sess.Close()
		a.log.Info("sip: could not place the call", "target", target, "err", err)
		d.note(err.Error())
		return
	}
	c.sip = sc
	if !d.adopt(c) {
		// The far end had already refused by the time the dial returned, so
		// there is nothing to put in front of anybody; the ending is reported.
		return
	}
	a.log.Info("sip: dialling", "target", target)
	d.reportCall()
}

// answer picks up the call that is ringing.
func (d *Device) answer() {
	d.mu.Lock()
	c := d.call
	d.mu.Unlock()
	if c == nil || !c.inbound {
		return
	}
	if state, _ := c.describe(); state != "incoming" {
		return
	}
	c.setState("up")
	c.mu.Lock()
	c.flowing = true
	c.mu.Unlock()
	c.sip.Answer(c.answer)
	_, codec := c.describe()
	c.acct.log.Info("sip: the browser picked up", "codec", codec)
	d.reportCall()
}

// hangup is the red key, whichever end the call came from.
func (d *Device) hangup() {
	d.mu.Lock()
	c, held := d.call, d.pending
	d.pending = nil
	d.mu.Unlock()
	if held != nil {
		held.stop()
		held.call.Reject(486, "")
	}
	if c != nil {
		c.hangup("the browser hung up")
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
		c.acct.log.Info("sip: sent keypad tones", "digits", digits)
		return
	}
	// Nothing was negotiated for tones in the audio stream, so ask the far end
	// to take them out of band instead.
	if ph := c.acct.phone(); ph != nil {
		ph.DTMFInfo(digits)
		c.acct.log.Info("sip: sent keypad tones as SIP INFO", "digits", digits)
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
// this phone has already let go of.
func (d *Device) callFor(sc *sip.Call) *call {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.call != nil && d.call.sip == sc {
		return d.call
	}
	return nil
}

// reportCall tells the page where the call stands, or that there is none.
func (d *Device) reportCall() {
	d.mu.Lock()
	c := d.call
	d.mu.Unlock()
	if c == nil {
		d.send(callMsg{Type: "call", State: "idle"})
		return
	}
	d.send(c.message())
}

// ------------------------------------------------------- a call arriving ---

// incoming decides who, if anybody, a call can be put in front of.
func (d *Device) incoming(a *account, sc *sip.Call, offer []byte) {
	d.mu.Lock()
	busy := d.call != nil || d.pending != nil
	d.mu.Unlock()
	if busy {
		// Four lines, one handset. A second call is refused rather than
		// silently taken, because a call answered by nobody is worse than a
		// caller who hears the tone and rings back.
		a.log.Info("sip: a call arrived while this phone was busy")
		sc.Reject(486, "")
		return
	}

	// Whether there is anything here that can carry this call is settled
	// before anybody is woken, so a call that was never going to work is
	// refused where it stands rather than lighting up a telephone on its way
	// to failing.
	session, stream, choice, ok := d.choose(a, sc, offer)
	if !ok {
		return
	}

	// The push goes out even when the page is open. On a handset a page that
	// is not the thing on screen is asleep within seconds, and a sleeping page
	// cannot make a sound; the notification is what puts the call in front of
	// somebody.
	reached := d.wake(a, sc)

	if !d.open() {
		d.hold(a, sc, offer, reached)
		return
	}
	d.ring(a, sc, session, stream, choice)
}

// choose reads the caller's session description and settles on a codec,
// refusing the call itself when there is nothing in it that can be carried.
func (d *Device) choose(a *account, sc *sip.Call, offer []byte) (
	session *sdp.Session, stream sdp.Media, choice codecChoice, ok bool) {
	var err error
	if session, err = sdp.Parse(offer); err != nil {
		a.log.Info("sip: could not read the caller's session description", "err", err)
		sc.Reject(488, "")
		return
	}
	if stream, ok = session.Audio(); !ok {
		sc.Reject(488, "")
		return
	}
	if choice, ok = chooseCodec(stream, codecsOf(a.acct)); !ok {
		a.log.Info("sip: no codec in common with the caller", "offered", offeredNames(stream))
		d.trace.event(a.label(), "refused a call: no codec in common, it offered "+offeredNames(stream))
		sc.Reject(488, "")
		return
	}
	return session, stream, choice, true
}

// wake notifies every browser subscribed to this phone and reports how many it
// went to. The account's name goes with the caller id, because a person with
// more than one line needs to know which of them is ringing.
func (d *Device) wake(a *account, sc *sip.Call) int {
	p := d.m.cfg.Pusher
	if p == nil {
		return 0
	}
	reached := p.Ring(d.id, sc.Remote.Display, sc.Remote.URI.User, a.label())
	if reached == 0 {
		// Worth a line of its own. A telephone that is silent because nobody
		// ever subscribed looks exactly like one that is silent because the
		// push was refused, and only one of them is this server's doing.
		a.log.Info("push: nobody is subscribed to this phone, so nothing was sent")
	}
	return reached
}

// hold keeps a call ringing while the handset that was pushed comes back to
// take it. Nothing is answered and no audio port is opened: this is the caller
// hearing ringback while a telephone in somebody's pocket lights up.
func (d *Device) hold(a *account, sc *sip.Call, offer []byte, reached int) {
	if reached == 0 {
		// The page is gone and there is no way to reach it, which from the
		// caller's side is the same as being out.
		sc.Reject(480, "")
		return
	}
	d.mu.Lock()
	if d.call != nil || d.pending != nil {
		d.mu.Unlock()
		sc.Reject(486, "")
		return
	}
	wait := d.m.cfg.RingWait
	d.pending = &pending{
		acct: a, call: sc, offer: offer,
		timer: time.AfterFunc(wait, func() { d.giveUp(sc) }),
	}
	d.mu.Unlock()

	a.log.Info("sip: nobody is here, waking the handset",
		"from", sc.Remote.URI.User, "pushed", reached, "wait", wait)
	sc.Ring()

	// A page may have opened between the check above and the note being left
	// here, in which case there is nobody coming to read it. Both ends of that
	// race take the call out from under the lock, so only one of them gets it.
	if d.open() {
		d.resume()
	}
}

// giveUp is the held call running out of time. A caller listening to ringback
// that nobody is going to answer should be told so, rather than left there.
func (d *Device) giveUp(sc *sip.Call) {
	d.mu.Lock()
	p := d.pending
	if p == nil || p.call != sc {
		d.mu.Unlock()
		return
	}
	d.pending = nil
	d.mu.Unlock()
	p.acct.log.Info("sip: nobody came to the telephone")
	sc.Reject(480, "")
}

// resume picks up a held call, now that there is a page to answer it.
func (d *Device) resume() {
	d.mu.Lock()
	p := d.pending
	d.pending = nil
	d.mu.Unlock()
	if p == nil {
		return
	}
	p.stop()
	p.acct.log.Info("sip: the handset came back to a call that was still ringing")
	session, stream, choice, ok := d.choose(p.acct, p.call, p.offer)
	if !ok {
		return
	}
	d.ring(p.acct, p.call, session, stream, choice)
}

// ring puts an incoming call in front of the page, which is what makes it ring.
func (d *Device) ring(a *account, sc *sip.Call, session *sdp.Session, stream sdp.Media, choice codecChoice) {
	sess, err := d.openMedia(a)
	if err != nil {
		a.log.Info("sip: could not open a media port", "err", err)
		sc.Reject(503, "")
		return
	}
	c := &call{
		d: d, acct: a, sip: sc, rtp: sess, codec: choice,
		inbound: true, state: "incoming",
		number: sc.Remote.URI.User, name: sc.Remote.Display,
	}
	sess.SetDTMFPayload(choice.dtmfPT)
	c.pointAt(session, stream)

	// The answer goes out when the browser picks up, but it has to be built
	// now, while the offer that shaped it is in hand.
	c.answer = sdp.Offer{
		Address:   d.hostFor(a, sess),
		Port:      sess.Port(),
		SessionID: uint64(sess.Port()),
		Version:   1,
		Formats:   answerFormats(choice),
		Ptime:     d.m.cfg.Audio.FrameMs,
	}.Build()

	if !d.adopt(c) {
		return // the caller gave up while we were getting ready
	}
	a.log.Info("sip: ringing the browser", "from", sc.Remote.URI.User, "codec", choice.name)
	sc.Ring()
	d.reportCall()
}

// adopt makes a call this phone's one call and starts its audio.
//
// It reports false when the call ended while this was being set up, which is
// not as unlikely as it sounds: a switch that refuses a number answers before
// the dial that asked has returned.
func (d *Device) adopt(c *call) bool {
	d.mu.Lock()
	over := c.sip != nil && c.acct.endedEarlyID() == c.sip.ID
	c.acct.clearEndedEarly()
	if over {
		d.mu.Unlock()
		c.acct.log.Info("sip: the call was over before it reached the phone")
		c.close()
		return false
	}
	if d.call != nil {
		d.mu.Unlock()
		c.close()
		return false
	}
	d.call = c
	d.mu.Unlock()

	go c.rtp.Receive(c.fromNetwork)
	return true
}

// ended is the dialog finishing, from either end.
func (d *Device) ended(a *account, sc *sip.Call, reason string) {
	d.mu.Lock()
	c := d.call
	attached := c != nil && c.sip == sc
	if p := d.pending; p != nil && p.call == sc {
		// The caller gave up while the handset was still being woken.
		p.stop()
		d.pending = nil
	}
	if attached {
		d.call = nil
	}
	d.mu.Unlock()

	if !attached {
		a.noteEndedEarly(sc.ID)
	}
	a.log.Info("sip: call ended", "reason", reason, "attached", attached)
	d.trace.event(a.label(), "call ended: "+reason)
	if attached {
		c.close()
	}
	d.send(callMsg{Type: "call", State: "idle", Detail: reason})
}

func (a *account) endedEarlyID() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.endedEarly
}

func (a *account) clearEndedEarly() {
	a.mu.Lock()
	a.endedEarly = ""
	a.mu.Unlock()
}

func (a *account) noteEndedEarly(id string) {
	a.mu.Lock()
	a.endedEarly = id
	a.mu.Unlock()
}

// ---------------------------------------------------------------- media ----

func (d *Device) openMedia(a *account) (*rtp.Session, error) {
	var bind net.IP
	if ph := a.phone(); ph != nil {
		bind = ph.LocalIP()
	}
	return rtp.Listen(bind, d.m.cfg.RTPLow, d.m.cfg.RTPHigh)
}

// hostFor is the address to put in a session description: where the far end
// should send its audio.
func (d *Device) hostFor(a *account, sess *rtp.Session) string {
	if h := d.m.cfg.PublicHost; h != "" {
		if host, _, err := net.SplitHostPort(h); err == nil {
			return host
		}
		return h
	}
	if ph := a.phone(); ph != nil {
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
		c.acct.log.Info("sip: could not read the answer", "err", err)
		return false
	}
	stream, ok := session.Audio()
	if !ok || stream.Port == 0 {
		return false
	}
	// The answer names exactly one codec: whichever of ours it accepted.
	choice, ok := chooseCodec(stream, codecsOf(c.acct.acct))
	if !ok {
		c.acct.log.Info("sip: the answer chose a codec we cannot carry",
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
	marker := !c.sentFirst
	c.sentFirst = true
	if err := c.rtp.Send(codec.pt, marker, c.samples(codec, pkt), pkt.Payload); err != nil {
		c.d.log.Debug("sip: could not send audio", "err", err)
	}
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
	return uint32(c.d.m.cfg.Audio.FrameMs) * 48
}

// fromNetwork takes a packet off the wire and hands it to the browser.
func (c *call) fromNetwork(pkt rtp.Packet) {
	codec, _ := c.current()
	switch {
	case codec.dtmfPT != 0 && pkt.PayloadType == codec.dtmfPT:
		// Somebody at the far end is pressing keys. Nothing here acts on them,
		// but a call that appears to do nothing is worth a line in the log.
		if len(pkt.Payload) >= 4 && pkt.Marker {
			c.acct.log.Info("sip: keypad tone from the far end", "event", pkt.Payload[0])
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
	c.d.sendAudio(audio.Frame(audio.Type(codec.name), c.extend(pkt.Sequence), pkt.Payload))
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
		bitrate = 24000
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

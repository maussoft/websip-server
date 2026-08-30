// Package phone gives a room a telephone line.
//
// It registers with a SIP server on a browser's behalf and, when a call
// arrives, joins the browser's room as the second party. From there the hub
// relays as it always does: the call is just a peer whose transport is RTP.
//
// No audio is decoded anywhere in here. When the far end speaks Opus its
// packets are the same packets the browser already sends, so they are handed
// straight across. When it speaks G.711, as most of the telephone network
// does, the payload is forwarded untouched and the browser does the
// companding, which is a lookup table and a resampler and needs no library.
package phone

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mevdschee/websocket-audio-server/internal/hub"
	"github.com/mevdschee/websocket-audio-server/internal/opus"
	"github.com/mevdschee/websocket-audio-server/internal/rtp"
	"github.com/mevdschee/websocket-audio-server/internal/sdp"
	"github.com/mevdschee/websocket-audio-server/internal/sip"
	"github.com/mevdschee/websocket-audio-server/internal/ws"
)

// Config is how the operator, rather than the browser, sets the line up.
type Config struct {
	RTPLow     int    // lowest UDP port to put audio on
	RTPHigh    int    // highest
	PublicHost string // override for the address put in SDP and Contact
	FrameMs    int    // packet length, which becomes the ptime we ask for
	Bitrate    int    // the Opus rate the browser was told to encode at
	Logger     *slog.Logger

	// Park is how long the line stays registered after the last browser has
	// left the room. It is what lets a call reach a telephone whose page is
	// closed: the registration is still standing, so the call still arrives,
	// and Pusher is what wakes the handset to take it. A line with nobody
	// subscribed to wake is given up at once whatever this says, because
	// holding it would only mean ringing an empty room.
	Park time.Duration

	// RingWait is how long an incoming call is held ringing while the browser
	// that was pushed comes back to answer it.
	RingWait time.Duration

	// Pusher wakes the browsers that asked to be told. Nil means a call can
	// only ring a page that is already open and awake.
	Pusher Pusher
}

// Pusher is the notification service seen from here: something that can reach
// a browser which is not on the other end of a WebSocket, or is but is asleep.
type Pusher interface {
	// Subscribed reports whether any browser has asked to be told about this
	// room. A line with nobody to wake is not worth keeping registered.
	Subscribed(room string) bool
	// Ring notifies them all, and reports how many it went to. Zero means
	// there is nothing out there listening.
	Ring(room, name, number string) int
}

// Settings are the credentials a browser hands over. They are held in memory
// for as long as the page is open and are never written anywhere.
type Settings struct {
	Enabled     bool   `json:"enabled"`
	Server      string `json:"server"`
	Port        int    `json:"port"`
	Transport   string `json:"transport"`
	Domain      string `json:"domain"`
	User        string `json:"user"`
	AuthUser    string `json:"authUser"`
	Password    string `json:"password"`
	DisplayName string `json:"displayName"`
	Register    bool   `json:"register"`
	Expires     int    `json:"expires"`
}

// usable reports whether there is enough here to try.
func (s Settings) usable() bool {
	return s.Enabled && strings.TrimSpace(s.Server) != "" && strings.TrimSpace(s.User) != ""
}

// Manager owns one line per room.
type Manager struct {
	h   *hub.Hub
	cfg Config
	log *slog.Logger

	mu    sync.Mutex
	lines map[string]*line
}

// New creates a manager. Nothing registers anywhere until a browser asks.
func New(h *hub.Hub, cfg Config) *Manager {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.FrameMs <= 0 {
		cfg.FrameMs = 20
	}
	if cfg.RTPLow <= 0 {
		cfg.RTPLow, cfg.RTPHigh = 40000, 40200
	}
	if cfg.RingWait <= 0 {
		cfg.RingWait = 30 * time.Second
	}
	return &Manager{h: h, cfg: cfg, log: cfg.Logger, lines: map[string]*line{}}
}

// Shutdown unregisters every line, so the servers stop sending calls at a
// process that is going away.
func (m *Manager) Shutdown() {
	m.mu.Lock()
	lines := make([]*line, 0, len(m.lines))
	for _, l := range m.lines {
		l.unparkLocked()
		lines = append(lines, l)
	}
	m.lines = map[string]*line{}
	m.mu.Unlock()
	var wg sync.WaitGroup
	for _, l := range lines {
		wg.Add(1)
		go func(l *line) { defer wg.Done(); l.stop() }(l)
	}
	wg.Wait()
}

// ------------------------------------------------------ the hub's requests --

// Configure is the browser handing over its account, or taking it away again.
func (m *Manager) Configure(room, owner string, raw []byte) {
	var s Settings
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &s); err != nil {
			m.status(room, statusMsg{Type: "sip-status", State: "failed",
				Detail: "the settings did not make sense: " + err.Error()})
			return
		}
	}

	m.mu.Lock()
	existing := m.lines[room]
	if existing != nil && existing.owner != "" && existing.owner != owner {
		// The line belongs to the browser that set it up. The other party in
		// the room is a guest on it and does not get to change it.
		m.mu.Unlock()
		return
	}
	if !s.usable() {
		if existing != nil && existing.owner == "" {
			// A parked line, and this browser is not the one that parked it:
			// somebody else has opened the call URL and has no account of
			// their own. Switching a line off is the owner's to do.
			m.mu.Unlock()
			m.status(room, statusMsg{Type: "sip-status", State: "off"})
			return
		}
		delete(m.lines, room)
		if existing != nil {
			existing.unparkLocked()
		}
		m.mu.Unlock()
		if existing != nil {
			go existing.stop()
		}
		m.status(room, statusMsg{Type: "sip-status", State: "off"})
		return
	}
	if existing != nil && existing.settings == s {
		// Nothing changed; the browser has merely said hello again, which it
		// does on every reconnect. Repeat where we stand and leave the
		// registration alone rather than dropping and remaking it. When the
		// line was parked this is the handset coming back to it, which is
		// also how a call left ringing gets picked up.
		existing.owner = owner
		existing.unparkLocked()
		m.mu.Unlock()
		existing.report()
		existing.resume()
		return
	}
	l := &line{m: m, room: room, owner: owner, settings: s, log: m.log.With("room", room)}
	if existing != nil {
		existing.unparkLocked()
	}
	m.lines[room] = l
	m.mu.Unlock()

	if existing != nil {
		go existing.stop()
	}
	l.start()
}

// Dial places a call from the room's line.
func (m *Manager) Dial(room, owner, target string) {
	l := m.lineFor(room, owner)
	if l == nil {
		m.status(room, statusMsg{Type: "sip-status", State: "failed",
			Detail: "there is no telephone line configured for this call"})
		return
	}
	l.dial(target)
}

// Digits sends keypad tones on a call that is already up.
func (m *Manager) Digits(room, owner, digits string) {
	if l := m.lineFor(room, owner); l != nil {
		l.digits(digits)
	}
}

// Release is the room emptying out.
//
// A telephone whose owner has closed the page is still a telephone, so the
// registration is kept standing for a while: a call that arrives now can be
// pushed at the handset, and the handset can come back and answer it. That is
// only worth doing if there is something out there to wake, so a room nobody
// has subscribed to gives its line up at once, as it always did.
func (m *Manager) Release(room string) {
	hold := m.cfg.Park > 0 && m.cfg.Pusher != nil && m.cfg.Pusher.Subscribed(room)

	m.mu.Lock()
	l := m.lines[room]
	if l == nil {
		m.mu.Unlock()
		return
	}
	if !hold {
		delete(m.lines, room)
		l.unparkLocked()
		m.mu.Unlock()
		l.log.Info("sip: the room emptied, giving up the line")
		go l.stop()
		return
	}
	// Nobody owns it now: whoever opens the call URL next takes it back.
	l.owner = ""
	l.unparkLocked()
	l.park = time.AfterFunc(m.cfg.Park, func() { m.expire(room, l) })
	m.mu.Unlock()
	l.log.Info("sip: the room emptied, holding the line", "for", m.cfg.Park)
}

// expire gives up a parked line nobody came back to.
func (m *Manager) expire(room string, l *line) {
	m.mu.Lock()
	if m.lines[room] != l || l.owner != "" {
		m.mu.Unlock()
		return
	}
	delete(m.lines, room)
	l.park = nil
	m.mu.Unlock()
	l.log.Info("sip: nobody came back for the line, giving it up")
	l.stop()
}

func (m *Manager) lineFor(room, owner string) *line {
	m.mu.Lock()
	defer m.mu.Unlock()
	l := m.lines[room]
	if l == nil || l.owner != owner {
		return nil
	}
	return l
}

// statusMsg is what the browser's settings screen shows.
type statusMsg struct {
	Type      string `json:"type"`
	State     string `json:"state"`
	Detail    string `json:"detail,omitempty"`
	Account   string `json:"account,omitempty"`
	Server    string `json:"server,omitempty"`
	Transport string `json:"transport,omitempty"`
	Call      string `json:"call,omitempty"`
	Codec     string `json:"codec,omitempty"`
}

func (m *Manager) status(room string, s statusMsg) { m.h.Notify(room, s) }

// ------------------------------------------------------------- one line ----

type line struct {
	m        *Manager
	room     string
	settings Settings
	log      *slog.Logger

	// owner and park belong to the Manager and are guarded by its lock. owner
	// is the browser that set the line up, and is empty while the line is
	// parked: the room has emptied and the registration is being held for
	// whoever opens the call URL next. park is the countdown to giving up.
	owner string
	park  *time.Timer

	mu        sync.Mutex
	ph        *sip.Phone
	reg       sip.RegState
	regDetail string
	call      *media
	stopped   bool
	// endedEarly is the id of a call that finished before the line had
	// finished taking hold of it. A far end that refuses the moment it sees an
	// INVITE gets its answer back before the dial has returned, so the ending
	// arrives first and finds nothing to end. Without this note the attach
	// that follows claims the line for a call that is already over, and
	// nothing can get in afterwards.
	endedEarly string
	// pending is a call being held ringing while the handset that was pushed
	// comes back to answer it.
	pending *pending
}

// pending is an incoming call with nobody in the room to take it. The caller
// has been told we are ringing and the handset has been pushed; what happens
// next is either a browser arriving to answer, or the timer giving up.
type pending struct {
	call  *sip.Call
	offer []byte
	timer *time.Timer
}

// unparkLocked cancels the countdown on a parked line. The caller holds m.mu.
func (l *line) unparkLocked() {
	if l.park != nil {
		l.park.Stop()
		l.park = nil
	}
}

func (l *line) start() {
	acct := sip.Account{
		Server:      l.settings.Server,
		Port:        l.settings.Port,
		Transport:   l.settings.Transport,
		Domain:      l.settings.Domain,
		User:        l.settings.User,
		AuthUser:    l.settings.AuthUser,
		Password:    l.settings.Password,
		DisplayName: l.settings.DisplayName,
		Expires:     l.settings.Expires,
		Register:    l.settings.Register,
		PublicHost:  l.m.cfg.PublicHost,
	}
	ph := sip.New(acct, l, l.log)
	l.mu.Lock()
	l.ph = ph
	l.reg = sip.RegOff
	l.mu.Unlock()

	l.m.status(l.room, statusMsg{
		Type: "sip-status", State: "connecting",
		Account: l.accountName(), Server: acct.Server, Transport: strings.ToUpper(acct.Transport),
	})
	if err := ph.Start(); err != nil {
		l.log.Info("sip: could not start the line", "err", err)
		l.mu.Lock()
		l.reg, l.regDetail = sip.RegFailed, err.Error()
		l.mu.Unlock()
		l.report()
		return
	}
	l.log.Info("sip: line up", "server", acct.Server, "user", acct.User,
		"transport", acct.Transport, "register", acct.Register)
}

func (l *line) stop() {
	l.mu.Lock()
	if l.stopped {
		l.mu.Unlock()
		return
	}
	l.stopped = true
	ph, md, held := l.ph, l.call, l.pending
	l.call, l.pending = nil, nil
	l.mu.Unlock()

	if held != nil {
		held.timer.Stop()
		held.call.Reject(480, "")
	}
	if md != nil {
		md.close()
	}
	if ph != nil {
		ph.Stop()
	}
}

func (l *line) accountName() string {
	domain := l.settings.Domain
	if domain == "" {
		domain = l.settings.Server
	}
	return l.settings.User + "@" + domain
}

// report tells the browser where the line stands.
func (l *line) report() {
	l.mu.Lock()
	state, detail := string(l.reg), l.regDetail
	call := l.call
	l.mu.Unlock()
	callState, codec := "idle", ""
	if call != nil {
		callState, codec = call.describe()
	}
	l.m.status(l.room, statusMsg{
		Type: "sip-status", State: state, Detail: detail,
		Account: l.accountName(), Server: l.settings.Server,
		Transport: strings.ToUpper(l.settings.Transport),
		Call:      callState, Codec: codec,
	})
}

// --------------------------------------------------------- sip.Handler -----

func (l *line) Registration(state sip.RegState, detail string) {
	l.mu.Lock()
	l.reg, l.regDetail = state, detail
	l.mu.Unlock()
	l.report()
}

// Incoming decides who, if anybody, this call can be put in front of.
func (l *line) Incoming(c *sip.Call, offer []byte) {
	l.mu.Lock()
	busy := l.call != nil || l.pending != nil
	l.mu.Unlock()
	if busy {
		c.Reject(486, "")
		return
	}

	// Whether there is anything here that can carry this call is settled
	// before anybody is woken, so a call that was never going to work is
	// refused where it stands rather than lighting up a telephone on its way
	// to failing.
	session, stream, choice, ok := l.choose(c, offer)
	if !ok {
		return
	}

	// The push goes out even when the page is open. On a handset a page that
	// is not the thing on screen is asleep within seconds, and a sleeping
	// page cannot make a sound; the notification is what puts the call in
	// front of somebody. The service worker stays quiet when the page is in
	// view, so nobody gets told twice.
	reached := l.wake(c)

	if !l.m.h.HasBrowser(l.room) {
		l.hold(c, offer, reached)
		return
	}
	l.ring(c, session, stream, choice)
}

// choose reads the caller's session description and settles on a codec,
// refusing the call itself when there is nothing in it that can be carried.
func (l *line) choose(c *sip.Call, offer []byte) (session *sdp.Session, stream sdp.Media, choice codecChoice, ok bool) {
	var err error
	if session, err = sdp.Parse(offer); err != nil {
		l.log.Info("sip: could not read the caller's session description", "err", err)
		c.Reject(488, "")
		return
	}
	if stream, ok = session.Audio(); !ok {
		c.Reject(488, "")
		return
	}
	if choice, ok = chooseCodec(stream); !ok {
		l.log.Info("sip: no codec in common with the caller",
			"offered", offeredNames(stream))
		c.Reject(488, "")
		return
	}
	return session, stream, choice, true
}

// wake pushes the caller id at every browser subscribed to this room and
// reports how many it went to.
func (l *line) wake(c *sip.Call) int {
	p := l.m.cfg.Pusher
	if p == nil {
		return 0
	}
	reached := p.Ring(l.room, c.Remote.Display, c.Remote.URI.User)
	if reached == 0 {
		// Worth a line of its own. A telephone that is silent because nobody
		// ever subscribed looks exactly like one that is silent because the
		// push was refused, and only one of them is this server's doing.
		l.log.Info("push: nobody is subscribed to this call, so nothing was sent")
	}
	return reached
}

// hold keeps a call ringing while the handset that was pushed comes back to
// take it. Nothing is answered and no audio port is opened: this is the caller
// hearing ringback while a telephone in somebody's pocket lights up.
func (l *line) hold(c *sip.Call, offer []byte, reached int) {
	if reached == 0 {
		// The page is gone and there is no way to reach it, which from the
		// caller's side is the same as being out.
		c.Reject(480, "")
		return
	}
	l.mu.Lock()
	if l.call != nil || l.pending != nil {
		l.mu.Unlock()
		c.Reject(486, "")
		return
	}
	wait := l.m.cfg.RingWait
	l.pending = &pending{
		call:  c,
		offer: offer,
		timer: time.AfterFunc(wait, func() { l.giveUp(c) }),
	}
	l.mu.Unlock()

	l.log.Info("sip: nobody is here, waking the handset",
		"from", c.Remote.URI.User, "pushed", reached, "wait", wait)
	c.Ring()

	// A page may have opened between the check above and the note being left
	// here, in which case there is nobody coming to read it. Both ends of that
	// race take the call out from under the lock, so only one of them gets it.
	if l.m.h.HasBrowser(l.room) {
		l.resume()
	}
}

// giveUp is the held call running out of time. A caller listening to ringback
// that nobody is going to answer should be told so, rather than left there.
func (l *line) giveUp(c *sip.Call) {
	l.mu.Lock()
	p := l.pending
	if p == nil || p.call != c {
		l.mu.Unlock()
		return
	}
	l.pending = nil
	l.mu.Unlock()
	l.log.Info("sip: nobody came to the telephone")
	c.Reject(480, "")
}

// resume picks up a held call, now that there is a browser in the room to
// answer it. It is called when a handset takes its parked line back.
func (l *line) resume() {
	l.mu.Lock()
	p := l.pending
	l.pending = nil
	l.mu.Unlock()
	if p == nil {
		return
	}
	p.timer.Stop()
	l.log.Info("sip: the handset came back to a call that was still ringing")
	session, stream, choice, ok := l.choose(p.call, p.offer)
	if !ok {
		return
	}
	l.ring(p.call, session, stream, choice)
}

// ring puts an incoming call in the room, which is what makes the page ring.
func (l *line) ring(c *sip.Call, session *sdp.Session, stream sdp.Media, choice codecChoice) {
	md, err := l.openMedia(c, choice)
	if err != nil {
		l.log.Info("sip: could not open a media port", "err", err)
		c.Reject(503, "")
		return
	}
	md.pointAt(session, stream)

	// The answer goes out when the browser picks up, but it has to be built
	// now, while the offer that shaped it is in hand.
	md.answer = sdp.Offer{
		Address:   l.m.hostFor(md),
		Port:      md.rtp.Port(),
		SessionID: uint64(md.rtp.Port()),
		Version:   1,
		Formats:   answerFormats(choice),
		Ptime:     l.m.cfg.FrameMs,
	}.Build()

	if !l.attach(md) {
		return // the caller gave up while we were getting ready
	}
	l.log.Info("sip: ringing the browser",
		"from", c.Remote.URI.User, "codec", choice.name)

	// A telephone call is a party that has already picked up: it is calling
	// us. That is what makes the browser's phone ring, using the same path an
	// incoming call from another browser takes.
	md.leg.pushControl(map[string]any{"type": "state", "active": true, "muted": false})
	md.leg.pushControl(map[string]any{
		"type":   "info",
		"number": c.Remote.URI.User,
		"name":   c.Remote.Display,
	})
	md.leg.pushControl(map[string]any{"type": "codec", "codec": choice.name})
	c.Ring()
	l.report()
}

func (l *line) Progress(c *sip.Call, code int, early []byte) {
	l.mu.Lock()
	md := l.call
	l.mu.Unlock()
	if md == nil || md.call != c {
		return
	}
	if code == 180 {
		md.setState("ringing")
		l.log.Info("sip: the far end is ringing")
	}
	// A 183 usually carries the network's own ringback, or a recorded
	// announcement explaining why the call will not go through. Either is
	// worth more than a tone we generate ourselves, so let it through and
	// tell the browser to stop making its own noise over it.
	if _, flowing := md.current(); len(early) > 0 && !flowing {
		if l.applyAnswer(md, early) {
			chosen, _ := md.current()
			l.m.status(l.room, statusMsg{Type: "sip-progress", State: "early-media",
				Detail: "the network is sending audio", Codec: chosen.name})
			l.log.Info("sip: early media from the far end", "codec", chosen.name)
		}
	}
	l.report()
}

func (l *line) Answered(c *sip.Call, answer []byte) {
	l.mu.Lock()
	md := l.call
	l.mu.Unlock()
	if md == nil || md.call != c {
		return
	}
	if len(answer) > 0 {
		l.applyAnswer(md, answer)
	}
	md.setState("up")
	// Now the far end really has picked up, which is what stops the browser's
	// ringback and starts its timer.
	md.leg.pushControl(map[string]any{"type": "state", "active": true, "muted": false})
	chosen, _ := md.current()
	l.log.Info("sip: connected", "codec", chosen.name, "remote", md.remoteString())
	l.report()
}

func (l *line) Ended(c *sip.Call, reason string) {
	l.mu.Lock()
	md := l.call
	attached := md != nil && md.call == c
	if p := l.pending; p != nil && p.call == c {
		// The caller gave up while the handset was still being woken.
		p.timer.Stop()
		l.pending = nil
	}
	if !attached {
		l.endedEarly = c.ID
	}
	l.mu.Unlock()

	l.log.Info("sip: call ended", "reason", reason, "attached", attached)
	if attached {
		// Tell the browser the call is over before the leg disappears, so its
		// phone goes on hook rather than watching a party vanish.
		md.leg.pushControl(map[string]any{"type": "bye"})
		md.close()
		// Keep hold of the line until the room has actually given the seat
		// back. Clearing it any sooner lets the next call in to find a room
		// that still has two parties in it, and it is turned away for a
		// reason that has already stopped being true.
		select {
		case <-md.left:
		case <-time.After(2 * time.Second):
			l.log.Info("sip: the room was slow to release the call")
		}
		l.mu.Lock()
		if l.call == md {
			l.call = nil
		}
		l.mu.Unlock()
	}
	l.m.status(l.room, statusMsg{Type: "sip-ended", Detail: reason})
	l.report()
}

// ------------------------------------------------------------- dialling ----

func (l *line) dial(target string) {
	l.mu.Lock()
	ph, busy := l.ph, l.call != nil
	l.mu.Unlock()
	if ph == nil {
		return
	}
	if busy {
		l.m.status(l.room, statusMsg{Type: "sip-status", State: string(l.reg),
			Detail: "the line is already on a call"})
		return
	}

	// Offer everything we can carry and let the far end pick. Opus first,
	// because it is the one that needs no work from anybody.
	choice := codecChoice{name: hub.CodecOpus, pt: opusPayload, dtmfPT: dtmfPayload}
	md, err := l.openMedia(nil, choice)
	if err != nil {
		l.log.Info("sip: could not open a media port", "err", err)
		l.m.status(l.room, statusMsg{Type: "sip-status", State: string(l.reg),
			Detail: "no free audio port"})
		return
	}
	offer := sdp.Offer{
		Address:   l.m.hostFor(md),
		Port:      md.rtp.Port(),
		SessionID: uint64(md.rtp.Port()),
		Version:   1,
		Formats:   offerFormats(l.m.cfg.Bitrate),
		Ptime:     l.m.cfg.FrameMs,
	}.Build()

	c, err := ph.Dial(target, offer)
	if err != nil {
		md.rtp.Close()
		l.log.Info("sip: could not place the call", "target", target, "err", err)
		l.m.status(l.room, statusMsg{Type: "sip-status", State: string(l.reg),
			Detail: err.Error()})
		return
	}
	md.call = c
	md.setState("calling")
	if !l.attach(md) {
		// The far end had already refused by the time the dial returned, so
		// there is no call to put in the room; the ending has been reported.
		return
	}
	l.log.Info("sip: dialling", "target", target)

	// The browser is the caller here, so the line stays quiet until the far
	// end answers. That is what gives it ringback instead of a connection.
	md.leg.pushControl(map[string]any{"type": "state", "active": false, "muted": false})
	md.leg.pushControl(map[string]any{"type": "info", "number": target})
	l.report()
}

func (l *line) digits(digits string) {
	l.mu.Lock()
	md := l.call
	l.mu.Unlock()
	if md == nil {
		return
	}
	if chosen, _ := md.current(); chosen.dtmfPT != 0 {
		md.rtp.DTMF(digits)
		l.log.Info("sip: sent keypad tones", "digits", digits)
		return
	}
	// Nothing was negotiated for tones in the audio stream, so ask the far end
	// to take them out of band instead.
	l.mu.Lock()
	ph := l.ph
	l.mu.Unlock()
	if ph != nil {
		ph.DTMFInfo(digits)
		l.log.Info("sip: sent keypad tones as SIP INFO", "digits", digits)
	}
}

// attach puts the call into the room and wires the two directions together.
//
// It reports false when the call ended while this was being set up, which is
// not as unlikely as it sounds: a switch that refuses a number answers before
// the dial that asked has returned.
func (l *line) attach(md *media) bool {
	l.mu.Lock()
	over := md.call != nil && l.endedEarly == md.call.ID
	// Clear it either way. A call that was refused before it ever reached a
	// room leaves a note behind too, and a note nobody comes to collect should
	// not be waiting here for the next call.
	l.endedEarly = ""
	if over {
		l.mu.Unlock()
		l.log.Info("sip: the call was over before it reached the room")
		close(md.left)
		md.close()
		return false
	}
	l.call = md
	l.mu.Unlock()

	md.leg.audio = md.fromBrowser
	md.leg.control = func(c control) { l.fromBrowserControl(md, c) }
	md.leg.hangup = func() {
		// The hub closed the leg: the browser left, or the room is going away.
		if md.call != nil {
			md.call.Hangup()
		}
		md.rtp.Close()
	}
	go md.rtp.Receive(md.fromNetwork)
	go func() {
		l.m.h.ServeLine(l.room, md.leg)
		// The room has let go of the seat, which is what the ending waits for.
		close(md.left)
	}()
	return true
}

// fromBrowserControl is the browser talking to the call: picking up, hanging
// up, or going quiet.
func (l *line) fromBrowserControl(md *media, c control) {
	switch c.Type {
	case "peer-state":
		state, codec := md.describe()
		if c.Active && md.call != nil && md.call.Inbound && state == "ringing" {
			md.setState("up")
			md.call.Answer(md.answer)
			md.mu.Lock()
			md.flowing = true
			md.mu.Unlock()
			l.log.Info("sip: the browser picked up", "codec", codec)
			l.report()
		}
	case "peer-bye", "peer-leave":
		if md.call != nil {
			md.call.Hangup()
		}
	}
}

// ---------------------------------------------------------------- media ----

// media is one call's audio: the RTP socket, the codec both ends settled on,
// and the leg that carries it into the room.
type media struct {
	line *line
	call *sip.Call
	rtp  *rtp.Session
	leg  *leg

	// answer is built when the offer arrives and read when the browser picks
	// up. Both happen before the goroutines below start, so it needs no lock.
	answer []byte

	// What follows is written by the SIP goroutine as the call progresses and
	// read by the two carrying the audio, so it is behind a lock. The cost is
	// one uncontended mutex per packet, fifty times a second.
	mu      sync.Mutex
	codec   codecChoice
	state   string // idle, calling, ringing, up
	flowing bool   // audio has somewhere to go

	// The browser counts loss from gaps in the sequence, so the far end's own
	// numbering is carried across rather than replaced. RTP wraps at 16 bits
	// and the browser's field is 32, so the wraps are counted here.
	seqMu   sync.Mutex
	seqHigh uint32
	lastSeq uint16
	seenSeq bool

	sentFirst bool
	once      sync.Once
	// left is closed once the room has released this call's seat.
	left chan struct{}
}

// setState records how far the call has got.
func (md *media) setState(state string) {
	md.mu.Lock()
	md.state = state
	md.mu.Unlock()
}

// current reports the codec in use and whether there is anywhere to send it.
func (md *media) current() (codecChoice, bool) {
	md.mu.Lock()
	defer md.mu.Unlock()
	return md.codec, md.flowing
}

// describe is the pair the settings screen shows.
func (md *media) describe() (state, codec string) {
	md.mu.Lock()
	defer md.mu.Unlock()
	return md.state, md.codec.name
}

// agree records the codec the two ends settled on and opens the audio.
func (md *media) agree(choice codecChoice) {
	md.mu.Lock()
	md.codec = choice
	md.flowing = true
	md.mu.Unlock()
}

func (l *line) openMedia(c *sip.Call, choice codecChoice) (*media, error) {
	l.mu.Lock()
	ph := l.ph
	l.mu.Unlock()
	var bind net.IP
	if ph != nil {
		bind = ph.LocalIP()
	}
	sess, err := rtp.Listen(bind, l.m.cfg.RTPLow, l.m.cfg.RTPHigh)
	if err != nil {
		return nil, err
	}
	sess.SetDTMFPayload(choice.dtmfPT)
	md := &media{
		line:  l,
		call:  c,
		rtp:   sess,
		leg:   newLeg(sipAddr{l.settings.Server}),
		codec: choice,
		state: "ringing",
		left:  make(chan struct{}),
	}
	return md, nil
}

// hostFor is the address to put in a session description: where the far end
// should send its audio.
func (m *Manager) hostFor(md *media) string {
	if m.cfg.PublicHost != "" {
		host, _, err := net.SplitHostPort(m.cfg.PublicHost)
		if err != nil {
			return m.cfg.PublicHost
		}
		return host
	}
	md.line.mu.Lock()
	ph := md.line.ph
	md.line.mu.Unlock()
	if ph != nil {
		if h := ph.MediaHost(); h != "" {
			return h
		}
	}
	if ip := md.rtp.LocalIP(); ip != nil && !ip.IsUnspecified() {
		return ip.String()
	}
	return "127.0.0.1"
}

// applyAnswer reads the far end's description and points the audio at it.
func (l *line) applyAnswer(md *media, answer []byte) bool {
	session, err := sdp.Parse(answer)
	if err != nil {
		l.log.Info("sip: could not read the answer", "err", err)
		return false
	}
	stream, ok := session.Audio()
	if !ok || stream.Port == 0 {
		return false
	}
	// The answer names exactly one codec: whichever of ours it accepted.
	choice, ok := chooseCodec(stream)
	if !ok {
		l.log.Info("sip: the answer chose a codec we cannot carry",
			"chosen", offeredNames(stream))
		return false
	}
	md.agree(choice)
	md.rtp.SetDTMFPayload(choice.dtmfPT)
	md.pointAt(session, stream)
	// Tell the browser what to speak. Until this arrives it is sending Opus,
	// which is right for another browser and wrong for a telephone.
	md.leg.pushControl(map[string]any{"type": "codec", "codec": choice.name})
	return true
}

// pointAt aims the RTP session at the address in a description. The first
// packet that actually arrives may correct it, which is what gets audio
// through a NAT that rewrote the address on the way out.
func (md *media) pointAt(session *sdp.Session, stream sdp.Media) {
	host := session.ConnectionAddress(stream)
	if host == "" || stream.Port == 0 {
		return
	}
	addr, err := net.ResolveUDPAddr("udp4", net.JoinHostPort(host, strconv.Itoa(stream.Port)))
	if err != nil {
		return
	}
	md.rtp.SetRemote(addr)
}

func (md *media) remoteString() string {
	if a := md.rtp.Remote(); a != nil {
		return a.String()
	}
	return ""
}

// fromBrowser takes a packet the browser encoded and puts it on the wire.
func (md *media) fromBrowser(data []byte) {
	codec, flowing := md.current()
	if len(data) <= 5 || !flowing {
		return
	}
	// The browser may still be sending the previous codec for a packet or two
	// after the far end chose a different one. Those are not translatable, and
	// a receiver handed the wrong thing makes a far worse noise than a gap.
	if data[0] != hub.AudioType(codec.name) {
		return
	}
	payload := data[5:]
	marker := !md.sentFirst
	md.sentFirst = true
	if err := md.rtp.Send(codec.pt, marker, md.samples(codec, payload), payload); err != nil {
		md.line.log.Debug("sip: could not send audio", "err", err)
	}
}

// samples is how far one payload advances the RTP clock.
func (md *media) samples(codec codecChoice, payload []byte) uint32 {
	if codec.name != hub.CodecOpus {
		// One byte is one sample at 8 kHz, which is the whole of G.711.
		return uint32(len(payload))
	}
	// Opus runs on a 48 kHz clock whatever it was coded at, and the packet
	// says how long it is without being decoded.
	if pkt, err := opus.Parse(payload); err == nil && pkt.Duration > 0 {
		return uint32(pkt.Duration.Milliseconds()) * 48
	}
	return uint32(md.line.m.cfg.FrameMs) * 48
}

// fromNetwork takes a packet off the wire and hands it to the browser.
func (md *media) fromNetwork(pkt rtp.Packet) {
	codec, _ := md.current()
	switch {
	case codec.dtmfPT != 0 && pkt.PayloadType == codec.dtmfPT:
		// Somebody at the far end is pressing keys. Nothing here acts on them,
		// but a call that appears to do nothing is worth a line in the log.
		if len(pkt.Payload) >= 4 && pkt.Marker {
			md.line.log.Info("sip: keypad tone from the far end", "event", pkt.Payload[0])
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
	md.leg.push(ws.OpBinary,
		audioFrame(hub.AudioType(codec.name), md.extend(pkt.Sequence), pkt.Payload))
}

// extend widens the far end's 16 bit sequence number into the 32 bit one the
// browser reads, so that its loss counter reflects what the telephone network
// actually lost rather than restarting every eleven minutes.
func (md *media) extend(seq uint16) uint32 {
	md.seqMu.Lock()
	defer md.seqMu.Unlock()
	if !md.seenSeq {
		md.seenSeq = true
		md.lastSeq = seq
		return md.seqHigh<<16 | uint32(seq)
	}
	// A large backward step is a wrap; a small one is reordering, which UDP
	// does and which must not be counted as sixty five thousand packets.
	if seq < md.lastSeq && uint16(md.lastSeq-seq) > 0x8000 {
		md.seqHigh++
	}
	md.lastSeq = seq
	return md.seqHigh<<16 | uint32(seq)
}

func (md *media) close() {
	md.once.Do(func() {
		md.mu.Lock()
		md.flowing = false
		md.mu.Unlock()
		md.rtp.Close()
		md.leg.Close(ws.CloseNormal, "call ended")
	})
}

// sipAddr labels the leg in the hub's logs with the server the call came from,
// because "the other party" has an address worth seeing.
type sipAddr struct{ host string }

func (a sipAddr) Network() string { return "sip" }
func (a sipAddr) String() string  { return "sip:" + a.host }

// ---------------------------------------------------------------- codecs ---

// The payload numbers we offer. The static ones are fixed by RFC 3551; the two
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
	name   string // hub.CodecOpus, hub.CodecPCMU or hub.CodecPCMA
	pt     uint8
	dtmfPT uint8
}

// chooseCodec picks from what the far end offered. Opus first: it is what the
// browser already speaks, so choosing it means nothing anywhere has to touch
// the audio. Then A-law, which is what Europe uses, then mu-law.
func chooseCodec(m sdp.Media) (codecChoice, bool) {
	c := codecChoice{}
	if f, ok := m.FindByName("telephone-event", 8000); ok {
		c.dtmfPT = uint8(f.Payload)
	}
	if f, ok := m.FindByName("opus", 48000); ok {
		c.name, c.pt = hub.CodecOpus, uint8(f.Payload)
		return c, true
	}
	if f, ok := m.FindByName("PCMA", 8000); ok {
		c.name, c.pt = hub.CodecPCMA, uint8(f.Payload)
		return c, true
	}
	if f, ok := m.FindByName("PCMU", 8000); ok {
		c.name, c.pt = hub.CodecPCMU, uint8(f.Payload)
		return c, true
	}
	return c, false
}

// offerFormats is everything this server can carry, in the order it would
// rather have them.
func offerFormats(bitrate int) []sdp.Format {
	if bitrate <= 0 {
		bitrate = 24000
	}
	return []sdp.Format{
		{
			Payload: int(opusPayload), Name: "opus", Rate: 48000, Channels: 2,
			// The rtpmap always says two channels for Opus; the fmtp is where
			// a mono call is actually asked for.
			FMTP: fmt.Sprintf("useinbandfec=1;maxaveragebitrate=%d;stereo=0;sprop-stereo=0", bitrate),
		},
		{Payload: int(pcmaPayload), Name: "PCMA", Rate: 8000},
		{Payload: int(pcmuPayload), Name: "PCMU", Rate: 8000},
		{Payload: int(dtmfPayload), Name: "telephone-event", Rate: 8000, FMTP: "0-16"},
	}
}

// answerFormats names the one codec chosen, keeping the far end's own payload
// numbers, which are the only ones it will recognise.
func answerFormats(c codecChoice) []sdp.Format {
	var out []sdp.Format
	switch c.name {
	case hub.CodecOpus:
		out = append(out, sdp.Format{
			Payload: int(c.pt), Name: "opus", Rate: 48000, Channels: 2,
			FMTP: "useinbandfec=1;stereo=0;sprop-stereo=0",
		})
	case hub.CodecPCMA:
		out = append(out, sdp.Format{Payload: int(c.pt), Name: "PCMA", Rate: 8000})
	case hub.CodecPCMU:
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

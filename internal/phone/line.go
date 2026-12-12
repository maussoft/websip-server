package phone

import (
	"log/slog"
	"sync"
	"time"

	"github.com/mevdschee/websip-server/internal/baresip"
	"github.com/mevdschee/websip-server/internal/sdp"
	"github.com/mevdschee/websip-server/internal/sip"
)

// line is one registration, shared by every browser that has the account
// switched on.
//
// It is the sip.Handler for its own phone, so everything a registrar or a
// caller says arrives here first. What it does not decide is who takes a call:
// that is a question about browsers, and a line may have several.
type line struct {
	m    *Manager
	key  string // the account identity, which is what makes it shared
	acct baresip.Account
	log  *slog.Logger

	mu      sync.Mutex
	ph      *sip.Phone
	reg     sip.RegState
	detail  string
	stopped bool
	// gone is closed when stop has finished, so that a second caller waits for
	// the unregistering too rather than returning while it is under way.
	gone    chan struct{}
	members []*Device
	call    *call
	pending *pending
	park    *time.Timer
	// endedEarly is the id of a call that finished before this line had
	// finished taking hold of it. A far end that refuses the moment it sees an
	// INVITE gets its answer back before the dial has returned, so the ending
	// arrives first and finds nothing to end. Without this note the call that
	// follows claims the line for a call that is already over.
	endedEarly string
}

func newLine(m *Manager, key string, acct baresip.Account) *line {
	return &line{
		m: m, key: key, acct: acct, reg: sip.RegOff, gone: make(chan struct{}),
		log: m.log.With("account", acct.Label()),
	}
}

// add puts a browser on this registration.
func (l *line) add(d *Device) {
	l.mu.Lock()
	for _, m := range l.members {
		if m == d {
			l.mu.Unlock()
			return
		}
	}
	l.members = append(l.members, d)
	if l.park != nil {
		l.park.Stop()
		l.park = nil
	}
	n := len(l.members)
	l.mu.Unlock()
	if n > 1 {
		l.log.Info("another phone joined this account", "phones", n)
	}
}

// leave takes a browser off, and gives the registration up once the last one
// that could be woken has gone.
func (l *line) leave(d *Device) {
	l.mu.Lock()
	kept := l.members[:0]
	for _, m := range l.members {
		if m != d {
			kept = append(kept, m)
		}
	}
	l.members = kept
	left := len(l.members)
	l.mu.Unlock()

	l.report()
	if left > 0 {
		return
	}
	// Nobody is on it. Holding a registration open in order to ring pages that
	// will never open is worse than useless, because the caller waits on it.
	l.m.release(l)
}

// devices is the browsers on this registration.
func (l *line) devices() []*Device {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]*Device(nil), l.members...)
}

// shared reports how many browsers are on this registration.
func (l *line) shared() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.members)
}

// state is where the registration stands.
func (l *line) state() (string, string) {
	l.mu.Lock()
	state, detail := string(l.reg), l.detail
	l.mu.Unlock()
	if !l.acct.Registers() && state == string(sip.RegOff) {
		return "outbound", "not registering, so calls can only go out"
	}
	return state, detail
}

// usable reports whether this registration can carry a call out.
func (l *line) usable() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.ph != nil
}

func (l *line) phone() *sip.Phone {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.ph
}

// busy reports whether this line already has a call on it.
func (l *line) busy() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.call != nil || l.pending != nil
}

// info is one account as the browser that configured it paints it. The name is
// that browser's own; the state belongs to the registration.
func (a *acct) info() AccountInfo {
	switch {
	case a.err != nil:
		return AccountInfo{
			ID: a.id, Line: a.num, Name: a.label(), Config: a.config,
			State: "unreadable", Detail: a.err.Error(),
		}
	case !a.enabled:
		return AccountInfo{
			ID: a.id, Line: a.num, Name: a.parsed.Label(), Address: a.parsed.Address(),
			Server: serverOf(a.parsed), Config: a.config, Enabled: false,
			State: "off", Detail: "switched off on this phone",
		}
	case a.ln.Load() == nil:
		return AccountInfo{
			ID: a.id, Line: a.num, Name: a.parsed.Label(), Address: a.parsed.Address(),
			Server: serverOf(a.parsed), Config: a.config, Enabled: true, State: "off",
		}
	}
	state, detail := a.ln.Load().state()
	shared := a.ln.Load().shared()
	if shared < 2 {
		shared = 0
	}
	return AccountInfo{
		ID: a.id, Line: a.num, Name: a.parsed.Label(), Address: a.parsed.Address(),
		Server: serverOf(a.parsed), State: state, Detail: detail,
		Config: a.config, Warnings: a.parsed.Warnings, Enabled: true, Shared: shared,
	}
}

// start brings the registration up. It returns at once; registering happens on
// the phone's own goroutine and reports itself through Registration.
func (l *line) start() {
	ph := sip.New(sip.Account{
		Server:      l.acct.Host,
		Port:        l.acct.Port,
		Transport:   l.acct.Transport,
		Domain:      l.acct.Domain,
		User:        l.acct.User,
		AuthUser:    l.acct.AuthUser,
		Password:    l.acct.Password,
		DisplayName: l.acct.Name,
		Expires:     l.acct.RegInterval,
		Register:    l.acct.Registers(),
		PublicHost:  l.m.cfg.PublicHost,
	}, l, l.log)

	l.mu.Lock()
	if l.stopped {
		l.mu.Unlock()
		return
	}
	l.ph, l.reg, l.detail = ph, sip.RegRegistering, ""
	l.mu.Unlock()

	l.trace("starting on " + serverOf(l.acct))
	if err := ph.Start(); err != nil {
		l.mu.Lock()
		l.reg, l.detail = sip.RegFailed, err.Error()
		l.mu.Unlock()
		l.log.Info("sip: could not start the account", "err", err)
		l.trace("could not start: " + err.Error())
		l.report()
		return
	}
	l.log.Info("sip: account up", "server", l.acct.Host, "user", l.acct.User,
		"transport", l.acct.Transport, "register", l.acct.Registers())
}

func (l *line) stop() {
	l.mu.Lock()
	if l.stopped {
		l.mu.Unlock()
		<-l.gone
		return
	}
	l.stopped = true
	defer close(l.gone)
	ph, held, call := l.ph, l.pending, l.call
	l.ph, l.pending, l.call = nil, nil, nil
	if l.park != nil {
		l.park.Stop()
		l.park = nil
	}
	l.mu.Unlock()

	if held != nil {
		held.stop()
		held.call.Reject(480, "")
	}
	if call != nil {
		call.hangup("the account was given up")
	}
	if ph != nil {
		ph.Stop()
	}
}

// report tells every browser on this registration where it stands.
func (l *line) report() {
	for _, d := range l.devices() {
		d.report()
	}
}

// trace puts a line in the log of every browser on this registration, under
// whatever each of them calls the account.
func (l *line) trace(text string) {
	for _, d := range l.devices() {
		name := l.acct.Label()
		if a := d.acctFor(l); a != nil {
			name = a.label()
		}
		d.trace.event(name, text)
	}
}

// --------------------------------------------------------- sip.Handler -----

func (l *line) Registration(state sip.RegState, detail string) {
	l.mu.Lock()
	l.reg, l.detail = state, detail
	l.mu.Unlock()
	if detail != "" {
		l.trace(string(state) + ": " + detail)
	} else {
		l.trace(string(state))
	}
	l.report()
}

// Trace puts every SIP message in the log the page can open. This is the whole
// reason a wrong password is answerable on the screen rather than only in a
// server's journal.
func (l *line) Trace(out bool, m *sip.Message) {
	for _, d := range l.devices() {
		name := l.acct.Label()
		if a := d.acctFor(l); a != nil {
			name = a.label()
		}
		d.trace.message(name, out, m)
	}
}

// Incoming is a call arriving on this account. Which browsers it goes in front
// of is decided in call.go, because a registration may have several.
func (l *line) Incoming(c *sip.Call, offer []byte) {
	l.incoming(c, offer)
}

func (l *line) Progress(c *sip.Call, code int, early []byte) {
	call := l.callFor(c)
	if call == nil {
		return
	}
	if code == 180 {
		call.setState("ringing")
		l.log.Info("sip: the far end is ringing")
	}
	// A 183 usually carries the network's own ringback, or a recorded
	// announcement explaining why the call will not go through. Either is
	// worth more than a tone the page generates itself, so let it through and
	// tell the browser to stop making its own noise over it.
	if _, flowing := call.current(); len(early) > 0 && !flowing {
		if call.applyAnswer(early) {
			call.setState("early")
			chosen, _ := call.current()
			l.log.Info("sip: early media from the far end", "codec", chosen.name)
		}
	}
	call.report()
}

func (l *line) Answered(c *sip.Call, answer []byte) {
	call := l.callFor(c)
	if call == nil {
		return
	}
	if len(answer) > 0 {
		call.applyAnswer(answer)
	}
	call.setState("up")
	chosen, _ := call.current()
	l.log.Info("sip: connected", "codec", chosen.name, "remote", call.remoteString())
	call.report()
}

func (l *line) Ended(c *sip.Call, reason string) {
	l.ended(c, reason)
}

// ------------------------------------------------------------- offering ----

// offer is the session description this account puts in an INVITE: everything
// it can carry, in the order audio_codecs asked for.
//
// The preference belongs to the registration rather than to a browser, so it
// is the one the first browser to configure the account asked for. It is a
// tuning knob almost nobody sets, and splitting a registration over it would
// cost the thing this whole arrangement exists to give.
func (l *line) offer(host string, port int) []byte {
	return sdp.Offer{
		Address:   host,
		Port:      port,
		SessionID: uint64(port),
		Version:   1,
		Formats:   offerFormats(codecsOf(l.acct), l.m.cfg.Audio.Bitrate),
		Ptime:     l.m.cfg.Audio.FrameMs,
	}.Build()
}

func (l *line) endedEarlyID() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.endedEarly
}

func (l *line) clearEndedEarly() {
	l.mu.Lock()
	l.endedEarly = ""
	l.mu.Unlock()
}

func (l *line) noteEndedEarly(id string) {
	l.mu.Lock()
	l.endedEarly = id
	l.mu.Unlock()
}

package phone

import (
	"log/slog"
	"sync"

	"github.com/mevdschee/websocket-audio-server/internal/baresip"
	"github.com/mevdschee/websocket-audio-server/internal/sdp"
	"github.com/mevdschee/websocket-audio-server/internal/sip"
)

// account is one line of the configuration, registered.
//
// It is the sip.Handler for its own phone, so everything a registrar or a
// caller says arrives here first and is passed on to the Device, which is the
// only thing that knows whether there is anybody to take a call.
type account struct {
	d      *Device
	id     string // the index in the list, which is what the page dials with
	line   int    // which line of the config text it came from
	config string // the line as typed
	acct   baresip.Account
	err    error // the line did not read, and nothing was started
	log    *slog.Logger

	mu      sync.Mutex
	ph      *sip.Phone
	reg     sip.RegState
	detail  string
	stopped bool
	// endedEarly is the id of a call that finished before this account had
	// finished taking hold of it. A far end that refuses the moment it sees an
	// INVITE gets its answer back before the dial has returned, so the ending
	// arrives first and finds nothing to end. Without this note the call that
	// follows claims the line for a call that is already over.
	endedEarly string
}

func newAccount(d *Device, id string, r baresip.Result) *account {
	a := &account{
		d: d, id: id, line: r.Line, config: r.Config,
		acct: r.Account, err: r.Err,
		reg: sip.RegOff,
	}
	a.log = d.log.With("account", a.label())
	return a
}

// label is what this account is called: its display name, or its address when
// it has none. It is what the page shows and what goes in front of a caller
// id in a notification.
func (a *account) label() string {
	if a.err != nil {
		return "line " + itoa(a.line)
	}
	return a.acct.Label()
}

// info is this account as the page paints it.
func (a *account) info() AccountInfo {
	if a.err != nil {
		return AccountInfo{
			ID: a.id, Line: a.line, Name: a.label(), Config: a.config,
			State: "unreadable", Detail: a.err.Error(),
		}
	}
	a.mu.Lock()
	state, detail := string(a.reg), a.detail
	a.mu.Unlock()
	if !a.acct.Registers() && state == string(sip.RegOff) {
		state, detail = "outbound", "not registering, so calls can only go out"
	}
	return AccountInfo{
		ID: a.id, Line: a.line, Name: a.acct.Label(), Address: a.acct.Address(),
		Server: serverOf(a.acct), State: state, Detail: detail,
		Config: a.config, Warnings: a.acct.Warnings,
	}
}

// start brings the account up. It returns at once; registering happens on the
// phone's own goroutine and reports itself through Registration.
func (a *account) start() {
	if a.err != nil {
		a.d.trace.event(a.label(), "this line could not be read: "+a.err.Error())
		return
	}
	ph := sip.New(sip.Account{
		Server:      a.acct.Host,
		Port:        a.acct.Port,
		Transport:   a.acct.Transport,
		Domain:      a.acct.Domain,
		User:        a.acct.User,
		AuthUser:    a.acct.AuthUser,
		Password:    a.acct.Password,
		DisplayName: a.acct.Name,
		Expires:     a.acct.RegInterval,
		Register:    a.acct.Registers(),
		PublicHost:  a.d.m.cfg.PublicHost,
	}, a, a.log)

	a.mu.Lock()
	a.ph, a.reg, a.detail = ph, sip.RegRegistering, ""
	a.mu.Unlock()

	a.d.trace.event(a.label(), "starting on "+serverOf(a.acct))
	if err := ph.Start(); err != nil {
		a.mu.Lock()
		a.reg, a.detail = sip.RegFailed, err.Error()
		a.mu.Unlock()
		a.log.Info("sip: could not start the account", "err", err)
		a.d.trace.event(a.label(), "could not start: "+err.Error())
		a.d.report()
		return
	}
	a.log.Info("sip: account up", "server", a.acct.Host, "user", a.acct.User,
		"transport", a.acct.Transport, "register", a.acct.Registers())
}

func (a *account) stop() {
	a.mu.Lock()
	if a.stopped {
		a.mu.Unlock()
		return
	}
	a.stopped = true
	ph := a.ph
	a.ph = nil
	a.mu.Unlock()
	if ph != nil {
		ph.Stop()
	}
}

func (a *account) phone() *sip.Phone {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.ph
}

// --------------------------------------------------------- sip.Handler -----

func (a *account) Registration(state sip.RegState, detail string) {
	a.mu.Lock()
	a.reg, a.detail = state, detail
	a.mu.Unlock()
	if detail != "" {
		a.d.trace.event(a.label(), string(state)+": "+detail)
	} else {
		a.d.trace.event(a.label(), string(state))
	}
	a.d.report()
}

// Trace puts every SIP message in the log the page can open. This is the whole
// reason a wrong password is answerable on the screen rather than only in a
// server's journal.
func (a *account) Trace(out bool, m *sip.Message) {
	a.d.trace.message(a.label(), out, m)
}

// Incoming is a call arriving on this account. Whether anybody can take it is
// the phone's decision, not the account's: there is one handset between all of
// them.
func (a *account) Incoming(c *sip.Call, offer []byte) {
	a.d.incoming(a, c, offer)
}

func (a *account) Progress(c *sip.Call, code int, early []byte) {
	call := a.d.callFor(c)
	if call == nil {
		return
	}
	if code == 180 {
		call.setState("ringing")
		a.log.Info("sip: the far end is ringing")
	}
	// A 183 usually carries the network's own ringback, or a recorded
	// announcement explaining why the call will not go through. Either is
	// worth more than a tone the page generates itself, so let it through and
	// tell the browser to stop making its own noise over it.
	if _, flowing := call.current(); len(early) > 0 && !flowing {
		if call.applyAnswer(early) {
			call.setState("early")
			chosen, _ := call.current()
			a.log.Info("sip: early media from the far end", "codec", chosen.name)
		}
	}
	a.d.reportCall()
}

func (a *account) Answered(c *sip.Call, answer []byte) {
	call := a.d.callFor(c)
	if call == nil {
		return
	}
	if len(answer) > 0 {
		call.applyAnswer(answer)
	}
	call.setState("up")
	chosen, _ := call.current()
	a.log.Info("sip: connected", "codec", chosen.name, "remote", call.remoteString())
	a.d.reportCall()
}

func (a *account) Ended(c *sip.Call, reason string) {
	a.d.ended(a, c, reason)
}

// ------------------------------------------------------------- offering ----

// offer is the session description this account puts in an INVITE: everything
// it can carry, in the order audio_codecs asked for.
func (a *account) offer(host string, port int) []byte {
	return sdp.Offer{
		Address:   host,
		Port:      port,
		SessionID: uint64(port),
		Version:   1,
		Formats:   offerFormats(codecsOf(a.acct), a.d.m.cfg.Audio.Bitrate),
		Ptime:     a.d.m.cfg.Audio.FrameMs,
	}.Build()
}

// registered reports whether this account can be dialled from.
func (a *account) usable() bool {
	if a.err != nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.ph != nil
}

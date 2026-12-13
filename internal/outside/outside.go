// Package outside connects the core to the telephone network, over SIP accounts
// that people have at a provider. It is the only edge of the new protocol where
// there is any SIP, and nothing it sees goes to the log.
package outside

import (
	"errors"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mevdschee/websip-server/internal/baresip"
	"github.com/mevdschee/websip-server/internal/core"
	"github.com/mevdschee/websip-server/internal/public"
	"github.com/mevdschee/websip-server/internal/sip"
)

// minRegister keeps an account from registering more often than is of use to
// anybody, at somebody else's server.
const minRegister = 60

// Config is how lines are run.
type Config struct {
	RTPLow, RTPHigh int
	// PublicHost is the address to tell a provider, if it cannot be worked out.
	PublicHost string
	// AllowLocal lets a line reach addresses that are not on the public
	// internet, for a PBX on one's own network.
	AllowLocal bool
	Audio      core.Audio
	// RetryAfter is how long to wait with a provider that cannot be found.
	RetryAfter time.Duration
}

// Lines opens them. It implements core.Lines.
type Lines struct {
	cfg  Config
	open sync.WaitGroup
}

// New makes one.
func New(cfg Config) *Lines {
	if cfg.RetryAfter <= 0 {
		cfg.RetryAfter = time.Minute
	}
	if cfg.Audio.FrameMs <= 0 {
		cfg.Audio.FrameMs = 20
	}
	return &Lines{cfg: cfg}
}

// Wait returns when every line that was closed has signed off at its provider,
// or after the time given.
func (l *Lines) Wait(most time.Duration) {
	done := make(chan struct{})
	go func() { l.open.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(most):
	}
}

func (l *Lines) permit(ip net.IP) error {
	if l.cfg.AllowLocal || public.Is(ip) {
		return nil
	}
	return errors.New("that server is not on the public internet")
}

func (l *Lines) read(account, password string) (baresip.Account, error) {
	a, err := baresip.Parse(account)
	if err != nil {
		return a, err
	}
	if password != "" {
		a.Password = password
	}
	for _, s := range []string{a.Name, a.User, a.Password, a.AuthUser, a.Domain, a.Host} {
		if strings.ContainsFunc(s, func(r rune) bool { return r < ' ' || r == 0x7f }) {
			return a, errors.New("there is something in it that cannot be seen")
		}
	}
	if a.RegInterval > 0 && a.RegInterval < minRegister {
		a.RegInterval = minRegister
	}
	// A name is looked up when it is used. This is for who types in an address.
	if ip := net.ParseIP(strings.Trim(a.Host, "[]")); ip != nil {
		return a, l.permit(ip)
	}
	return a, nil
}

// Check implements core.Lines.
func (l *Lines) Check(account, password string) (core.LineInfo, error) {
	a, err := l.read(account, password)
	if err != nil {
		return core.LineInfo{}, err
	}
	return core.LineInfo{
		Address: a.Address(), Server: a.Domain, Port: a.Port, User: a.User, Login: a.AuthUser,
		Transport: a.Transport, Incoming: a.Registers(),
	}, nil
}

// Open implements core.Lines.
func (l *Lines) Open(account, password string, owner core.LineOwner) (core.Line, error) {
	a, err := l.read(account, password)
	if err != nil {
		return nil, err
	}
	n := &line{
		lines: l, acct: a, owner: owner, calls: map[*sip.Call]*call{},
		closed: make(chan struct{}), more: make(chan struct{}, 1),
	}
	n.ph = sip.New(sip.Account{
		Server: a.Host, Port: a.Port, Transport: a.Transport, Domain: a.Domain,
		User: a.User, AuthUser: a.AuthUser, Password: a.Password, DisplayName: a.Name,
		Expires: a.RegInterval, Register: a.Registers(), PublicHost: l.cfg.PublicHost,
		Permit: l.permit,
	}, n, slog.New(slog.NewTextHandler(io.Discard, nil)))
	l.open.Add(1)
	go n.work()
	n.do(n.start)
	return n, nil
}

// line is one account that is in use. It implements core.Line and sip.Handler.
//
// Nothing the core asks may wait, so everything that could is a job, and the
// jobs of a line are done one by one.
type line struct {
	lines *Lines
	acct  baresip.Account
	owner core.LineOwner
	ph    *sip.Phone
	// started is for jobs only. A phone that has not started never answers.
	started bool

	closed    chan struct{}
	closeOnce sync.Once

	jobsMu sync.Mutex
	jobs   []func()
	more   chan struct{}

	// dialing is held while a call is placed. The far end can refuse it before
	// Dial has returned, and what it says then has to wait until it is known
	// which call it is about.
	dialing sync.Mutex
	mu      sync.Mutex
	calls   map[*sip.Call]*call
}

func (n *line) do(job func()) {
	n.jobsMu.Lock()
	defer n.jobsMu.Unlock()
	n.jobs = append(n.jobs, job)
	select {
	case n.more <- struct{}{}:
	default:
	}
}

func (n *line) work() {
	defer n.lines.open.Done()
	for {
		n.doJobs()
		select {
		case <-n.more:
		case <-n.closed:
			n.doJobs() // a call that was ended just before
			n.ph.Stop()
			return
		}
	}
}

func (n *line) doJobs() {
	for {
		n.jobsMu.Lock()
		if len(n.jobs) == 0 {
			n.jobsMu.Unlock()
			return
		}
		job := n.jobs[0]
		n.jobs = n.jobs[1:]
		n.jobsMu.Unlock()
		job()
	}
}

func (n *line) isClosed() bool {
	select {
	case <-n.closed:
		return true
	default:
		return false
	}
}

func (n *line) start() {
	if n.isClosed() {
		return
	}
	if err := n.ph.Start(); err != nil {
		if n.isClosed() {
			return
		}
		n.owner.LineState(core.LineFailed, startError(err))
		time.AfterFunc(n.lines.cfg.RetryAfter, func() { n.do(n.start) })
		return
	}
	n.started = true
	if !n.acct.Registers() {
		n.owner.LineState(core.LineOutbound, "")
	}
}

// startError is why a provider cannot be reached, without the addresses that
// are in the errors of the network.
func startError(err error) string {
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return "there is no server with that name"
	}
	if errors.Is(err, sip.ErrNotPermitted) {
		return "that server is not on the public internet"
	}
	return "the server cannot be reached"
}

// Close implements core.Line.
func (n *line) Close() { n.closeOnce.Do(func() { close(n.closed) }) }

// Dial implements core.Line.
func (n *line) Dial(to string) core.Outside {
	c := &call{line: n}
	n.do(func() { n.dial(c, to) })
	return c
}

func (n *line) dial(c *call, to string) {
	if !n.started || n.isClosed() {
		n.owner.LineEnded(c, "failed", "the line cannot be used now")
		return
	}
	media, err := n.openMedia()
	if err != nil {
		n.owner.LineEnded(c, "failed", "there is no free audio port on this server")
		return
	}
	offer := n.describe(media, offerFormats(preferred(n.acct), n.lines.cfg.Audio.Bitrate))

	n.dialing.Lock()
	defer n.dialing.Unlock()
	sc, err := n.ph.Dial(to, offer)
	if err != nil {
		media.Close()
		detail := "the line cannot be used now"
		if errors.Is(err, sip.ErrBusy) {
			detail = "the line is in use"
		}
		n.owner.LineEnded(c, "failed", detail)
		return
	}
	c.begin(sc, media)
	n.keep(sc, c)
}

func (n *line) keep(sc *sip.Call, c *call) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.calls[sc] = c
}

func (n *line) callFor(sc *sip.Call) *call {
	n.dialing.Lock()
	defer n.dialing.Unlock()
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.calls[sc]
}

// --------------------------------------------------------- sip.Handler -----

// Registration implements sip.Handler.
func (n *line) Registration(state sip.RegState, detail string) {
	if n.isClosed() {
		return
	}
	switch state {
	case sip.RegRegistered:
		n.owner.LineState(core.LineRegistered, "")
	case sip.RegRegistering:
		n.owner.LineState(core.LineRegistering, "")
	case sip.RegFailed:
		if statusOf(detail) == 0 && !strings.Contains(detail, "credentials") {
			// From this end of the wire, and it can have addresses in it.
			detail = "the server does not answer"
		}
		n.owner.LineState(core.LineFailed, detail)
	}
}

// Incoming implements sip.Handler.
func (n *line) Incoming(sc *sip.Call, offer []byte) {
	remote, chosen, err := n.choose(offer)
	if err != nil || n.isClosed() {
		sc.Reject(488, "")
		return
	}
	media, err := n.openMedia()
	if err != nil {
		sc.Reject(503, "")
		return
	}
	c := &call{line: n, incoming: true}
	c.answer = n.describe(media, answerFormats(chosen))
	c.begin(sc, media)
	c.agree(remote, chosen)
	n.keep(sc, c)
	sc.Ring()
	n.owner.LineIncoming(c, sc.Remote.URI.User, sc.Remote.Display, chosen.name)
}

// Progress implements sip.Handler.
func (n *line) Progress(sc *sip.Call, _ int, early []byte) {
	c := n.callFor(sc)
	if c == nil || len(early) == 0 || c.agreed() {
		return
	}
	// Often the ringing of the network itself, or somebody explaining why the
	// call will not go through.
	if remote, chosen, err := n.choose(early); err == nil {
		c.agree(remote, chosen)
		c.flow()
		n.owner.LineEarly(c, chosen.name)
	}
}

// Answered implements sip.Handler.
func (n *line) Answered(sc *sip.Call, answer []byte) {
	c := n.callFor(sc)
	if c == nil {
		return
	}
	if len(answer) > 0 {
		remote, chosen, err := n.choose(answer)
		if err != nil {
			c.Hangup("failed")
			n.owner.LineEnded(c, "failed", err.Error())
			return
		}
		c.agree(remote, chosen)
	}
	if !c.agreed() {
		c.Hangup("failed")
		n.owner.LineEnded(c, "failed", "the other side did not say where its audio goes")
		return
	}
	c.flow()
	c.mu.Lock()
	c.up = true
	codec := c.codec.name
	c.mu.Unlock()
	n.owner.LineUp(c, codec)
}

// Ended implements sip.Handler.
func (n *line) Ended(sc *sip.Call, reason string) {
	c := n.callFor(sc)
	if c == nil {
		return
	}
	n.mu.Lock()
	delete(n.calls, sc)
	n.mu.Unlock()
	up := c.finish()
	why, detail := because(reason, up)
	n.owner.LineEnded(c, why, detail)
}

// statusOf is the number that what a provider said begins with, or 0.
func statusOf(s string) int {
	number, _, _ := strings.Cut(s, " ")
	code, err := strconv.Atoi(number)
	if err != nil || code < 300 || code > 699 {
		return 0
	}
	return code
}

// because translates how a call ended into the reasons of the protocol. What a
// provider said is only worth repeating if it is none of the usual things.
func because(reason string, up bool) (why, detail string) {
	code := statusOf(reason)
	switch {
	case code == 486 || code == 600:
		return "busy", ""
	case code == 603:
		return "declined", ""
	case code == 480 || code == 408 || code == 487:
		return "no-answer", ""
	case code != 0:
		return "failed", reason
	case reason == "the other party hung up" || reason == "the caller gave up" || reason == "hung up" ||
		reason == "cancelled" || reason == "declined":
		return "hangup", ""
	case up:
		return "failed", ""
	case strings.Contains(reason, "credentials"):
		return "failed", reason
	}
	return "failed", "the server does not answer"
}

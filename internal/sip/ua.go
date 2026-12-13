package sip

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Account is what a phone needs in order to log in somewhere. It is the same
// handful of fields a desk phone asks for on its settings page.
type Account struct {
	Server      string // registrar host, or host:port
	Port        int    // used when Server carries no port
	Transport   string // "udp" or "tcp"
	Domain      string // the SIP domain in From and To; defaults to the server host
	User        string // the extension or number this phone answers as
	AuthUser    string // the digest username, when it differs from User
	Password    string
	DisplayName string
	Expires     int  // requested registration lifetime, in seconds
	Register    bool // false makes this an outbound only line
	PublicHost  string
	// Permit is asked before anything is sent to the server, with the address
	// its name turned out to have. Without one every address will do.
	Permit func(ip net.IP) error
}

// ErrNotPermitted is the server having an address that Permit refused.
var ErrNotPermitted = errors.New("sip: that address is not permitted")

// authUser is the name to authenticate as, which is usually but not always the
// name the phone answers to.
func (a Account) authUser() string {
	if a.AuthUser != "" {
		return a.AuthUser
	}
	return a.User
}

// domain is the right hand side of this phone's own address. A provider often
// authenticates against one hostname and expects a different one in From,
// which is why this is not simply the server.
func (a Account) domain() string {
	if a.Domain != "" {
		return a.Domain
	}
	host, _, err := net.SplitHostPort(a.Server)
	if err != nil {
		return a.Server
	}
	return host
}

// serverAddr is the host:port to open the transport to.
func (a Account) serverAddr() string {
	if _, _, err := net.SplitHostPort(a.Server); err == nil {
		return a.Server
	}
	port := a.Port
	if port == 0 {
		port = 5060
	}
	return net.JoinHostPort(a.Server, strconv.Itoa(port))
}

// RegState is where the phone stands with its registrar.
type RegState string

const (
	RegOff         RegState = "off"
	RegRegistering RegState = "registering"
	RegRegistered  RegState = "registered"
	RegFailed      RegState = "failed"
)

// Handler receives everything that happens to a phone. Every method is called
// from a goroutine of the phone's own, in order, and may call back into the
// phone without deadlocking.
type Handler interface {
	Registration(state RegState, detail string)
	Incoming(c *Call, offer []byte)
	Progress(c *Call, code int, earlyMedia []byte)
	Answered(c *Call, answer []byte)
	Ended(c *Call, reason string)
}

// ---------------------------------------------------------------- the call --

type callState int

const (
	callInit callState = iota
	callCalling
	callRinging
	callAnswering
	callUp
	callEnded
)

// Call is one dialog. A phone runs at most one, which is what makes a desk
// phone a desk phone rather than a switch.
type Call struct {
	phone *Phone

	ID      string // Call-ID
	Inbound bool
	Remote  Addr // the other party, for the caller id on screen

	localTag  string
	remoteTag string
	localSeq  int
	target    URI      // where in-dialog requests go, from their Contact
	route     []string // Record-Route, in the order requests must traverse it

	// authTries counts the challenges answered for this call, so a server that
	// keeps asking cannot keep the phone re-inviting.
	authTries int

	invite    *Message // the inbound INVITE, kept to build responses against
	from      net.Addr // where it arrived from, which is where replies go
	localSDP  []byte
	state     callState
	cancelled bool

	// Session timers (RFC 4028). A provider that asks for one will tear the
	// call down if nothing refreshes it, so a phone that ignores them drops
	// long calls for no visible reason.
	sessionExpires time.Duration
	refreshAt      time.Time
}

// Ring sends 180, which is what makes the caller hear ringback.
func (c *Call) Ring() { c.phone.post(func() { c.ring() }) }

// Answer accepts the call with our own session description.
func (c *Call) Answer(sdp []byte) { c.phone.post(func() { c.answer(sdp) }) }

// Reject turns the call away. Use 486 for busy and 603 to decline.
func (c *Call) Reject(code int, reason string) {
	c.phone.post(func() { c.reject(code, reason) })
}

// Hangup ends the call, whichever stage it is at: a call that was never
// answered is cancelled, and one that was is ended with BYE.
func (c *Call) Hangup() { c.phone.post(func() { c.hangup() }) }

// --------------------------------------------------------------- the phone --

// Phone is one SIP account: it registers, it answers, it dials. It owns a
// single goroutine and every piece of its state lives on it, so there are no
// locks below this line.
type Phone struct {
	acct Account
	log  *slog.Logger
	h    Handler
	// trace is where the messages go when the handler asked to see them.
	trace func(out bool, m *Message)

	tp Transport

	// advertised is what we put in Contact: the local address until the
	// registrar tells us what it actually sees, which is how a phone behind
	// NAT learns where it is.
	//
	// These three are the one part of a phone that is read from outside its
	// own goroutine: whoever is opening an audio port asks where to tell the
	// far end to send, and that is the same address the signalling advertises.
	// Hence the lock, which is the only one below this line.
	addrMu      sync.Mutex
	advertised  *net.TCPAddr
	learnedHost string
	learnedPort int

	reg      RegState
	regSeq   int
	regCall  string
	regTag   string
	regTimer time.Time
	auth     *Challenge
	authNC   nonceCounter
	// regAuthTries counts the challenges answered for the registration being
	// attempted now. It goes back to zero when a fresh attempt starts.
	regAuthTries int

	call *Call

	// client is the one outstanding request we are waiting on a final response
	// for. A phone never has more than a couple in flight, so a single slot
	// plus the registration's own is enough.
	pending map[string]*clientTx

	// answered remembers what we last replied to a request, so a retransmitted
	// request over UDP gets the same answer instead of a second call.
	answered map[string]*serverTx

	cmds      chan func()
	events    chan func()
	quit      chan struct{}
	closeOnce sync.Once
	// life covers starting and stopping, which may come from different
	// goroutines and in either order. A phone once stopped never starts.
	life    sync.Mutex
	started bool
	stopped bool
}

// clientTx is a request we sent and are waiting on.
type clientTx struct {
	req      *Message
	dst      net.Addr
	method   string
	interval time.Duration
	nextAt   time.Time
	endAt    time.Time
	onFinal  func(*Message)
	onFail   func(error)
}

// serverTx is the last response we gave to a request, kept so that a
// retransmission of that request gets the same answer.
type serverTx struct {
	response *Message
	dst      net.Addr
	// callID and cseq identify the dialog rather than the transaction. They
	// exist because the ACK to a 2xx is a transaction of its own and carries a
	// branch of its own, so it can only be matched to the answer it
	// acknowledges by the dialog the two share.
	callID string
	cseq   int
	// retransmit is set for a 2xx to an INVITE, which is the one response a
	// user agent has to repeat until it is acknowledged.
	retransmit bool
	interval   time.Duration
	nextAt     time.Time
	endAt      time.Time
	expiresAt  time.Time
}

// registerRetry is how long to wait before trying a registration that failed.
// It is long on purpose: whatever is wrong is not going to be fixed by asking
// again immediately, and the far end is somebody else's server.
const registerRetry = 60 * time.Second

const (
	timerT1 = 500 * time.Millisecond
	timerT2 = 4 * time.Second
	// timerB is how long an INVITE keeps trying before the far end is declared
	// unreachable: 64*T1, as RFC 3261 puts it.
	timerB = 32 * time.Second
	// tick drives every timer in the phone. Retransmission is the only thing
	// with a deadline tighter than a second, and it starts at 500 ms.
	tick = 100 * time.Millisecond
)

// New creates a phone. Nothing happens on the network until Start.
func New(acct Account, h Handler, log *slog.Logger) *Phone {
	if log == nil {
		log = slog.Default()
	}
	if acct.Expires <= 0 {
		acct.Expires = 300
	}
	if acct.Transport == "" {
		acct.Transport = "udp"
	}
	p := &Phone{
		acct:     acct,
		log:      log,
		h:        h,
		reg:      RegOff,
		pending:  map[string]*clientTx{},
		answered: map[string]*serverTx{},
		cmds:     make(chan func(), 64),
		events:   make(chan func(), 64),
		quit:     make(chan struct{}),
	}
	if t, ok := h.(Tracer); ok {
		p.trace = t.Trace
	}
	return p
}

// Account returns the account this phone runs, with the password blanked so it
// can be logged or reported without care.
func (p *Phone) Account() Account {
	a := p.acct
	a.Password = ""
	return a
}

// post runs fn on the phone's goroutine.
func (p *Phone) post(fn func()) {
	select {
	case p.cmds <- fn:
	case <-p.quit:
	}
}

// emit runs fn on the handler's goroutine, which is separate so that a handler
// may call straight back into the phone.
func (p *Phone) emit(fn func()) {
	select {
	case p.events <- fn:
	case <-p.quit:
	}
}

// Start opens the transport and, if the account asks for it, registers.
func (p *Phone) Start() error {
	tp, err := dialPermitted(p.acct.Transport, p.acct.serverAddr(), 0, p.acct.Permit, Events{
		Message: func(m *Message, from net.Addr) { p.post(func() { p.receive(m, from) }) },
		Up:      func() { p.post(p.transportUp) },
		Down:    func(err error) { p.post(func() { p.transportDown(err) }) },
	}, p.log)
	if err != nil {
		return err
	}
	// Opening the transport can take seconds, and the phone may have been
	// stopped in the meantime.
	p.life.Lock()
	defer p.life.Unlock()
	if p.stopped {
		tp.Close()
		return errors.New("sip: the phone was stopped before it started")
	}
	p.tp = tp
	if p.trace != nil {
		p.tp = traced{Transport: tp, trace: p.trace}
	}
	p.advertised = tp.Local()
	p.started = true
	go p.dispatch()
	go p.run()
	return nil
}

// Stop unregisters and closes the transport. It waits briefly for the
// unregistration to be sent, because a registrar that is not told keeps
// sending calls at a phone that is gone.
func (p *Phone) Stop() {
	p.life.Lock()
	p.stopped = true
	started := p.started
	p.life.Unlock()
	if !started {
		return
	}
	done := make(chan struct{})
	p.post(func() {
		if p.call != nil && p.call.state != callEnded {
			p.call.hangup()
		}
		if p.reg == RegRegistered || p.reg == RegRegistering {
			p.register(0)
		}
		close(done)
	})
	select {
	case <-done:
	case <-time.After(2 * time.Second):
	}
	// Give the last datagram a moment to leave before the socket shuts.
	time.Sleep(150 * time.Millisecond)
	p.closeOnce.Do(func() {
		close(p.quit)
		if p.tp != nil {
			p.tp.Close()
		}
	})
}

// dispatch runs handler callbacks in order, off the phone's own goroutine.
func (p *Phone) dispatch() {
	for {
		select {
		case <-p.quit:
			return
		case fn := <-p.events:
			fn()
		}
	}
}

func (p *Phone) run() {
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		select {
		case <-p.quit:
			return
		case fn := <-p.cmds:
			fn()
		case now := <-t.C:
			p.timers(now)
		}
	}
}

func (p *Phone) transportUp() {
	p.log.Info("sip: transport up", "server", p.acct.serverAddr(), "transport", p.tp.Protocol())
	p.addrMu.Lock()
	p.advertised = p.tp.Local()
	p.addrMu.Unlock()
	if p.acct.Register {
		p.register(p.acct.Expires)
	} else {
		p.setReg(RegOff, "not registering, outbound only")
	}
}

func (p *Phone) transportDown(err error) {
	detail := "connection lost"
	if err != nil {
		detail = err.Error()
	}
	p.log.Info("sip: transport down", "err", detail)
	// Everything in flight belonged to a connection that no longer exists.
	p.pending = map[string]*clientTx{}
	if p.acct.Register {
		p.setReg(RegFailed, detail)
	}
	if c := p.call; c != nil && c.state != callEnded {
		c.end("the connection to the server dropped")
	}
}

func (p *Phone) setReg(state RegState, detail string) {
	if p.reg == state && detail == "" {
		return
	}
	p.reg = state
	p.emit(func() { p.h.Registration(state, detail) })
}

// ------------------------------------------------------------ addressing ---

// contactURI is where the far end should send the next request. Behind NAT
// that is the address the registrar reported seeing, not the one the socket
// thinks it has.
func (p *Phone) contactURI() URI {
	host, port := p.advertisedHostPort()
	u := URI{Scheme: "sip", User: p.acct.User, Host: host, Port: port}
	if p.tp != nil && p.tp.Protocol() == "TCP" {
		// Without this a proxy will try to reach us over UDP, on a port
		// nothing is listening on.
		u.Params.Set("transport", "tcp")
	}
	return u
}

// address reads the three fields at once, so everything below works from one
// consistent view of where this phone thinks it is.
func (p *Phone) address() (adv *net.TCPAddr, host string, port int) {
	p.addrMu.Lock()
	defer p.addrMu.Unlock()
	return p.advertised, p.learnedHost, p.learnedPort
}

func (p *Phone) advertisedHostPort() (string, int) {
	adv, learnedHost, learnedPort := p.address()
	if p.acct.PublicHost != "" {
		host, portText, err := net.SplitHostPort(p.acct.PublicHost)
		if err != nil {
			return p.acct.PublicHost, p.localPort(adv)
		}
		port, _ := strconv.Atoi(portText)
		return host, port
	}
	if learnedHost != "" {
		port := learnedPort
		if port == 0 {
			port = p.localPort(adv)
		}
		return learnedHost, port
	}
	return p.localHost(adv), p.localPort(adv)
}

func (p *Phone) localHost(adv *net.TCPAddr) string {
	if adv != nil && adv.IP != nil && !adv.IP.IsUnspecified() {
		return adv.IP.String()
	}
	// A socket bound to every interface does not know which one it will use,
	// so ask the routing table which address reaches the server.
	if ip := outboundIP(p.acct.serverAddr()); ip != nil {
		return ip.String()
	}
	return "127.0.0.1"
}

func (p *Phone) localPort(adv *net.TCPAddr) int {
	if adv != nil && adv.Port != 0 {
		return adv.Port
	}
	return 5060
}

// MediaHost is the address to put in an SDP: where the far end should send
// audio. It is the same address the signalling advertises.
func (p *Phone) MediaHost() string {
	host, _ := p.advertisedHostPort()
	return host
}

// LocalIP is the address of the interface that reaches the server, which is
// what the RTP socket should bind to.
func (p *Phone) LocalIP() net.IP {
	adv, _, _ := p.address()
	if adv != nil && adv.IP != nil && !adv.IP.IsUnspecified() {
		return adv.IP
	}
	return outboundIP(p.acct.serverAddr())
}

// outboundIP asks the kernel which local address reaches a destination. A UDP
// socket needs no packet for this: connecting one only picks a route.
func outboundIP(addr string) net.IP {
	c, err := net.Dial("udp4", addr)
	if err != nil {
		return nil
	}
	defer c.Close()
	if a, ok := c.LocalAddr().(*net.UDPAddr); ok {
		return a.IP
	}
	return nil
}

// learnFrom reads the address the far end says it saw us at. A registrar that
// honours rport writes both into the Via it sends back, and that pair is the
// only way a phone behind NAT can describe itself correctly.
func (p *Phone) learnFrom(m *Message) {
	v, ok := m.TopVia()
	if !ok {
		return
	}
	host := v.Params.Get("received")
	port, _ := strconv.Atoi(v.Params.Get("rport"))
	if host == "" && port == 0 {
		return
	}
	adv, learnedHost, learnedPort := p.address()
	if host == "" {
		host = p.localHost(adv)
	}
	if port == 0 {
		port = p.localPort(adv)
	}
	if host == learnedHost && port == learnedPort {
		return
	}
	p.log.Info("sip: learned our public address", "host", host, "port", port)
	p.addrMu.Lock()
	p.learnedHost, p.learnedPort = host, port
	p.addrMu.Unlock()
}

// ------------------------------------------------------------- messaging ---

func newBranch() string { return "z9hG4bK" + randomHex(8) }
func newTag() string    { return randomHex(6) }
func newCallID() string { return randomHex(12) }

// userAgent names this phone in every message it sends.
const userAgent = "websip-server"

// allowed is the set of methods this phone will actually act on. Anything else
// gets a 405 quoting this list.
const allowed = "INVITE, ACK, CANCEL, BYE, OPTIONS, INFO, NOTIFY"

// request builds a request with the headers every one of them carries.
func (p *Phone) request(method string, ruri URI, from, to Addr, callID string, cseq int) *Message {
	m := &Message{Method: method, URI: ruri}
	adv, _, _ := p.address()
	via := Via{
		Transport: p.tp.Protocol(),
		Host:      p.localHost(adv),
		Port:      p.localPort(adv),
	}
	via.Params.Set("branch", newBranch())
	// rport asks the far end to report the port it saw, which is the other
	// half of learning our own address.
	via.Params.Set("rport", "")
	m.Header.Add("Via", via.String())
	m.Header.Add("Max-Forwards", "70")
	m.Header.Add("From", from.String())
	m.Header.Add("To", to.String())
	m.Header.Add("Call-ID", callID)
	m.Header.Add("CSeq", strconv.Itoa(cseq)+" "+method)
	m.Header.Add("User-Agent", userAgent)
	return m
}

// selfAddr is this phone's own address, as it appears in From.
func (p *Phone) selfAddr() Addr {
	return Addr{
		Display: p.acct.DisplayName,
		URI:     URI{Scheme: "sip", User: p.acct.User, Host: p.acct.domain()},
	}
}

// send writes a message and, on an unreliable transport, keeps a copy so it
// can be repeated until the far end answers.
func (p *Phone) send(m *Message, dst net.Addr, onFinal func(*Message), onFail func(error)) {
	if p.tp == nil {
		if onFail != nil {
			onFail(errors.New("sip: no transport"))
		}
		return
	}
	if err := p.tp.Send(m, dst); err != nil {
		p.log.Info("sip: send failed", "method", m.Method, "err", err)
		if onFail != nil {
			onFail(err)
		}
		return
	}
	p.log.Debug("sip: sent", "message", m.String())

	if m.Method == "ACK" || onFinal == nil {
		// ACK is never answered, so there is nothing to wait for.
		return
	}
	branch := m.Branch()
	tx := &clientTx{
		req:      m,
		dst:      dst,
		method:   m.Method,
		interval: timerT1,
		nextAt:   time.Now().Add(timerT1),
		endAt:    time.Now().Add(timerB),
		onFinal:  onFinal,
		onFail:   onFail,
	}
	if p.tp.Reliable() {
		// TCP repeats for us; all that is left is the deadline.
		tx.nextAt = time.Time{}
	}
	p.pending[branch] = tx
}

// respond builds a response to a request, copying across the headers that
// identify the transaction it belongs to.
func (p *Phone) respond(req *Message, code int, reason string) *Message {
	m := &Message{Status: code, Reason: reason}
	for _, f := range req.Header {
		switch canonical(f.Name) {
		case "Via", "From", "Call-ID", "CSeq", "Record-Route":
			m.Header.Add(f.Name, f.Value)
		}
	}
	m.Header.Set("To", req.Header.Get("To"))
	m.Header.Add("User-Agent", userAgent)
	return m
}

// reply sends a response and, for a 2xx to an INVITE, keeps repeating it until
// the ACK arrives. Every other response is sent once: if it is lost the far
// end repeats its request, and the stored copy answers that.
func (p *Phone) reply(req *Message, m *Message, dst net.Addr) {
	if p.tp == nil {
		return
	}
	if err := p.tp.Send(m, dst); err != nil {
		p.log.Info("sip: reply failed", "status", m.Status, "err", err)
	}
	p.log.Debug("sip: replied", "message", m.String())

	if m.Status < 200 {
		return // provisional responses are never repeated
	}
	key := req.Branch() + " " + req.Method
	seq, _ := req.CSeq()
	tx := &serverTx{
		response:  m,
		dst:       dst,
		callID:    req.CallID(),
		cseq:      seq,
		expiresAt: time.Now().Add(32 * time.Second),
	}
	if req.Method == "INVITE" && m.Status/100 == 2 && !p.tp.Reliable() {
		tx.retransmit = true
		tx.interval = timerT1
		tx.nextAt = time.Now().Add(timerT1)
		tx.endAt = time.Now().Add(timerB)
	}
	p.answered[key] = tx
}

// ------------------------------------------------------------- receiving ---

func (p *Phone) receive(m *Message, from net.Addr) {
	p.log.Debug("sip: received", "message", m.String())
	if p.trace != nil {
		p.trace(false, m)
	}
	if m.IsResponse() {
		p.response(m)
		return
	}
	p.incomingRequest(m, from)
}

func (p *Phone) response(m *Message) {
	p.learnFrom(m)
	branch := m.Branch()
	tx, ok := p.pending[branch]
	if !ok {
		return // a response to something we already finished with
	}
	if _, method := m.CSeq(); method != tx.method {
		// A CANCEL has the branch of the INVITE it cancels, and so has the
		// answer to it. Taken for the answer to the INVITE, that would be a call
		// that was picked up.
		return
	}
	if m.Status < 200 {
		// A provisional response stops the retransmission of an INVITE: the
		// far end has it, it is just taking its time.
		tx.nextAt = time.Time{}
		tx.endAt = time.Now().Add(3 * time.Minute)
		if tx.onFinal != nil {
			tx.onFinal(m)
		}
		return
	}
	delete(p.pending, branch)
	// A non-2xx final response to an INVITE has to be acknowledged inside the
	// transaction that provoked it, before anything else happens.
	if tx.method == "INVITE" && m.Status >= 300 {
		p.sendACK(tx.req, m, tx.dst)
	}
	if tx.onFinal != nil {
		tx.onFinal(m)
	}
}

// sendACK acknowledges a non-2xx response, reusing the INVITE's own branch
// because it is part of the same transaction.
func (p *Phone) sendACK(invite, resp *Message, dst net.Addr) {
	m := &Message{Method: "ACK", URI: invite.URI}
	m.Header.Add("Via", invite.Header.Get("Via"))
	m.Header.Add("Max-Forwards", "70")
	m.Header.Add("From", invite.Header.Get("From"))
	m.Header.Add("To", resp.Header.Get("To"))
	m.Header.Add("Call-ID", invite.CallID())
	seq, _ := invite.CSeq()
	m.Header.Add("CSeq", strconv.Itoa(seq)+" ACK")
	m.Header.Add("User-Agent", userAgent)
	if p.tp != nil {
		p.tp.Send(m, dst)
	}
}

func (p *Phone) incomingRequest(m *Message, from net.Addr) {
	// A request we have already answered is a retransmission. Answering it
	// again with the stored response is the whole of the server transaction
	// layer that a phone needs.
	key := m.Branch() + " " + m.Method
	if tx, ok := p.answered[key]; ok && m.Method != "ACK" {
		p.tp.Send(tx.response, tx.dst)
		return
	}

	switch m.Method {
	case "INVITE":
		p.onInvite(m, from)
	case "ACK":
		p.onACK(m)
	case "BYE":
		p.onBye(m, from)
	case "CANCEL":
		p.onCancel(m, from)
	case "OPTIONS":
		// The PBX pinging us to see whether we are alive.
		res := p.respond(m, 200, "")
		res.Header.Add("Allow", allowed)
		res.Header.Add("Contact", "<"+p.contactURI().String()+">")
		p.reply(m, res, from)
	case "INFO", "NOTIFY":
		p.reply(m, p.respond(m, 200, ""), from)
	default:
		res := p.respond(m, 405, "")
		res.Header.Add("Allow", allowed)
		p.reply(m, res, from)
	}
}

// ---------------------------------------------------------- registration ---

// register starts a fresh registration attempt. Everything that begins one
// goes through here, so the challenge count belongs to the attempt rather than
// to the lifetime of the phone.
func (p *Phone) register(expires int) {
	p.regAuthTries = 0
	p.sendRegister(expires)
}

func (p *Phone) sendRegister(expires int) {
	if p.regCall == "" {
		p.regCall = newCallID()
		p.regTag = newTag()
	}
	p.regSeq++

	self := p.selfAddr()
	to := Addr{URI: self.URI}
	from := self
	from.Params.Set("tag", p.regTag)

	// A REGISTER is addressed to the domain rather than to a user: it is the
	// one request whose subject is in the To header instead of the URI.
	ruri := URI{Scheme: "sip", Host: p.acct.domain()}
	m := p.request("REGISTER", ruri, from, to, p.regCall, p.regSeq)
	m.Header.Add("Contact", "<"+p.contactURI().String()+">;expires="+strconv.Itoa(expires))
	m.Header.Add("Expires", strconv.Itoa(expires))
	m.Header.Add("Allow", allowed)
	p.applyAuth(m, ruri.String())

	if expires > 0 {
		p.setReg(RegRegistering, "")
	}
	p.send(m, nil, func(res *Message) {
		p.onRegisterResponse(res, expires)
	}, func(err error) {
		p.setReg(RegFailed, err.Error())
	})
}

func (p *Phone) onRegisterResponse(res *Message, expires int) {
	if res.Status < 200 {
		return
	}
	switch {
	case res.Status == 401 || res.Status == 407:
		if !p.challenge(res, &p.regAuthTries) {
			p.setReg(RegFailed, "the server did not accept these credentials")
			p.log.Info("sip: the registrar kept asking for credentials, backing off",
				"tries", p.regAuthTries)
			// The same backoff a refusal gets. Without it a phone whose
			// password is wrong sits failed for ever and never notices the
			// password being put right.
			p.regTimer = time.Now().Add(registerRetry)
			return
		}
		p.sendRegister(expires)
		return
	case res.Status/100 == 2:
		if expires == 0 {
			p.setReg(RegOff, "unregistered")
			return
		}
		granted := p.grantedExpiry(res, expires)
		// Refresh well before the registration lapses, so a lost packet has
		// room for a retry before the phone falls off the PBX.
		p.regTimer = time.Now().Add(time.Duration(float64(granted)*0.9) * time.Second)
		p.setReg(RegRegistered, fmt.Sprintf("registered for %ds", granted))
		p.log.Info("sip: registered",
			"user", p.acct.User, "server", p.acct.serverAddr(), "expires", granted)
	default:
		detail := fmt.Sprintf("%d %s", res.Status, res.Reason)
		p.setReg(RegFailed, detail)
		p.log.Info("sip: registration refused", "status", res.Status, "reason", res.Reason)
		// Keep trying, but not in a tight loop: a wrong password should not
		// become a login attack on the provider.
		p.regTimer = time.Now().Add(registerRetry)
	}
}

// grantedExpiry reads the lifetime the registrar actually granted, which can be
// shorter than the one we asked for and is what the refresh must follow.
func (p *Phone) grantedExpiry(res *Message, asked int) int {
	if v := res.Header.Get("Expires"); v != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
			return n
		}
	}
	for _, v := range res.Header.Values("Contact") {
		for _, one := range splitCommas(v) {
			a, err := ParseAddr(one)
			if err != nil {
				continue
			}
			// Several contacts may be registered; only ours says anything
			// about when this phone has to come back.
			if a.URI.User != p.acct.User {
				continue
			}
			if n, err := strconv.Atoi(a.Params.Get("expires")); err == nil && n > 0 {
				return n
			}
		}
	}
	return asked
}

// challenge stores the credentials demanded by a 401 or 407. It reports false
// when the same nonce has already failed, which stops a wrong password from
// looping forever.
// maxAuthTries is how many challenges are answered before giving up on one
// request. The first 401 is how SIP always starts, and a second with stale=true
// is legitimate; a third is a server saying no in the only other way it has.
const maxAuthTries = 2

// challenge accepts an authentication challenge, at most maxAuthTries in a row.
//
// The count is the whole of it. A registrar that will not accept these
// credentials usually says so by challenging again rather than by refusing
// outright, and nearly all of them mint a fresh nonce every time, so "have I
// answered this nonce already" is no defence: every 401 looks new, and the
// phone answers each one as fast as the network can carry it. A mistyped
// password becomes a login attack on somebody else's registrar, at hundreds of
// REGISTERs a second, until the page is closed.
func (p *Phone) challenge(res *Message, tries *int) bool {
	c, ok := challengeIn(res)
	if !ok {
		return false
	}
	*tries++
	if *tries > maxAuthTries {
		return false
	}
	if p.auth != nil && p.auth.Nonce == c.Nonce && !c.Stale {
		return false // we already answered this one and it was not accepted
	}
	p.auth = &c
	return true
}

// applyAuth adds credentials to a request when we have a challenge to answer.
func (p *Phone) applyAuth(m *Message, uri string) {
	if p.auth == nil {
		return
	}
	nc := p.authNC.next(p.auth.Nonce)
	name, value := p.auth.Authorize(p.acct.authUser(), p.acct.Password, m.Method, uri, nc)
	m.Header.Set(name, value)
}

// ---------------------------------------------------------------- dialing --

// ErrBusy reports that the phone is already on a call.
var ErrBusy = errors.New("sip: the line is already in use")

// Dial places a call. The SDP is our offer; the answer arrives through the
// handler's Answered.
func (p *Phone) Dial(target string, offer []byte) (*Call, error) {
	type result struct {
		call *Call
		err  error
	}
	ch := make(chan result, 1)
	p.post(func() {
		c, err := p.dial(target, offer)
		ch <- result{c, err}
	})
	select {
	case r := <-ch:
		return r.call, r.err
	case <-p.quit:
		return nil, errors.New("sip: phone stopped")
	}
}

// dialURI turns whatever was typed into a URI. A bare number is dialled in the
// phone's own domain, which is what a desk phone does with an extension.
func (p *Phone) dialURI(target string) (URI, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return URI{}, errors.New("sip: nothing to dial")
	}
	if strings.Contains(target, "@") || strings.HasPrefix(target, "sip:") ||
		strings.HasPrefix(target, "sips:") {
		if !strings.Contains(target, ":") {
			target = "sip:" + target
		}
		return ParseURI(target)
	}
	// Strip the punctuation people write numbers with, but keep a leading +.
	var digits strings.Builder
	for i := 0; i < len(target); i++ {
		c := target[i]
		if c >= '0' && c <= '9' || c == '*' || c == '#' || (c == '+' && i == 0) {
			digits.WriteByte(c)
		}
	}
	if digits.Len() == 0 {
		return URI{}, fmt.Errorf("sip: %q is not a number or an address", target)
	}
	return URI{Scheme: "sip", User: digits.String(), Host: p.acct.domain()}, nil
}

func (p *Phone) dial(target string, offer []byte) (*Call, error) {
	if p.call != nil && p.call.state != callEnded {
		return nil, ErrBusy
	}
	ruri, err := p.dialURI(target)
	if err != nil {
		return nil, err
	}

	c := &Call{
		phone:    p,
		ID:       newCallID(),
		Inbound:  false,
		Remote:   Addr{URI: ruri},
		localTag: newTag(),
		localSeq: 1,
		target:   ruri,
		localSDP: offer,
		state:    callCalling,
	}
	p.call = c
	p.sendInvite(c, offer)
	p.log.Info("sip: calling", "target", ruri.String(), "call", c.ID)
	return c, nil
}

func (p *Phone) sendInvite(c *Call, offer []byte) {
	from := p.selfAddr()
	from.Params.Set("tag", c.localTag)
	to := Addr{URI: c.Remote.URI}
	if c.remoteTag != "" {
		to.Params.Set("tag", c.remoteTag)
	}

	m := p.request("INVITE", c.target, from, to, c.ID, c.localSeq)
	m.Header.Add("Contact", "<"+p.contactURI().String()+">")
	m.Header.Add("Allow", allowed)
	m.Header.Add("Supported", "replaces, timer")
	m.Header.Add("Content-Type", "application/sdp")
	m.Body = offer
	p.applyAuth(m, c.target.String())

	invite := m
	p.send(m, nil, func(res *Message) {
		p.onInviteResponse(c, invite, res)
	}, func(err error) {
		c.end("could not reach the server: " + err.Error())
	})
}

func (p *Phone) onInviteResponse(c *Call, invite, res *Message) {
	if c.state == callEnded && (!c.cancelled || res.Status >= 300) {
		return
	}
	// The far end's tag turns a request into a dialog, and everything after
	// this has to carry it.
	if tag := res.To().Tag(); tag != "" {
		c.remoteTag = tag
	}
	if contact, ok := res.Contact(); ok {
		c.target = contact.URI
	}
	c.readRoute(res)

	switch {
	case res.Status < 200:
		if c.cancelled {
			// We wanted out before the far end had even answered; now that it
			// has responded, the CANCEL will be understood.
			p.sendCancel(c, invite)
			return
		}
		if c.state == callCalling {
			c.state = callRinging
		}
		var early []byte
		if len(res.Body) > 0 && isSDP(res) {
			early = res.Body
		}
		code := res.Status
		p.emit(func() { p.h.Progress(c, code, early) })

	case res.Status/100 == 2:
		// A 2xx is acknowledged in a transaction of its own, addressed to the
		// contact the far end just gave us.
		p.sendDialogACK(c, invite)
		if c.cancelled {
			// It picked up as we were hanging up. Answer, then say goodbye,
			// which is the only sequence the far end can follow.
			c.state = callUp
			c.hangup()
			return
		}
		c.state = callUp
		c.readSessionTimer(res)
		body := res.Body
		p.emit(func() { p.h.Answered(c, body) })
		p.log.Info("sip: call answered", "call", c.ID)

	case res.Status == 401 || res.Status == 407:
		if !p.challenge(res, &c.authTries) {
			c.end("the server rejected our credentials")
			return
		}
		// A fresh transaction: new branch, next sequence number.
		c.localSeq++
		p.sendInvite(c, c.localSDP)

	case res.Status == 487:
		c.end("cancelled")

	default:
		c.end(fmt.Sprintf("%d %s", res.Status, res.Reason))
	}
}

// sendDialogACK acknowledges a 2xx. Unlike the ACK to a failure this is a new
// transaction, sent straight to the far end's contact.
func (p *Phone) sendDialogACK(c *Call, invite *Message) {
	from := p.selfAddr()
	from.Params.Set("tag", c.localTag)
	to := Addr{URI: c.Remote.URI}
	if c.remoteTag != "" {
		to.Params.Set("tag", c.remoteTag)
	}
	m := p.request("ACK", c.target, from, to, c.ID, c.localSeq)
	c.applyRoute(m)
	p.tp.Send(m, nil)
}

func (p *Phone) sendCancel(c *Call, invite *Message) {
	// A CANCEL belongs to the transaction it cancels, so it borrows the
	// INVITE's branch and sequence number and changes only the method.
	m := &Message{Method: "CANCEL", URI: invite.URI}
	m.Header.Add("Via", invite.Header.Get("Via"))
	m.Header.Add("Max-Forwards", "70")
	m.Header.Add("From", invite.Header.Get("From"))
	m.Header.Add("To", invite.Header.Get("To"))
	m.Header.Add("Call-ID", invite.CallID())
	seq, _ := invite.CSeq()
	m.Header.Add("CSeq", strconv.Itoa(seq)+" CANCEL")
	m.Header.Add("User-Agent", userAgent)
	p.applyAuth(m, invite.URI.String())
	p.tp.Send(m, nil)
	p.log.Info("sip: cancelled the call before it was answered", "call", c.ID)
}

func isSDP(m *Message) bool {
	return strings.Contains(strings.ToLower(m.Header.Get("Content-Type")), "application/sdp")
}

// ------------------------------------------------------- incoming a call ---

func (p *Phone) onInvite(m *Message, from net.Addr) {
	// A re-INVITE inside the call we are already on: the far end is changing
	// something, most often putting us on hold.
	if c := p.call; c != nil && c.state != callEnded && c.ID == m.CallID() {
		res := p.respond(m, 200, "")
		res.Header.Add("Contact", "<"+p.contactURI().String()+">")
		res.Header.Add("Content-Type", "application/sdp")
		res.Body = c.localSDP
		p.reply(m, res, from)
		c.readSessionTimer(m)
		return
	}

	if p.call != nil && p.call.state != callEnded {
		p.reply(m, p.respond(m, 486, ""), from) // busy here
		return
	}
	if !isSDP(m) && len(m.Body) > 0 {
		p.reply(m, p.respond(m, 415, ""), from)
		return
	}

	c := &Call{
		phone:     p,
		ID:        m.CallID(),
		Inbound:   true,
		Remote:    m.From(),
		localTag:  newTag(),
		remoteTag: m.From().Tag(),
		localSeq:  1,
		invite:    m,
		from:      from,
		state:     callRinging,
	}
	if contact, ok := m.Contact(); ok {
		c.target = contact.URI
	} else {
		c.target = m.From().URI
	}
	c.readRoute(m)
	c.readSessionTimer(m)
	p.call = c

	// 100 stops the far end retransmitting while a person decides.
	p.tp.Send(p.respond(m, 100, ""), from)
	p.log.Info("sip: incoming call",
		"from", c.Remote.URI.String(), "name", c.Remote.Display, "call", c.ID)

	offer := m.Body
	p.emit(func() { p.h.Incoming(c, offer) })
}

func (p *Phone) onACK(m *Message) {
	// The ACK completes the answer and stops us repeating the 200. It cannot
	// be matched by branch: RFC 3261 makes the ACK to a 2xx a new transaction
	// with a new branch, so the only thing tying it to the answer it
	// acknowledges is the dialog and the sequence number they share. Matching
	// on the branch instead looks right and quietly leaves the 200 being
	// retransmitted for the next half minute.
	seq, _ := m.CSeq()
	callID := m.CallID()
	for key, tx := range p.answered {
		if tx.callID == callID && tx.cseq == seq && strings.HasSuffix(key, " INVITE") {
			delete(p.answered, key)
		}
	}
	if c := p.call; c != nil && c.ID == callID && c.state == callAnswering {
		c.state = callUp
	}
}

func (p *Phone) onBye(m *Message, from net.Addr) {
	c := p.call
	if c == nil || c.ID != m.CallID() {
		p.reply(m, p.respond(m, 481, ""), from)
		return
	}
	p.reply(m, p.respond(m, 200, ""), from)
	c.end("the other party hung up")
}

func (p *Phone) onCancel(m *Message, from net.Addr) {
	c := p.call
	p.reply(m, p.respond(m, 200, ""), from)
	if c == nil || c.ID != m.CallID() || c.state == callEnded {
		return
	}
	if c.invite != nil {
		// The INVITE itself has to be failed, or the far end waits for it.
		p.reply(c.invite, p.respond(c.invite, 487, ""), c.from)
	}
	c.end("the caller gave up")
}

// -------------------------------------------------------- call behaviour ---

func (c *Call) ring() {
	p := c.phone
	if c.state != callRinging || c.invite == nil {
		return
	}
	res := p.respond(c.invite, 180, "")
	res.Header.Add("Contact", "<"+p.contactURI().String()+">")
	// A tag of our own is what turns the INVITE into a dialog.
	c.tagResponse(res)
	p.tp.Send(res, c.from)
}

func (c *Call) answer(sdp []byte) {
	p := c.phone
	if c.invite == nil || (c.state != callRinging && c.state != callInit) {
		return
	}
	c.localSDP = sdp
	c.state = callAnswering

	res := p.respond(c.invite, 200, "")
	c.tagResponse(res)
	res.Header.Add("Contact", "<"+p.contactURI().String()+">")
	res.Header.Add("Allow", allowed)
	res.Header.Add("Content-Type", "application/sdp")
	if c.sessionExpires > 0 {
		res.Header.Add("Session-Expires",
			strconv.Itoa(int(c.sessionExpires/time.Second))+";refresher=uac")
		res.Header.Add("Require", "timer")
	}
	res.Body = sdp
	p.reply(c.invite, res, c.from)
	p.log.Info("sip: answered", "call", c.ID)
}

func (c *Call) reject(code int, reason string) {
	p := c.phone
	if c.invite == nil || c.state == callEnded {
		return
	}
	res := p.respond(c.invite, code, reason)
	c.tagResponse(res)
	p.reply(c.invite, res, c.from)
	c.end("declined")
}

// tagResponse puts our dialog tag in the To header of a response, which is
// what the far end uses to address everything that follows.
func (c *Call) tagResponse(res *Message) {
	to, err := ParseAddr(res.Header.Get("To"))
	if err != nil {
		return
	}
	to.Params.Set("tag", c.localTag)
	res.Header.Set("To", to.String())
}

func (c *Call) hangup() {
	p := c.phone
	switch c.state {
	case callEnded:
		return
	case callCalling, callRinging:
		if c.Inbound {
			c.reject(486, "")
			return
		}
		// An INVITE cannot be cancelled before the far end has acknowledged
		// it, so mark the intent and let the first response carry it out.
		c.cancelled = true
		for _, tx := range p.pending {
			if tx.method == "INVITE" {
				p.sendCancel(c, tx.req)
			}
		}
		c.end("cancelled")
		return
	}

	from := p.selfAddr()
	from.Params.Set("tag", c.localTag)
	to := Addr{URI: c.Remote.URI}
	if c.remoteTag != "" {
		to.Params.Set("tag", c.remoteTag)
	}
	c.localSeq++
	m := p.request("BYE", c.target, from, to, c.ID, c.localSeq)
	c.applyRoute(m)
	p.applyAuth(m, c.target.String())
	p.send(m, nil, func(res *Message) {
		if res.Status == 401 || res.Status == 407 {
			tries := 0
			if p.challenge(res, &tries) {
				c.localSeq++
				retry := p.request("BYE", c.target, from, to, c.ID, c.localSeq)
				c.applyRoute(retry)
				p.applyAuth(retry, c.target.String())
				p.tp.Send(retry, nil)
			}
		}
	}, nil)
	p.log.Info("sip: hung up", "call", c.ID)
	c.end("hung up")
}

// end tears the call down once, whichever side ended it.
func (c *Call) end(reason string) {
	if c.state == callEnded {
		return
	}
	c.state = callEnded
	p := c.phone
	if p.call == c {
		p.call = nil
	}
	p.emit(func() { p.h.Ended(c, reason) })
}

// readRoute records the path a request must take back through whatever
// proxies inserted themselves into the dialog.
func (c *Call) readRoute(m *Message) {
	var routes []string
	for _, v := range m.Header.Values("Record-Route") {
		routes = append(routes, splitCommas(v)...)
	}
	if len(routes) == 0 {
		return
	}
	if !c.Inbound {
		// A caller walks the recorded route backwards.
		for i, j := 0, len(routes)-1; i < j; i, j = i+1, j-1 {
			routes[i], routes[j] = routes[j], routes[i]
		}
	}
	c.route = routes
}

func (c *Call) applyRoute(m *Message) {
	for _, r := range c.route {
		m.Header.Add("Route", r)
	}
}

// readSessionTimer notes a session timer the far end asked for. A call with
// one that nobody refreshes is torn down at the interval, which looks exactly
// like a network fault and is not one.
func (c *Call) readSessionTimer(m *Message) {
	v := m.Header.Get("Session-Expires")
	if v == "" {
		return
	}
	head, _, _ := strings.Cut(v, ";")
	secs, err := strconv.Atoi(strings.TrimSpace(head))
	if err != nil || secs < 30 {
		return
	}
	c.sessionExpires = time.Duration(secs) * time.Second
	c.refreshAt = time.Now().Add(c.sessionExpires / 2)
}

// refresh keeps a timed session alive with a re-INVITE carrying the same
// description, which is the smallest thing that resets the timer.
func (c *Call) refresh() {
	p := c.phone
	from := p.selfAddr()
	from.Params.Set("tag", c.localTag)
	to := Addr{URI: c.Remote.URI}
	if c.remoteTag != "" {
		to.Params.Set("tag", c.remoteTag)
	}
	c.localSeq++
	m := p.request("INVITE", c.target, from, to, c.ID, c.localSeq)
	c.applyRoute(m)
	m.Header.Add("Contact", "<"+p.contactURI().String()+">")
	m.Header.Add("Content-Type", "application/sdp")
	m.Header.Add("Session-Expires",
		strconv.Itoa(int(c.sessionExpires/time.Second))+";refresher=uac")
	m.Body = c.localSDP
	p.applyAuth(m, c.target.String())
	p.send(m, nil, func(res *Message) {
		if res.Status/100 == 2 {
			p.sendDialogACK(c, m)
		}
	}, nil)
	c.refreshAt = time.Now().Add(c.sessionExpires / 2)
}

// DTMFInfo sends keypad digits the way some gateways prefer, as a SIP INFO
// message. The RTP path is the usual one; this exists for the far ends that
// negotiated no telephone-event payload.
func (p *Phone) DTMFInfo(digits string) {
	p.post(func() {
		c := p.call
		if c == nil || c.state != callUp {
			return
		}
		for i := 0; i < len(digits); i++ {
			from := p.selfAddr()
			from.Params.Set("tag", c.localTag)
			to := Addr{URI: c.Remote.URI}
			if c.remoteTag != "" {
				to.Params.Set("tag", c.remoteTag)
			}
			c.localSeq++
			m := p.request("INFO", c.target, from, to, c.ID, c.localSeq)
			c.applyRoute(m)
			m.Header.Add("Content-Type", "application/dtmf-relay")
			m.Body = []byte(fmt.Sprintf("Signal=%c\r\nDuration=160\r\n", digits[i]))
			p.applyAuth(m, c.target.String())
			p.tp.Send(m, nil)
		}
	})
}

// ------------------------------------------------------------------ timers --

func (p *Phone) timers(now time.Time) {
	// Registration refresh.
	if p.acct.Register && !p.regTimer.IsZero() && now.After(p.regTimer) {
		p.regTimer = time.Time{}
		p.register(p.acct.Expires)
	}

	// Requests we are still waiting on.
	for branch, tx := range p.pending {
		if now.After(tx.endAt) {
			delete(p.pending, branch)
			if tx.onFail != nil {
				tx.onFail(fmt.Errorf("sip: no answer to %s", tx.method))
			}
			continue
		}
		if tx.nextAt.IsZero() || now.Before(tx.nextAt) {
			continue
		}
		p.tp.Send(tx.req, tx.dst)
		tx.interval = min(tx.interval*2, timerT2)
		tx.nextAt = now.Add(tx.interval)
	}

	// Answers we may still have to repeat, and the record of the rest.
	for key, tx := range p.answered {
		if tx.retransmit && now.After(tx.nextAt) {
			if now.After(tx.endAt) {
				// Nobody ever acknowledged our answer, so there is no call.
				tx.retransmit = false
				if c := p.call; c != nil && c.state == callAnswering {
					c.end("the far end never acknowledged the answer")
				}
				continue
			}
			p.tp.Send(tx.response, tx.dst)
			tx.interval = min(tx.interval*2, timerT2)
			tx.nextAt = now.Add(tx.interval)
		}
		if now.After(tx.expiresAt) && !tx.retransmit {
			delete(p.answered, key)
		}
	}

	// Session timers.
	if c := p.call; c != nil && c.state == callUp && !c.refreshAt.IsZero() && now.After(c.refreshAt) {
		c.refresh()
	}
}

// Package switchboard is the telephone system: a registrar that answers
// REGISTER, and a proxy that puts one extension through to another.
//
// It stays in the signalling and out of the audio. Every request between the
// two telephones passes through here, because that is the only way to know
// that somebody is on a call and to refuse the second one; the RTP goes
// straight from one to the other, because both of them are on this machine and
// a relay in the middle would be a hop, a pair of goroutines and a thing to go
// wrong, in exchange for nothing.
//
// What it will not do is let a call be anything but Opus. The offer is cut
// down to Opus before the callee ever sees it, and the answer on the way back
// is cut down again, so there is no arrangement the two ends can come to
// between themselves that this server did not allow.
package switchboard

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mevdschee/websip-server/internal/switchboard/sdp"
	"github.com/mevdschee/websip-server/internal/switchboard/sip"
	"github.com/mevdschee/websip-server/internal/users"
)

// allowed is what this server does, for an Allow header and for refusing the
// rest with 405 rather than silence.
const allowed = "INVITE, ACK, BYE, CANCEL, OPTIONS, INFO, UPDATE, PRACK, REFER, NOTIFY, MESSAGE, REGISTER"

// Config is how a switchboard is set up.
type Config struct {
	// Domain is the SIP domain every account belongs to: the host in the URI,
	// and the digest realm. Changing it invalidates every password.
	Domain string

	Users *users.Store
	Opus  sdp.Options

	// MinExpiry, MaxExpiry and Expiry bound how long a registration lasts.
	MinExpiry time.Duration
	MaxExpiry time.Duration
	Expiry    time.Duration

	// RingTimeout is how long a telephone may ring before the call is given up
	// on and the callee is sent a CANCEL; IdleTimeout is how long a
	// conversation nothing has been heard about is believed.
	RingTimeout time.Duration
	IdleTimeout time.Duration

	// SessionExpires is the session interval this server asks a call to keep
	// to, and MinSE the shortest it will agree to. RFC 4028: the two
	// telephones refresh inside the interval, and that refresh is the only
	// thing that tells this server a call is still happening, because the
	// audio never comes through here.
	SessionExpires time.Duration
	MinSE          time.Duration

	// NonceLife is how long a digest nonce stays good.
	NonceLife time.Duration

	Log *slog.Logger
}

func (c *Config) defaults() {
	if c.Log == nil {
		c.Log = slog.Default()
	}
	if c.MinExpiry <= 0 {
		c.MinExpiry = 60 * time.Second
	}
	if c.MaxExpiry <= 0 {
		c.MaxExpiry = time.Hour
	}
	if c.Expiry <= 0 {
		c.Expiry = 300 * time.Second
	}
	if c.RingTimeout <= 0 {
		c.RingTimeout = 3 * time.Minute
	}
	if c.IdleTimeout <= 0 {
		c.IdleTimeout = 12 * time.Hour
	}
	if c.SessionExpires <= 0 {
		c.SessionExpires = 30 * time.Minute
	}
	if c.MinSE < MinSEFloor {
		c.MinSE = MinSEFloor
	}
	if c.SessionExpires < c.MinSE {
		c.SessionExpires = c.MinSE
	}
	if c.Opus.PlaybackRate == 0 {
		c.Opus.PlaybackRate = 8000
	}
}

// Switchboard is the whole telephone system.
type Switchboard struct {
	cfg   Config
	log   *slog.Logger
	auth  *sip.Authenticator
	users *users.Store
	reg   *Registrar
	calls *Calls
	// refusals is the INVITEs answered here, which the ACK handling needs and
	// nothing else does.
	refusals *refusals
	salt     string

	mu sync.RWMutex
	tp *sip.Transport
	me map[string]bool
}

// New makes one. It does not listen; Attach hands it the transport, so that
// the transport can be built with this as its handler.
func New(cfg Config) *Switchboard {
	cfg.defaults()
	return &Switchboard{
		cfg:      cfg,
		log:      cfg.Log,
		auth:     sip.NewAuthenticator(cfg.Domain, cfg.NonceLife),
		users:    cfg.Users,
		reg:      NewRegistrar(cfg.Log),
		calls:    NewCalls(),
		refusals: newRefusals(),
		salt:     sip.Token(16),
		me:       map[string]bool{},
	}
}

// Attach gives the switchboard the transport it answers on, and works out
// every spelling of its own address, which is how it recognises its own Via on
// a response coming back and its own Route on a request within a call.
func (s *Switchboard) Attach(tp *sip.Transport) {
	advert := tp.Advertise()
	me := map[string]bool{}
	add := func(host string, port int) {
		if host == "" {
			return
		}
		if port == 0 {
			port = 5060
		}
		me[strings.ToLower(host)+":"+strconv.Itoa(port)] = true
	}
	add(advert.Host, advert.Port)
	add("127.0.0.1", advert.Port)
	add("::1", advert.Port)
	add("localhost", advert.Port)
	add(s.cfg.Domain, advert.Port)
	// The domain on the default port as well: a telephone that was handed a
	// Record-Route without one puts it back that way.
	add(s.cfg.Domain, 5060)

	s.mu.Lock()
	s.tp, s.me = tp, me
	s.mu.Unlock()
}

// Registrar is who is reachable, for the stats.
func (s *Switchboard) Registrar() *Registrar { return s.reg }

// Calls is what is going on, for the stats.
func (s *Switchboard) Calls() *Calls { return s.calls }

func (s *Switchboard) transport() *sip.Transport {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.tp
}

func (s *Switchboard) isMe(host string, port int) bool {
	if port == 0 {
		port = 5060
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.me[strings.ToLower(host)+":"+strconv.Itoa(port)]
}

// ------------------------------------------------------------------ entry ---

// Handle takes one message off the wire. It runs on the transport's reading
// goroutine, so everything in here has to finish without waiting for another
// message to arrive.
func (s *Switchboard) Handle(m *sip.Message, from sip.Addr) {
	// Every message, under -v. A telephone that will not do something is
	// nearly always a question about what actually arrived, and the answer is
	// worth having without a packet capture.
	s.log.Debug("took a message", "message", m.String(), "from", from,
		"call", m.CallID(), "cseq", m.Header.Get("CSeq"))
	if m.IsResponse() {
		s.response(m, from)
		return
	}
	s.request(m, from)
}

func (s *Switchboard) request(m *sip.Message, from sip.Addr) {
	if m.Header.Get("Call-ID") == "" || m.Header.Get("From") == "" || m.Header.Get("To") == "" {
		s.log.Debug("a request with no identity", "method", m.Method, "from", from)
		return
	}
	if _, ok := m.TopVia(); !ok {
		s.log.Debug("a request with no via", "method", m.Method, "from", from)
		return
	}
	if hops, ok := maxForwards(m); ok && hops <= 0 {
		s.reply(m, from, 483, "")
		return
	}
	if s.looped(m) {
		s.reply(m, from, 482, "Loop Detected")
		return
	}
	// Write down where this actually came from before anything is forwarded.
	// Every response walks back down the Via stack, and the sender's own idea
	// of its address is the one thing it cannot check.
	s.received(m, from)

	switch m.Method {
	case "REGISTER":
		s.register(m, from)
	case "OPTIONS":
		if s.forUs(m) {
			s.reply(m, from, 200, "", sip.Field{Name: "Allow", Value: allowed})
			return
		}
		s.inDialog(m, from)
	case "INVITE":
		// A tag on the To is not enough to say this belongs to a call that is
		// already up. A telephone answering a challenge records the tag off
		// the refusal and puts it on its retry, so the second INVITE of every
		// authenticated call carries one while no dialog exists yet. Reading
		// that as a re-INVITE would forward it without ever checking the
		// password, whether the callee was busy, or whether the number on it
		// is the caller's own.
		//
		// What settles it is whether this server has a conversation under
		// that Call-ID, which is the thing it actually knows.
		if call, known := s.calls.Get(m.CallID()); known && call.State == Up {
			s.inDialog(m, from) // hold, resume, or a session refresh
			return
		}
		s.invite(m, from)
	case "CANCEL":
		s.cancel(m, from)
	case "ACK":
		s.ack(m, from)
	case "BYE", "INFO", "UPDATE", "PRACK", "REFER", "NOTIFY", "MESSAGE", "SUBSCRIBE", "PUBLISH":
		s.inDialog(m, from)
	default:
		s.reply(m, from, 405, "", sip.Field{Name: "Allow", Value: allowed})
	}
}

// forUs reports a request addressed to this server rather than through it,
// which an OPTIONS keepalive is.
func (s *Switchboard) forUs(m *sip.Message) bool {
	return m.URI.User == "" && s.isMe(m.URI.Host, m.URI.Port)
}

// looped reports this server's own address appearing in the Via stack below
// the top, which means the request has been here before.
func (s *Switchboard) looped(m *sip.Message) bool {
	vias := m.Header.Values("Via")
	for _, v := range vias {
		via, err := sip.ParseVia(v)
		if err != nil {
			continue
		}
		if s.isMe(via.Host, via.Port) {
			return true
		}
	}
	return false
}

func maxForwards(m *sip.Message) (int, bool) {
	v := m.Header.Get("Max-Forwards")
	if v == "" {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	return n, err == nil
}

// received stamps the top Via with where the request actually came from.
func (s *Switchboard) received(m *sip.Message, from sip.Addr) {
	v, ok := m.TopVia()
	if !ok {
		return
	}
	changed := false
	if !strings.EqualFold(v.Host, from.Host) {
		v.SetParam("received", from.Host)
		changed = true
	}
	// An rport that arrived with no value is a request to fill one in, which
	// is the whole of RFC 3581.
	if v.HasParam("rport") && v.Param("rport") == "" {
		v.SetParam("rport", strconv.Itoa(from.Port))
		v.SetParam("received", from.Host)
		changed = true
	}
	if changed {
		m.Header.SetFirst("Via", v.String())
	}
}

// -------------------------------------------------------------- responding ---

// reply answers a request from this server itself.
func (s *Switchboard) reply(m *sip.Message, to sip.Addr, status int, reason string, extra ...sip.Field) {
	res := m.Response(status, reason)
	for _, f := range extra {
		res.Header.Add(f.Name, f.Value)
	}
	res.Header.Add("Server", "websip-accounts")
	res.SetBody("", nil)
	if m.Method == "INVITE" && status >= 300 {
		// The caller will acknowledge this, and that ACK stops here. Writing
		// the transaction down is what lets it be told from the ACK that
		// confirms a call, which has to be passed on.
		s.refusals.record(s.branch(m))
	}
	tp := s.transport()
	if tp == nil {
		return
	}
	if err := tp.Send(res, to); err != nil {
		s.log.Debug("could not answer", "status", status, "to", to, "err", err)
	}
}

// challenge asks for a password: 401 from the registrar, which speaks for the
// domain, and 407 from the proxy, which merely stands in the way.
func (s *Switchboard) challenge(m *sip.Message, from sip.Addr, status int, stale bool) {
	name := "WWW-Authenticate"
	if status == 407 {
		name = "Proxy-Authenticate"
	}
	s.reply(m, from, status, "", sip.Field{Name: name, Value: s.auth.Challenge(stale)})
}

// warn is the header that says why a call was refused, in words. A 488 with
// nothing on it is indistinguishable from a bug at the other end.
func warn(text string) sip.Field {
	return sip.Field{Name: "Warning", Value: `399 websip-accounts "` + text + `"`}
}

// ------------------------------------------------------------- registering ---

func (s *Switchboard) register(m *sip.Message, from sip.Addr) {
	ext := normalizeExtension(m.To().URI.User)
	if ext == "" {
		s.reply(m, from, 404, "No Such Extension")
		return
	}
	creds, present := sip.ParseCredentials(m.Header.Get("Authorization"))
	verdict := sip.Rejected
	if present {
		verdict = s.auth.Check(creds, "REGISTER", s.users.Password)
	}
	switch verdict {
	case sip.Accepted:
	case sip.Stale:
		s.challenge(m, from, 401, true)
		return
	default:
		// An unknown extension and a wrong password get the same answer, so
		// that a challenge cannot be used to find out which numbers exist.
		s.challenge(m, from, 401, false)
		return
	}
	if creds.Username != ext {
		s.log.Warn("a registration for somebody else's extension",
			"authenticated", creds.Username, "extension", ext, "from", from)
		s.reply(m, from, 403, "Not Your Extension")
		return
	}

	contacts := m.Header.Values("Contact")
	if len(contacts) == 0 {
		// A REGISTER with no Contact is asking what is on file.
		s.registered(m, from, ext)
		return
	}
	contact, err := sip.ParseNameAddr(contacts[0])
	if err != nil {
		s.reply(m, from, 400, "Unreadable Contact")
		return
	}
	if contact.URI.Host == "*" {
		s.reg.Remove(ext)
		s.log.Info("registration cleared", "extension", ext, "from", from)
		s.reply(m, from, 200, "", sip.Field{Name: "Expires", Value: "0"})
		return
	}

	expiry := s.requestedExpiry(m, contact)
	if expiry == 0 {
		if s.reg.Remove(ext) {
			s.log.Info("registration given up", "extension", ext, "from", from)
		}
		s.reply(m, from, 200, "",
			sip.Field{Name: "Contact", Value: contact.String() + ";expires=0"},
			sip.Field{Name: "Expires", Value: "0"})
		return
	}
	if expiry < s.cfg.MinExpiry {
		s.reply(m, from, 423, "", sip.Field{
			Name:  "Min-Expires",
			Value: strconv.Itoa(int(s.cfg.MinExpiry.Seconds())),
		})
		return
	}
	if expiry > s.cfg.MaxExpiry {
		expiry = s.cfg.MaxExpiry
	}

	cseq, _ := m.CSeq()
	b := &Binding{
		Extension:  ext,
		Contact:    contact.URI,
		Source:     from,
		CallID:     m.CallID(),
		CSeq:       cseq,
		Registered: time.Now(),
		Expires:    time.Now().Add(expiry),
		UserAgent:  m.Header.Get("User-Agent"),
	}
	moved := s.reg.Set(b)
	s.users.Seen(ext)
	if moved {
		s.log.Warn("an extension registered from somewhere new; the older telephone will stop taking calls",
			"extension", ext, "from", from)
	}
	s.log.Info("registered", "extension", ext, "contact", contact.URI.String(),
		"from", from, "for", expiry.Round(time.Second), "agent", b.UserAgent)

	seconds := strconv.Itoa(int(expiry.Seconds()))
	s.reply(m, from, 200, "",
		sip.Field{Name: "Contact", Value: contact.String() + ";expires=" + seconds},
		sip.Field{Name: "Expires", Value: seconds})
}

// registered answers a REGISTER that asked rather than told.
func (s *Switchboard) registered(m *sip.Message, from sip.Addr, ext string) {
	b, ok := s.reg.Lookup(ext)
	if !ok {
		s.reply(m, from, 200, "")
		return
	}
	left := int(time.Until(b.Expires).Seconds())
	if left < 0 {
		left = 0
	}
	s.reply(m, from, 200, "", sip.Field{
		Name:  "Contact",
		Value: "<" + b.Contact.String() + ">;expires=" + strconv.Itoa(left),
	})
}

// requestedExpiry reads how long the telephone asked to be registered for: the
// contact's own parameter first, then the header, then whatever this server
// would have chosen.
func (s *Switchboard) requestedExpiry(m *sip.Message, contact sip.NameAddr) time.Duration {
	if v := contact.Param("expires"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return time.Duration(n) * time.Second
		}
	}
	if v := m.Header.Get("Expires"); v != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= 0 {
			return time.Duration(n) * time.Second
		}
	}
	return s.cfg.Expiry
}

// ----------------------------------------------------------------- calling ---

func (s *Switchboard) invite(m *sip.Message, from sip.Addr) {
	creds, present := sip.ParseCredentials(m.Header.Get("Proxy-Authorization"))
	verdict := sip.Rejected
	if present {
		verdict = s.auth.Check(creds, "INVITE", s.users.Password)
	}
	switch verdict {
	case sip.Accepted:
	case sip.Stale:
		s.challenge(m, from, 407, true)
		return
	default:
		s.challenge(m, from, 407, false)
		return
	}
	caller := creds.Username
	if got := normalizeExtension(m.From().URI.User); got != caller {
		// Somebody put another extension's number in the From. The password
		// they proved is theirs, so this is a call placed under a name that is
		// not, and the caller id is the whole point of a caller id.
		s.log.Warn("a call placed under somebody else's number",
			"authenticated", caller, "claimed", got, "from", from)
		s.reply(m, from, 403, "Not Your Number")
		return
	}

	callee := normalizeExtension(m.URI.User)
	if callee == "" {
		callee = normalizeExtension(m.To().URI.User)
	}
	if callee == "" {
		s.reply(m, from, 404, "No Such Extension")
		return
	}
	if callee == caller {
		s.reply(m, from, 403, "That Is Your Own Number")
		return
	}
	if _, known := s.users.Lookup(callee); !known {
		s.log.Info("a call to nobody", "caller", caller, "callee", callee)
		s.reply(m, from, 404, "No Such Extension")
		return
	}
	binding, reachable := s.reg.Lookup(callee)
	if !reachable {
		s.log.Info("a call to somebody not registered", "caller", caller, "callee", callee)
		s.reply(m, from, 480, "Not Registered")
		return
	}

	if !strings.Contains(strings.ToLower(m.Header.Get("Content-Type")), "sdp") || len(m.Body) == 0 {
		// An INVITE with no offer puts the choice of codec in the ACK, where
		// this server has already committed to routing the call. It cannot
		// police what it has not been shown, so it does not accept the call.
		s.reply(m, from, 488, "", warn("this server needs the offer in the INVITE"))
		return
	}
	body, media, err := sdp.Restrict(m.Body, s.cfg.Opus)
	if err != nil {
		s.log.Info("a call that could not be Opus", "caller", caller, "callee", callee, "err", err)
		s.reply(m, from, 488, "", warn(err.Error()))
		return
	}

	interval, ok := s.sessionInterval(m)
	if !ok {
		// Asked to let a call go longer between refreshes than this server
		// will believe in. The minimum goes back with the refusal, which is
		// what the caller asks again with.
		s.log.Info("a call that wanted too long a session", "caller", caller, "callee", callee,
			"asked", m.Header.Get("Session-Expires"), "minimum", s.cfg.MinSE)
		s.reply(m, from, 422, "", sip.Field{
			Name: "Min-SE", Value: strconv.Itoa(int(s.cfg.MinSE.Seconds())),
		})
		return
	}

	// The forwarded INVITE is built before the call is booked, because the
	// call keeps it: the CANCEL that gives up on an unanswered one has to be a
	// copy of this, and this is the only place it exists.
	out := m.Clone()
	out.URI = binding.Contact
	out.Header.Del("Proxy-Authorization")
	out.SetBody("application/sdp", body)
	offerSession(out, interval, s.cfg.MinSE)
	s.hop(out, binding.Source, true, from.Proto)

	cseq, _ := m.CSeq()
	call := &Call{
		ID: m.CallID(), FromTag: m.From().Tag(),
		Caller: caller, Callee: callee,
		CallerAt: from, CalleeAt: binding.Source, Target: binding.Contact,
		Invite: out, CSeq: cseq,
		CallerMedia: mediaAt(media),
	}
	if busy, err := s.calls.Begin(call); err != nil {
		s.log.Info("a call to somebody already talking",
			"caller", caller, "callee", callee, "busy", busy)
		s.reply(m, from, 486, "")
		return
	}

	// Stop the caller retransmitting while the other telephone is woken up.
	s.reply(m, from, 100, "")

	s.log.Info("calling", "caller", caller, "callee", callee, "call", call.ID,
		"opus", media.OpusPT, "dtmf", media.DTMFPT, "caller-audio", call.CallerMedia)

	if err := s.transport().Send(out, binding.Source); err != nil {
		s.log.Error("could not reach the telephone", "callee", callee, "at", binding.Source, "err", err)
		s.calls.Finish(call.ID)
		s.reply(m, from, 480, "Unreachable")
	}
}

func (s *Switchboard) cancel(m *sip.Message, from sip.Addr) {
	call, ok := s.calls.Get(m.CallID())
	if !ok {
		s.reply(m, from, 481, "")
		return
	}
	// The CANCEL is forwarded rather than answered here, so that the telephone
	// being cancelled is the one that says the call is over: it answers the
	// CANCEL and then finishes the INVITE with 487, and both of those find
	// their own way back. The branch works out the same as the INVITE's,
	// because it is computed from the caller's, which the RFC makes identical
	// for the two.
	out := m.Clone()
	out.URI = call.Target
	s.hop(out, call.CalleeAt, false, from.Proto)
	if err := s.transport().Send(out, call.CalleeAt); err != nil {
		s.log.Debug("could not pass on a cancel", "call", call.ID, "err", err)
		s.reply(m, from, 200, "")
	}
	s.log.Info("call given up before it was answered",
		"caller", call.Caller, "callee", call.Callee, "call", call.ID,
		"after", time.Since(call.Started).Round(time.Millisecond))
}

func (s *Switchboard) ack(m *sip.Message, from sip.Addr) {
	s.stripOurRoutes(m)
	if s.refusals.swallows(s.branch(m)) {
		// An ACK for a refusal this server made up itself. There is nobody
		// downstream who has ever heard of this call, and passing it on would
		// send it to a telephone that was never rung.
		return
	}
	// Anything else confirms an answer, and it is routed on what it carries
	// rather than on what this server remembers. A call it has no record of is
	// still a call: the telephone was picked up after the ring timeout gave up
	// on it, or this process was restarted while the two of them were talking.
	// Dropping the ACK there leaves the callee repeating its 200 for half a
	// minute and then hanging up on a caller who can hear it.
	call, _ := s.calls.Get(m.CallID())
	dest, target, ok := s.destination(m, call)
	if !ok {
		s.log.Debug("an ack with nowhere to go", "call", m.CallID(), "uri", m.URI.String())
		return
	}
	out := m.Clone()
	out.URI = target
	if len(m.Body) > 0 && strings.Contains(strings.ToLower(m.Header.Get("Content-Type")), "sdp") {
		if body, _, err := sdp.Restrict(m.Body, s.cfg.Opus); err == nil {
			out.SetBody("application/sdp", body)
		}
	}
	s.hop(out, dest, false, from.Proto)
	if err := s.transport().Send(out, dest); err != nil {
		s.log.Debug("could not pass on an ack", "call", m.CallID(), "err", err)
	}
	cseq, _ := m.CSeq()
	s.calls.Touch(m.CallID(), cseq)
}

// inDialog forwards everything that belongs to a call already set up: BYE,
// a re-INVITE that holds or resumes it, a session refresh, keypad tones.
func (s *Switchboard) inDialog(m *sip.Message, from sip.Addr) {
	s.stripOurRoutes(m)
	call, known := s.calls.Get(m.CallID())
	dest, target, ok := s.destination(m, call)
	if !ok {
		s.reply(m, from, 481, "")
		return
	}
	out := m.Clone()
	out.URI = target
	if len(m.Body) > 0 && strings.Contains(strings.ToLower(m.Header.Get("Content-Type")), "sdp") {
		body, _, err := sdp.Restrict(m.Body, s.cfg.Opus)
		if err != nil {
			s.reply(m, from, 488, "", warn(err.Error()))
			return
		}
		out.SetBody("application/sdp", body)
	}
	s.hop(out, dest, false, from.Proto)
	if err := s.transport().Send(out, dest); err != nil {
		s.log.Debug("could not pass on a request", "method", m.Method, "call", m.CallID(), "err", err)
		s.reply(m, from, 502, "")
		return
	}
	if m.Method == "BYE" && known {
		if ended, ok := s.calls.Finish(call.ID); ok {
			s.log.Info("call ended", "caller", ended.Caller, "callee", ended.Callee,
				"call", ended.ID, "lasted", lasted(ended))
		}
		return
	}
	cseq, _ := m.CSeq()
	s.calls.Touch(m.CallID(), cseq)
}

// destination works out where a request within a call has to go.
//
// The registrar is asked first and the Request-URI second. They agree in the
// ordinary case, and where they do not it is because a telephone wrote a
// contact it cannot actually be reached on, which is exactly the case the
// registrar's record of where the packets came from is kept for.
func (s *Switchboard) destination(m *sip.Message, call Call) (sip.Addr, sip.URI, bool) {
	if ext := normalizeExtension(m.URI.User); ext != "" {
		if b, ok := s.reg.Lookup(ext); ok {
			return b.Source, b.Contact, true
		}
	}
	if call.ID != "" && !call.Target.Zero() {
		// The call is known even though the callee's registration has gone,
		// which is a telephone that dropped off mid-conversation. The BYE
		// still has somewhere to go, and it is worth trying.
		if from := normalizeExtension(m.From().URI.User); from == call.Callee {
			return call.CallerAt, call.Target, true
		}
		return call.CalleeAt, call.Target, true
	}
	if m.URI.Host != "" && !s.isMe(m.URI.Host, m.URI.Port) {
		host, port := m.URI.Host, m.URI.Port
		if port == 0 {
			port = 5060
		}
		return sip.Addr{Proto: m.URI.Transport(), Host: host, Port: port}, m.URI, true
	}
	return sip.Addr{}, sip.URI{}, false
}

// ---------------------------------------------------------------- forwards ---

// hop prepares a request for the next leg: one fewer hop left, this server's
// own Via on top so the response can find its way back, and, for a call being
// set up, a Record-Route so that everything else about the call comes through
// here too.
func (s *Switchboard) hop(out *sip.Message, dest sip.Addr, recordRoute bool, inProto string) {
	if hops, ok := maxForwards(out); ok {
		out.Header.SetFirst("Max-Forwards", strconv.Itoa(hops-1))
	} else {
		out.Header.Set("Max-Forwards", "70")
	}
	if recordRoute {
		s.recordRoute(out, inProto, dest.Proto)
	}
	via := sip.Via{Proto: dest.Proto, Host: s.advertised().Host, Port: s.advertised().Port}
	via.SetParam("branch", s.branch(out))
	out.Header.Prepend("Via", via.String())
}

func (s *Switchboard) advertised() sip.Addr {
	tp := s.transport()
	if tp == nil {
		return sip.Addr{}
	}
	return tp.Advertise()
}

// recordRoute asks both telephones to send everything else about this call
// through here.
//
// There are two of them when the two legs are on different transports, which
// is what RFC 5658 is about: the callee reads the route set in the order it
// arrives and takes the first, the caller reads it off the response in reverse
// and takes what was the last, so the entry naming the transport each of them
// can actually reach us on has to be at its own end of the list.
func (s *Switchboard) recordRoute(out *sip.Message, inProto, outProto string) {
	if !strings.EqualFold(inProto, outProto) {
		out.Header.Prepend("Record-Route", "<"+s.routeURI(inProto).String()+">")
	}
	out.Header.Prepend("Record-Route", "<"+s.routeURI(outProto).String()+">")
}

func (s *Switchboard) routeURI(proto string) sip.URI {
	a := s.advertised()
	u := sip.URI{Scheme: "sip", Host: a.Host, Port: a.Port}
	if strings.EqualFold(proto, "TCP") {
		u.SetParam("transport", "tcp")
	}
	// Loose routing, which is what says the Request-URI is still the callee's
	// and this is merely somewhere to go on the way.
	u.SetFlag("lr")
	return u
}

// stripOurRoutes takes this server's own entries off the front of the route
// set, which is what a telephone puts there because it was asked to.
func (s *Switchboard) stripOurRoutes(m *sip.Message) {
	for i := 0; i < 2; i++ {
		v := m.Header.Get("Route")
		if v == "" {
			return
		}
		n, err := sip.ParseNameAddr(v)
		if err != nil || !s.isMe(n.URI.Host, n.URI.Port) {
			return
		}
		m.Header.DelFirst("Route")
	}
}

// branch is this server's name for a transaction, worked out from the name the
// previous hop gave it.
//
// It has to be the same every time the same request arrives, or a
// retransmission would look like a new call to the telephone downstream. It
// also has to be the same for a CANCEL as for the INVITE it cancels, which
// falls out of deriving it from the caller's branch: RFC 3261 makes those two
// identical at the previous hop.
func (s *Switchboard) branch(m *sip.Message) string {
	v, _ := m.TopVia()
	seed := v.Branch()
	if seed == "" {
		// A telephone older than the magic cookie. Section 8.1.1.7 says to
		// build a transaction identity out of what such a request does carry.
		cseq, _ := m.CSeq()
		seed = m.CallID() + "\x00" + m.From().Tag() + "\x00" + strconv.Itoa(cseq) +
			"\x00" + m.URI.String()
	}
	sum := sha256.Sum256([]byte(s.salt + "\x00" + seed))
	return sip.BranchMagic + hex.EncodeToString(sum[:12])
}

// --------------------------------------------------------------- responses ---

func (s *Switchboard) response(m *sip.Message, from sip.Addr) {
	top, ok := m.TopVia()
	if !ok {
		return
	}
	if !s.isMe(top.Host, top.Port) {
		s.log.Debug("a response that went the wrong way", "via", top.String(), "from", from)
		return
	}
	m.Header.DelFirst("Via")
	next, ok := m.TopVia()
	if !ok {
		// Nothing underneath, so this answers something this server wrote on
		// the telephones' behalf: the CANCEL for a call that rang too long, or
		// a BYE for one it stopped believing in. There is nobody to pass the
		// answer on to, and nothing to do with it.
		return
	}

	_, method := m.CSeq()
	answered := ""
	if method == "INVITE" && len(m.Body) > 0 &&
		strings.Contains(strings.ToLower(m.Header.Get("Content-Type")), "sdp") {
		// The answer, cut down the same way the offer was. This is what puts
		// the eight kilohertz terms in front of the caller as well: an answer
		// that only named the format would leave the caller free to encode as
		// wide as it likes.
		//
		// Where the callee said it would be listening is worth keeping as it
		// goes past. It is the other half of the call, and this is the one
		// place it is ever readable: the audio goes straight between the two
		// telephones, so nothing downstream of here ever sees it again.
		body, media, err := sdp.Restrict(m.Body, s.cfg.Opus)
		if err == nil {
			m.SetBody("application/sdp", body)
			answered = mediaAt(media)
		} else {
			s.log.Warn("the answer was not Opus, which should not have been possible",
				"call", m.CallID(), "err", err)
		}
	}

	s.track(m, method, answered)

	dest := sip.Addr{Proto: next.Proto}
	host, port, err := hostPortOf(next.SendTo())
	if err != nil {
		s.log.Debug("a via with nowhere to go", "via", next.String())
		return
	}
	dest.Host, dest.Port = host, port
	if err := s.transport().Send(m, dest); err != nil {
		s.log.Debug("could not pass on a response", "status", m.Status, "to", dest, "err", err)
	}
}

// track keeps the bookkeeping level with what the two telephones have agreed.
func (s *Switchboard) track(m *sip.Message, method, answered string) {
	cseq, _ := m.CSeq()
	if method != "INVITE" {
		s.calls.Touch(m.CallID(), cseq)
		return
	}
	call, known := s.calls.Get(m.CallID())
	if !known {
		return
	}
	switch {
	case m.Status < 200:
		s.calls.Touch(call.ID, cseq)
	case m.Status < 300:
		answer := Answer{Tag: m.To().Tag(), Session: agreedSession(m), Media: answered}
		if s.calls.Answered(call.ID, answer) {
			// Both ends of the audio, on one line. Each telephone sends to the
			// other's address here and nothing of it comes past this server,
			// so a call with sound in one direction only is a call where one
			// of these two is not what the telephone at that end thinks it is.
			s.log.Info("call answered", "caller", call.Caller, "callee", call.Callee,
				"call", call.ID, "after", time.Since(call.Started).Round(time.Millisecond),
				"session", answer.Session,
				"caller-audio", call.CallerMedia, "callee-audio", answer.Media)
		}
	default:
		// A refusal, or a call cancelled: 487 is what the callee's INVITE ends
		// with once the CANCEL has got there.
		if ended, ok := s.calls.Finish(call.ID); ok {
			if ended.State == Up {
				s.log.Info("call ended", "caller", ended.Caller, "callee", ended.Callee,
					"call", ended.ID, "lasted", lasted(ended))
			} else {
				s.log.Info("call refused", "caller", ended.Caller, "callee", ended.Callee,
					"call", ended.ID, "status", m.Status, "reason", m.Reason)
			}
		}
	}
}

// mediaAt is where a description said its audio goes, for the log and the
// stats. A description with no address in it at all comes out empty rather
// than as a port on nothing, because that is a real thing to see.
func mediaAt(m sdp.Media) string {
	if m.Address == "" {
		return ""
	}
	return fmt.Sprintf("%s:%d", m.Address, m.Port)
}

func lasted(c Call) time.Duration {
	if c.Answered.IsZero() {
		return 0
	}
	return time.Since(c.Answered).Round(time.Second)
}

func hostPortOf(hostport string) (string, int, error) {
	i := strings.LastIndex(hostport, ":")
	if i < 0 {
		return hostport, 5060, nil
	}
	host := strings.Trim(hostport[:i], "[]")
	port, err := strconv.Atoi(hostport[i+1:])
	if err != nil {
		return "", 0, err
	}
	return host, port, nil
}

// normalizeExtension pulls a six digit extension out of whatever was dialled.
// A telephone may put a plus, a space or a dash in the number a person typed,
// and none of those change who is being rung.
func normalizeExtension(user string) string {
	if users.ValidExtension(user) {
		return user
	}
	var digits strings.Builder
	for _, r := range user {
		if r >= '0' && r <= '9' {
			digits.WriteRune(r)
		}
	}
	if out := digits.String(); users.ValidExtension(out) {
		return out
	}
	return ""
}

// --------------------------------------------------------------- sweeping ---

// Sweep forgets registrations that were not refreshed and calls nothing has
// been heard about, and reports how many of each. It is called on a timer.
func (s *Switchboard) Sweep() (registrations, calls int) {
	now := time.Now()
	for _, ext := range s.reg.Reap(now) {
		s.log.Info("registration expired", "extension", ext)
		registrations++
	}
	for _, c := range s.calls.Unanswered(s.cfg.RingTimeout, now) {
		s.giveUp(c)
		calls++
	}
	for _, c := range s.calls.Reap(s.cfg.IdleTimeout, now) {
		s.hangUp(c)
		calls++
	}
	return registrations, calls
}

// giveUp ends a call that has rung too long, by sending the callee the CANCEL
// the caller never got round to sending.
//
// Cancelling it rather than forgetting it is what makes the timeout mean
// anything. The callee stops ringing, answers the CANCEL, and finishes its
// INVITE with a 487 that walks back up the Via stack to the caller by itself,
// so both telephones hear that the call is over, and they hear it from each
// other rather than from a server neither of them was talking to.
//
// Forgetting it left both of them at it. The callee rang at nobody until its
// own patience ran out, the caller listened to a ringback for a call that had
// been written off, and this server had freed both extensions, so a third
// person could ring either of them straight through instead of being told they
// were busy.
// hangUp ends a conversation this server has stopped believing in, by sending
// each telephone the BYE the other one never sent.
//
// Nothing had been heard about the call for the whole idle timeout, which is
// signalling that went missing: a telephone that was unplugged, or a network
// that came and went. Only forgetting it left the other end of that in a call
// with nobody, holding a line it would never be told it could put down, while
// this server had already freed both extensions and would put the next call
// straight through on top of it.
//
// The BYEs are written as though each telephone had sent one to the other,
// because that is the only dialog either of them is in; a request from a proxy
// they were merely routed through is not one they would recognise. What makes
// that possible is the INVITE the call kept and the tag off the answer, which
// between them are the dialog as both ends see it.
func (s *Switchboard) hangUp(call Call) {
	s.log.Warn("nothing was heard about a call for too long",
		"caller", call.Caller, "callee", call.Callee, "call", call.ID,
		"state", call.State, "lasted", lasted(call))
	if call.Invite == nil || call.State != Up {
		// Only an answered call has two ends in a dialog to be let out of it.
		return
	}
	caller, callee := call.Invite.From(), call.Invite.To()
	callee.SetTag(call.ToTag)
	// The caller is reached at the contact it put on its INVITE, which is the
	// address the callee has been sending to all along.
	target, err := sip.ParseNameAddr(call.Invite.Header.Get("Contact"))
	if err != nil {
		s.log.Debug("a call with no contact to hang up", "call", call.ID, "err", err)
		return
	}
	s.bye(call, caller, callee, call.Target, call.CalleeAt)
	s.bye(call, callee, caller, target.URI, call.CallerAt)
}

// bye writes one of them: from one end, to the other, at the address that end
// is reachable on.
func (s *Switchboard) bye(call Call, from, to sip.NameAddr, uri sip.URI, dest sip.Addr) {
	tp := s.transport()
	if tp == nil {
		return
	}
	m := &sip.Message{Method: "BYE", URI: uri}
	m.Header.Add("From", from.String())
	m.Header.Add("To", to.String())
	m.Header.Add("Call-ID", call.ID)
	m.Header.Add("CSeq", strconv.Itoa(call.CSeq+1)+" BYE")
	m.Header.Add("Reason", `SIP;cause=408;text="no signalling"`)
	m.SetBody("", nil)
	s.hop(m, dest, false, dest.Proto)
	if err := tp.Send(m, dest); err != nil {
		s.log.Debug("could not hang a call up", "call", call.ID, "at", dest, "err", err)
	}
}

func (s *Switchboard) giveUp(call Call) {
	s.log.Info("nobody answered", "caller", call.Caller, "callee", call.Callee,
		"call", call.ID, "after", time.Since(call.Started).Round(time.Second))
	tp := s.transport()
	if tp == nil || call.Invite == nil {
		// A ringing call always has its INVITE. Guarding rather than
		// dereferencing, because a sweep is not the place to find out
		// otherwise.
		return
	}
	if err := tp.Send(call.Invite.Cancel(), call.CalleeAt); err != nil {
		s.log.Debug("could not give up on a call", "call", call.ID, "err", err)
	}
}

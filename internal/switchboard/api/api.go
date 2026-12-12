// Package api is the one way in from outside: a client with no account asks
// for one and is given one.
//
// There is no password on this and no sign-up to complete. That is the whole
// design: the telephone in front of it has nobody to ask, so it mints an
// account, keeps it, and registers with it. What stops it being a faucet for
// the entire internet is where it listens, which is the loopback, and a limit
// on how fast one address may ask.
package api

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"runtime/debug"
	"sync"
	"time"

	"github.com/mevdschee/websip-server/internal/switchboard"
	"github.com/mevdschee/websip-server/internal/users"
)

// Config is what the API needs to answer.
type Config struct {
	Users  *users.Store
	Board  *switchboard.Switchboard
	Domain string

	// Transport, Outbound and Regint are what goes into the account line
	// handed back, so that what a caller receives is a line it can use
	// unchanged rather than parts to assemble.
	Transport string
	Outbound  string
	Regint    int

	// PerMinute is how many accounts one address may mint in a minute. It is
	// the only thing standing between an open endpoint and a full disk.
	PerMinute int

	Log *slog.Logger
}

// Server answers the HTTP side.
type Server struct {
	cfg    Config
	log    *slog.Logger
	limits *limiter
}

// New makes one.
func New(cfg Config) *Server {
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.PerMinute <= 0 {
		cfg.PerMinute = 10
	}
	if cfg.Regint <= 0 {
		cfg.Regint = 300
	}
	return &Server{cfg: cfg, log: cfg.Log, limits: newLimiter(cfg.PerMinute)}
}

// Handler is the whole HTTP surface.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/accounts", s.mint)
	mux.HandleFunc("GET /api/stats", s.stats)
	mux.HandleFunc("GET /api/version", s.version)
	mux.HandleFunc("/", s.notFound)
	return mux
}

// account is what minting one comes to.
type account struct {
	Extension string `json:"extension"`
	Name      string `json:"name"`
	Password  string `json:"password"`
	Domain    string `json:"domain"`
	Realm     string `json:"realm"`
	Transport string `json:"transport"`
	Outbound  string `json:"outbound,omitempty"`
	Regint    int    `json:"regint"`
	Codec     string `json:"codec"`
	// Account is the whole thing as one baresip line, which is the form
	// websip-server reads. It is the only field a caller actually needs; the
	// rest are there so it does not have to take the line apart to show any of
	// it on a screen.
	Account string `json:"account"`
}

// mint hands out a new account. This is the only place a password is ever
// given out: there is no endpoint that reads one back, because an endpoint
// that reads one back with no password on it is an endpoint that reads every
// password back given nine hundred thousand tries.
func (s *Server) mint(w http.ResponseWriter, r *http.Request) {
	if !s.limits.allow(sourceOf(r)) {
		s.fail(w, http.StatusTooManyRequests, "accounts are being minted too fast from this address")
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if r.Body != nil {
		// A body is optional: a client with no name for the line is the
		// ordinary case, and an empty request is not an error.
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		if err := dec.Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			s.fail(w, http.StatusBadRequest, "the body is not the JSON object this expects")
			return
		}
	}
	u, err := s.cfg.Users.Mint(req.Name)
	if err != nil {
		s.log.Error("could not mint an account", "err", err)
		s.fail(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	s.log.Info("account minted", "extension", u.Extension, "name", u.Name, "for", sourceOf(r))
	s.write(w, http.StatusCreated, account{
		Extension: u.Extension,
		Name:      u.Name,
		Password:  u.Password,
		Domain:    s.cfg.Domain,
		Realm:     s.cfg.Domain,
		Transport: s.cfg.Transport,
		Outbound:  s.cfg.Outbound,
		Regint:    s.cfg.Regint,
		Codec:     "opus",
		Account:   u.AccountLine(s.cfg.Domain, s.cfg.Transport, s.cfg.Outbound, s.cfg.Regint),
	})
}

// stats says what the switchboard is holding. There are no passwords in it and
// no extensions that are not in use: an open endpoint that lists every account
// on the system is a directory of numbers to ring.
func (s *Server) stats(w http.ResponseWriter, r *http.Request) {
	type call struct {
		Caller string `json:"caller"`
		Callee string `json:"callee"`
		State  string `json:"state"`
		// CallerAudio and CalleeAudio are where each end said it would be
		// listening. The audio goes straight between the two telephones, so
		// these are the whole of what can be said about it from here, and both
		// are given because one on its own cannot tell a call with sound going
		// both ways from a call with sound going one.
		CallerAudio string `json:"caller_audio,omitempty"`
		CalleeAudio string `json:"callee_audio,omitempty"`
		Seconds     int    `json:"seconds"`
		Answered    bool   `json:"answered"`
	}
	type reply struct {
		Domain        string `json:"domain"`
		Accounts      int    `json:"accounts"`
		Registrations int    `json:"registrations"`
		Calls         []call `json:"calls"`
	}
	out := reply{
		Domain:        s.cfg.Domain,
		Accounts:      s.cfg.Users.Count(),
		Registrations: s.cfg.Board.Registrar().Count(),
		Calls:         []call{},
	}
	for _, c := range s.cfg.Board.Calls().All() {
		since := c.Started
		if !c.Answered.IsZero() {
			since = c.Answered
		}
		out.Calls = append(out.Calls, call{
			Caller:      c.Caller,
			Callee:      c.Callee,
			State:       string(c.State),
			CallerAudio: c.CallerMedia,
			CalleeAudio: c.CalleeMedia,
			Seconds:     int(time.Since(since).Seconds()),
			Answered:    !c.Answered.IsZero(),
		})
	}
	s.write(w, http.StatusOK, out)
}

// version says which build is answering, because "the deploy did not take" is
// the first thing anybody says when a change does not show up.
func (s *Server) version(w http.ResponseWriter, r *http.Request) {
	out := map[string]string{"name": "websip-accounts"}
	if info, ok := debug.ReadBuildInfo(); ok {
		out["go"] = info.GoVersion
		for _, setting := range info.Settings {
			switch setting.Key {
			case "vcs.revision":
				out["revision"] = setting.Value
			case "vcs.time":
				out["built"] = setting.Value
			case "vcs.modified":
				out["modified"] = setting.Value
			}
		}
	}
	s.write(w, http.StatusOK, out)
}

func (s *Server) notFound(w http.ResponseWriter, r *http.Request) {
	s.fail(w, http.StatusNotFound, "no such endpoint: this server has POST /api/accounts, GET /api/stats and GET /api/version")
}

func (s *Server) write(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		s.log.Debug("could not write a reply", "err", err)
	}
}

func (s *Server) fail(w http.ResponseWriter, status int, text string) {
	s.write(w, status, map[string]string{"error": text})
}

// sourceOf is the address asking, which is the only thing there is to rate
// limit by. There is no forwarded header read here on purpose: a header the
// caller writes is not a limit, it is a suggestion.
func sourceOf(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// ---------------------------------------------------------------- limiting ---

// limiter is a bucket per address that refills over a minute.
type limiter struct {
	perMinute int
	mu        sync.Mutex
	buckets   map[string]*bucket
	swept     time.Time
}

type bucket struct {
	tokens float64
	seen   time.Time
}

func newLimiter(perMinute int) *limiter {
	return &limiter{perMinute: perMinute, buckets: map[string]*bucket{}, swept: time.Now()}
}

func (l *limiter) allow(source string) bool {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sweep(now)
	b, ok := l.buckets[source]
	if !ok {
		b = &bucket{tokens: float64(l.perMinute), seen: now}
		l.buckets[source] = b
	}
	refill := now.Sub(b.seen).Minutes() * float64(l.perMinute)
	b.tokens = min(b.tokens+refill, float64(l.perMinute))
	b.seen = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// sweep forgets the addresses that have gone quiet, so the map is bounded by
// how many are asking now rather than by how many ever have.
func (l *limiter) sweep(now time.Time) {
	if now.Sub(l.swept) < 5*time.Minute {
		return
	}
	l.swept = now
	for source, b := range l.buckets {
		if now.Sub(b.seen) > 5*time.Minute {
			delete(l.buckets, source)
		}
	}
}

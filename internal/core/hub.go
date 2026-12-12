package core

import (
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/mevdschee/websip-server/internal/limit"
)

// Version is the protocol this server speaks. There is only ever one.
const Version = 1

// Conn is one client's connection, whatever carries it. Reading and writing
// happen on different goroutines, and Close may be called from any.
type Conn interface {
	// Read returns the next control message.
	Read() ([]byte, error)
	Write(control []byte) error
	Ping() error
	Close(reason string)
}

// Config is how a hub is set up.
type Config struct {
	Accounts *Accounts
	// CreatePerMinute and FailuresPerMinute are per address: how many accounts
	// it may make, and how many wrong keys it may offer.
	CreatePerMinute   int
	FailuresPerMinute int
	// LoginWithin is how long a connection may stay without logging in. It has
	// to leave somebody time to decide about moving their account.
	LoginWithin  time.Duration
	PingInterval time.Duration
	Log          *slog.Logger
}

// Hub is where everybody who is connected comes together.
type Hub struct {
	cfg      Config
	accounts *Accounts
	log      *slog.Logger
	creates  *limit.Limiter
	failures *limit.Limiter

	// entering is held from deciding which device has an account to having its
	// session in place, so that of two logins at once the account and the
	// session end up with the same one.
	entering sync.Mutex
	mu       sync.Mutex
	sessions map[string]*session // by number, logged in only
}

// NewHub makes one with nobody on it.
func NewHub(cfg Config) *Hub {
	if cfg.CreatePerMinute <= 0 {
		cfg.CreatePerMinute = 10
	}
	if cfg.FailuresPerMinute <= 0 {
		cfg.FailuresPerMinute = 10
	}
	if cfg.LoginWithin <= 0 {
		cfg.LoginWithin = 2 * time.Minute
	}
	if cfg.PingInterval <= 0 {
		cfg.PingInterval = 10 * time.Second
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	return &Hub{
		cfg: cfg, accounts: cfg.Accounts, log: cfg.Log,
		creates:  limit.New(cfg.CreatePerMinute),
		failures: limit.New(cfg.FailuresPerMinute),
		sessions: map[string]*session{},
	}
}

// Online reports whether a number has its device connected.
func (h *Hub) Online(number string) bool { return h.session(number) != nil }

func (h *Hub) session(number string) *session {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sessions[number]
}

// Serve runs one connection until it ends. from is the address it came from,
// for the limits.
func (h *Hub) Serve(conn Conn, from string) {
	s := &session{
		hub: h, conn: conn, from: limit.Address(from),
		out: make(chan outgoing, 64), closed: make(chan struct{}),
	}
	go s.write(h.cfg.PingInterval)
	s.send(map[string]any{"type": "hello", "version": Version})
	late := time.AfterFunc(h.cfg.LoginWithin, func() { s.close("not logged in") })
	defer late.Stop()

	for {
		data, err := conn.Read()
		if err != nil {
			break
		}
		var m request
		if json.Unmarshal(data, &m) != nil {
			s.answer(m.ID, nil, errInvalid)
			continue
		}
		h.handle(s, &m)
		if s.number != "" {
			late.Stop()
		}
	}
	h.leave(s)
	s.close("")
}

// request is everything a client can say. The set is small, so one struct
// with optional fields does for all of it.
type request struct {
	Type   string `json:"type"`
	ID     int64  `json:"id"`
	Number string `json:"number"`
	Key    string `json:"key"`
	Device string `json:"device"`
	Move   bool   `json:"move"`
	Name   string `json:"name"`
}

func (h *Hub) handle(s *session, m *request) {
	entering := m.Type == "create" || m.Type == "login"
	if entering == (s.number != "") {
		// Not logged in and wanting something else, or logged in already.
		s.answer(m.ID, nil, errInvalid)
		return
	}
	if !entering && h.session(s.number) != s {
		// The account has moved, and this connection is about to be closed.
		s.answer(m.ID, nil, errElsewhere)
		return
	}
	switch m.Type {
	case "create":
		h.create(s, m)
	case "login":
		h.login(s, m)
	case "name":
		s.answer(m.ID, nil, h.accounts.Rename(s.number, m.Name))
	case "block":
		s.answer(m.ID, nil, h.accounts.Block(s.number, m.Number))
	case "unblock":
		s.answer(m.ID, nil, h.accounts.Unblock(s.number, m.Number))
	case "delete":
		h.delete(s, m)
	default:
		s.answer(m.ID, nil, errInvalid)
	}
}

func (h *Hub) create(s *session, m *request) {
	if !validDevice(m.Device) {
		s.answer(m.ID, nil, errInvalid)
		return
	}
	if !h.creates.Allow(s.from) {
		s.answer(m.ID, nil, errLimit)
		return
	}
	h.entering.Lock()
	defer h.entering.Unlock()
	a, key, err := h.accounts.Create(m.Device)
	if err != nil {
		s.answer(m.ID, nil, err)
		return
	}
	h.log.Info("account created", "number", a.Number)
	h.enter(s, a.Number, false)
	s.answer(m.ID, map[string]any{"number": a.Number, "key": key}, nil)
}

func (h *Hub) login(s *session, m *request) {
	if !validDevice(m.Device) {
		s.answer(m.ID, nil, errInvalid)
		return
	}
	if !h.failures.Allow(s.from) {
		s.answer(m.ID, nil, errLimit)
		return
	}
	h.entering.Lock()
	defer h.entering.Unlock()
	a, moved, err := h.accounts.Login(m.Number, m.Key, m.Device, m.Move)
	if !errors.Is(err, errLogin) {
		h.failures.Refund(s.from)
	}
	if err != nil {
		s.answer(m.ID, nil, err)
		return
	}
	h.enter(s, a.Number, moved)
	blocked := a.Blocked
	if blocked == nil {
		blocked = []string{}
	}
	s.answer(m.ID, map[string]any{
		"name": a.Name, "blocked": blocked, "line": nil, "call": nil,
	}, nil)
}

// enter puts a session in place of whatever was there.
func (h *Hub) enter(s *session, number string, moved bool) {
	h.mu.Lock()
	old := h.sessions[number]
	h.sessions[number] = s
	s.number = number
	h.mu.Unlock()
	if old == nil {
		return
	}
	if moved {
		old.send(map[string]any{"type": "moved"})
	}
	old.finish("logged in again")
}

// leave takes a session out, unless another has taken its place.
func (h *Hub) leave(s *session) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if s.number != "" && h.sessions[s.number] == s {
		delete(h.sessions, s.number)
	}
}

// delete asks for the key again. It cannot be undone, and a device left lying
// around unlocked should not be enough.
func (h *Hub) delete(s *session, m *request) {
	if !h.failures.Allow(s.from) {
		s.answer(m.ID, nil, errLimit)
		return
	}
	h.entering.Lock()
	defer h.entering.Unlock()
	_, err := h.accounts.Check(s.number, m.Key)
	if !errors.Is(err, errLogin) {
		h.failures.Refund(s.from)
	}
	if err == nil && h.session(s.number) != s {
		err = errElsewhere // moved while this was on its way
	}
	if err == nil {
		err = h.accounts.Delete(s.number)
	}
	s.answer(m.ID, nil, err)
	if err != nil {
		return
	}
	h.log.Info("account deleted", "number", s.number)
	h.leave(s)
	s.finish("the account was deleted")
}

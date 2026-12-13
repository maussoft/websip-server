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
const Version = 2

// Conn is one client's connection, whatever carries it. Reading and writing
// happen on different goroutines, and Close may be called from any.
type Conn interface {
	// Read returns the next message. Audio is binary and everything else is
	// text.
	Read() (binary bool, data []byte, err error)
	Write(binary bool, data []byte) error
	Ping() error
	Close(reason string)
}

// Notifier wakes a device that is not connected, or is and has gone to sleep.
type Notifier interface {
	// Ring says who is calling. line is empty for a call between numbers.
	Ring(device, name, number, line string) int
	// Message says who has written, and not what. It is for a device that is
	// not connected.
	Message(device, name, number string) int
	// Reachable reports whether there is any way to wake a device.
	Reachable(device string) bool
	// Forget drops what is known about reaching a device.
	Forget(device string)
}

// Mailer sends the codes that confirm an email address.
type Mailer interface {
	// SendCode returns once the mail has been handed over, and does not take
	// longer than a person is prepared to wait.
	SendCode(to, code string) error
	// SendChanged tells the address a number had that it has another one now.
	SendChanged(to, number string) error
}

// Audio is how clients are asked to encode.
type Audio struct {
	FrameMs int `json:"frameMs"`
	Bitrate int `json:"bitrate"`
}

// Config is how a hub is set up.
type Config struct {
	Accounts *Accounts
	Notifier Notifier // may be nil
	Mailer   Mailer   // may be nil, and then nobody can get a number
	Lines    Lines    // may be nil, and then there are no outside lines
	Audio    Audio
	// MaxFile is the largest file that is passed on, in bytes. With 0 none are.
	MaxFile int64
	// CreatePerMinute and FailuresPerMinute are per address: how many accounts
	// it may make, and how many wrong keys it may offer.
	CreatePerMinute   int
	FailuresPerMinute int
	// CodesPerHour is how many codes may be sent to one email address, and
	// CodesPerNetwork how many one network address may ask for in that time.
	CodesPerHour    int
	CodesPerNetwork int
	// LoginWithin is how long a connection may stay without logging in. It has
	// to leave somebody time to decide about moving their account. One that has
	// been sent a code may stay for as long as that works.
	LoginWithin  time.Duration
	PingInterval time.Duration
	// RingFor is how long an unanswered call lasts, and ReturnWithin how long
	// a call waits for a connection that was lost.
	RingFor      time.Duration
	ReturnWithin time.Duration
	Log          *slog.Logger
}

// Hub is where everybody who is connected comes together.
type Hub struct {
	cfg      Config
	accounts *Accounts
	log      *slog.Logger
	creates  *limit.Limiter
	mails    *limit.Limiter // per email address
	asks     *limit.Limiter // per network address, for the same mails
	codes    *codes
	failures *limit.Limiter
	dials    *limit.Limiter // per number
	unknown  *limit.Limiter // per number, for numbers that do not exist
	messages *limit.Limiter // per number
	typings  *limit.Limiter // per number
	notices  *limit.Limiter // per sender and receiver
	lineSets *limit.Limiter // per number

	// entering is held from deciding which device has an account to having its
	// session in place, so that of two logins at once the account and the
	// session end up with the same one.
	entering sync.Mutex
	// mu covers all that follows, and everything about calls, presence, chat,
	// files and lines.
	// Nothing may wait while holding it.
	mu       sync.Mutex
	sessions map[string]*session // by number, logged in only
	calls    map[string]*call    // by number, so a call is in here twice
	// waiting is who has something for whom: by the number it is for, and then
	// by the number that has it. What it is, the server does not know.
	waiting map[string]map[string]bool
	trunks  map[string]*trunk // by number, the lines that are open
	files   map[fileKey]*transfer
	tickets map[string]ticket // by token
	stopped bool
}

// NewHub makes one with nobody on it.
func NewHub(cfg Config) *Hub {
	if cfg.CreatePerMinute <= 0 {
		cfg.CreatePerMinute = 10
	}
	if cfg.FailuresPerMinute <= 0 {
		cfg.FailuresPerMinute = 10
	}
	if cfg.CodesPerHour <= 0 {
		cfg.CodesPerHour = 5
	}
	if cfg.CodesPerNetwork <= 0 {
		cfg.CodesPerNetwork = 30
	}
	if cfg.LoginWithin <= 0 {
		cfg.LoginWithin = 2 * time.Minute
	}
	if cfg.PingInterval <= 0 {
		cfg.PingInterval = 10 * time.Second
	}
	if cfg.RingFor <= 0 {
		cfg.RingFor = 30 * time.Second
	}
	if cfg.ReturnWithin <= 0 {
		cfg.ReturnWithin = 20 * time.Second
	}
	if cfg.Audio.FrameMs <= 0 {
		cfg.Audio.FrameMs = 20
	}
	if cfg.Audio.Bitrate <= 0 {
		cfg.Audio.Bitrate = 24000
	}
	if cfg.Notifier == nil {
		cfg.Notifier = nobody{}
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	return &Hub{
		cfg: cfg, accounts: cfg.Accounts, log: cfg.Log,
		creates:  limit.New(cfg.CreatePerMinute),
		mails:    limit.Per(cfg.CodesPerHour, time.Hour),
		asks:     limit.Per(cfg.CodesPerNetwork, time.Hour),
		codes:    newCodes(),
		failures: limit.New(cfg.FailuresPerMinute),
		dials:    limit.New(30),
		unknown:  limit.New(10),
		messages: limit.New(60),
		typings:  limit.New(60),
		notices:  limit.New(3),
		lineSets: limit.Per(20, time.Hour),
		trunks:   map[string]*trunk{},
		files:    map[fileKey]*transfer{},
		tickets:  map[string]ticket{},
		sessions: map[string]*session{},
		calls:    map[string]*call{},
		waiting:  map[string]map[string]bool{},
	}
}

// nobody is the notifier of a server that does not send notifications.
type nobody struct{}

func (nobody) Ring(_, _, _, _ string) int { return 0 }
func (nobody) Message(_, _, _ string) int { return 0 }
func (nobody) Reachable(string) bool      { return false }
func (nobody) Forget(string)              {}

// Stats is how busy it is, in counts only: who is here is nobody's business.
type Stats struct {
	Accounts int `json:"accounts"`
	Online   int `json:"online"`
	Calls    int `json:"calls"`
	Lines    int `json:"lines"`
	Files    int `json:"files"`
}

// Stats counts what there is now.
func (h *Hub) Stats() Stats {
	h.mu.Lock()
	defer h.mu.Unlock()
	seen := map[*call]bool{}
	for _, c := range h.calls {
		seen[c] = true
	}
	return Stats{Accounts: h.accounts.Count(), Online: len(h.sessions), Calls: len(seen), Lines: len(h.trunks), Files: len(h.files)}
}

// Close lets everybody go. Their clients come back by themselves.
func (h *Hub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.stopped = true
	for number := range h.trunks {
		h.closeLine(number)
	}
	h.endAllFiles()
	for _, s := range h.sessions {
		s.close("the server is stopping")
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
		// Half a second of audio. More would be delay that nobody asked for.
		// The messages are for everything that can arrive at once when somebody
		// comes back and all their waiting messages with them.
		out: make(chan outgoing, 256), audio: make(chan []byte, 25),
		closed: make(chan struct{}),
		watch:  map[string]bool{}, shown: map[string]bool{},
		unconfirmed: map[string]int{},
	}
	h.mu.Lock()
	stopped := h.stopped
	h.mu.Unlock()
	if stopped {
		conn.Close("the server is stopping")
		return
	}
	go s.write(h.cfg.PingInterval)
	s.send(map[string]any{"type": "hello", "version": Version, "audio": h.cfg.Audio,
		"lines": h.cfg.Lines != nil, "maxFile": h.cfg.MaxFile})
	s.late = time.AfterFunc(h.cfg.LoginWithin, func() { s.close("not logged in") })
	defer s.late.Stop()

	for {
		binary, data, err := conn.Read()
		if err != nil {
			break
		}
		if binary {
			h.relay(s, data)
			continue
		}
		var m request
		if json.Unmarshal(data, &m) != nil {
			s.answer(m.ID, nil, errInvalid)
			continue
		}
		h.handle(s, &m)
		if s.number != "" {
			s.late.Stop()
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
	Email  string `json:"email"`
	Code   string `json:"code"`

	Numbers []string `json:"numbers"`
	To      string   `json:"to"`
	Via     string   `json:"via"`
	Call    string   `json:"call"`
	Msg     string   `json:"msg"`
	Text    string   `json:"text"`

	Account  string `json:"account"`
	Password string `json:"password"`
	Digits   string `json:"digits"`
	File     string `json:"file"`
	Size     int64  `json:"size"`
	Pub      string `json:"pub"`
	Known    bool   `json:"known"`
}

func (h *Hub) handle(s *session, m *request) {
	in := s.number != ""
	// An address is confirmed to log in with it, and later on to change it.
	mail := m.Type == "email" || m.Type == "confirm"
	if !mail && in == (m.Type == "login") {
		// Not logged in and wanting something else, or logged in already.
		s.answer(m.ID, nil, errInvalid)
		return
	}
	if in && h.session(s.number) != s {
		// The account has moved, and this connection is about to be closed.
		s.answer(m.ID, nil, errElsewhere)
		return
	}
	switch m.Type {
	case "login":
		h.login(s, m)
	case "email":
		h.email(s, m)
	case "confirm":
		if in {
			h.changeEmail(s, m)
		} else {
			h.confirm(s, m)
		}
	case "name":
		s.answer(m.ID, nil, h.accounts.Rename(s.number, m.Name))
	case "block":
		err := h.accounts.Block(s.number, m.Number)
		if err == nil {
			h.blocked(s.number, m.Number)
		}
		s.answer(m.ID, nil, err)
	case "unblock":
		err := h.accounts.Unblock(s.number, m.Number)
		if err == nil {
			h.blocked(s.number, m.Number)
		}
		s.answer(m.ID, nil, err)
	case "watch":
		h.watch(s, m)
	case "call":
		h.startCall(s, m)
	case "answer":
		h.answerCall(s, m)
	case "decline", "hangup":
		h.hangUp(s, m)
	case "message":
		h.message(s, m)
	case "received":
		h.received(s, m)
	case "typing":
		h.typing(s, m)
	case "forget":
		h.forget(s, m)
	case "digits":
		h.digits(s, m)
	case "line-set":
		h.setLine(s, m)
	case "line-remove":
		h.removeLine(s, m)
	case "file-offer":
		h.offerFile(s, m)
	case "file-accept":
		h.acceptFile(s, m)
	case "file-cancel":
		h.cancelFile(s, m)
	case "delete":
		h.delete(s, m)
	default:
		s.answer(m.ID, nil, errInvalid)
	}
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
	a, from, err := h.accounts.Login(m.Number, m.Key, m.Device, m.Move)
	if !errors.Is(err, errLogin) {
		h.failures.Refund(s.from)
	}
	if err != nil {
		s.answer(m.ID, nil, err)
		return
	}
	if from != "" {
		h.cfg.Notifier.Forget(from)
	}
	h.enter(s, a.Number, from != "", m.ID, about(a))
}

// about is an account as its owner is told of it on logging in.
func about(a Account) map[string]any {
	blocked := a.Blocked
	if blocked == nil {
		blocked = []string{}
	}
	return map[string]any{"email": a.Email, "name": a.Name, "blocked": blocked}
}

// enter puts a session in place of whatever was there, and answers the login
// that did it. The answer is queued before anybody else can reach the session,
// so it is always the first thing a client hears.
func (h *Hub) enter(s *session, number string, moved bool, id int64, reply map[string]any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	old := h.sessions[number]
	c := h.calls[number]
	// Ringing has not been answered by any device yet, so it may go on on the
	// new one. Anything further along belongs to the old.
	ringing := c != nil && c.callee == number && !c.up
	if moved && c != nil && !ringing {
		h.end(c, "moved")
		c = nil
	}

	if moved {
		h.dropWaiting(number) // those messages stay behind on the old device
		h.endFiles(number, "")
	}
	if old != nil {
		h.undelivered(old)
	}

	s.number = number
	h.sessions[number] = s
	if old != nil && !moved {
		// The client sends its contacts again in a moment. Until then it has
		// the same ones, or everybody would see it go away and come back.
		s.watch = old.watch
	}

	reply["line"] = nil
	if a, ok := h.accounts.Get(number); ok {
		if t := h.openLine(a); t != nil {
			reply["line"] = t.describe()
		}
	}
	reply["call"] = nil
	if c != nil && !ringing {
		reply["call"] = h.describe(c, number)
	}
	s.answer(id, reply, nil)
	switch {
	case ringing:
		s.send(h.incoming(c))
	case c != nil:
		h.returned(c, number)
	}
	h.arrived(number)

	if old != nil {
		if moved {
			old.send(map[string]any{"type": "moved"})
			for other := range old.watch {
				h.refresh(other, number)
			}
		}
		old.finish("logged in again")
	}
}

// leave takes a session out, unless another has taken its place.
func (h *Hub) leave(s *session) {
	// Whoever wrote to a connection that was dying has not been read.
	for _, from := range h.takeOut(s) {
		h.notify(from, s.number)
	}
}

// takeOut is leave without the notifications, and returns who they are from.
func (h *Hub) takeOut(s *session) (missed []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if s.number == "" || h.sessions[s.number] != s {
		return nil
	}
	delete(h.sessions, s.number)
	if _, ok := h.accounts.Get(s.number); ok {
		missed = h.undelivered(s)
	}
	for other := range s.watch {
		h.refresh(other, s.number)
	}
	h.offersLeft(s.number)
	if c := h.calls[s.number]; c != nil {
		h.lost(c, s.number)
	}
	if h.trunks[s.number] != nil {
		h.lineLeft()
	}
	return missed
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
	a, err := h.accounts.Check(s.number, m.Key)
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
	h.cfg.Notifier.Forget(a.Device)
	h.mu.Lock()
	h.end(h.calls[s.number], "hangup")
	h.closeLine(s.number)
	h.endFiles(s.number, "")
	h.dropWaiting(s.number)
	delete(h.waiting, s.number)
	h.mu.Unlock()
	h.leave(s)
	s.finish("the account was deleted")
}

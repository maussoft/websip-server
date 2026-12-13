package core

import (
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/mevdschee/websip-server/internal/limit"
)

// Version is the protocol this server speaks. There is only ever one.
const Version = 5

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
	// Ring says who is calling. name and line are empty for a call between
	// accounts. call is its id: this can arrive after the call was answered, and
	// then a client has to know that it is about that one.
	Ring(device, call, name, number, line string) int
	// Message says who has written, and not what. It is for a device that is
	// not connected. The number is there to tell people apart and not to show.
	Message(device, number, username string) int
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
	// SendChanged tells the address an account had that it has another one now.
	SendChanged(to, username string) error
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
	Mailer   Mailer   // may be nil, and then nobody can log in or get an account
	Lines    Lines    // may be nil, and then there are no outside lines
	Audio    Audio
	// MaxFile is the largest file that is passed on, in bytes. With 0 none are.
	MaxFile int64
	// MaxGroupFile is the same for a group, where each person gets it apart.
	MaxGroupFile int64
	// FileRate is how fast each file is passed on, in bits per second, so that
	// files leave room for calls. With 0 there is no limit.
	FileRate int
	// CreatePerMinute and FailuresPerMinute are per address: how many accounts
	// it may make, and how many wrong keys it may offer.
	CreatePerMinute   int
	FailuresPerMinute int
	// CodesPerHour is how many codes may be sent to one email address, and
	// CodesPerNetwork how many one network address may ask for in that time.
	CodesPerHour    int
	CodesPerNetwork int
	// LoginWithin is how long a connection may stay without logging in. It has
	// to leave somebody time to type their email address. One that has been sent
	// a code may stay for as long as that works.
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
	names    *limit.Limiter // per network address, for usernames that are tried
	mails    *limit.Limiter // per email address
	asks     *limit.Limiter // per network address, for the same mails
	codes    *codes
	failures *limit.Limiter
	dials    *limit.Limiter // per account
	renames  *limit.Limiter // per account
	unknown  *limit.Limiter // per account, for people that do not exist
	messages *limit.Limiter // per account
	typings  *limit.Limiter // per account
	mutes    *limit.Limiter // per account
	notices  *limit.Limiter // per sender and receiver
	lineSets *limit.Limiter // per account

	// entering is held from deciding that a device may log in to having its
	// session in place, so that one that is logged out at the same moment does
	// not stay.
	entering sync.Mutex
	// mu covers all that follows, and everything about calls, presence, chat,
	// files and lines.
	// Nothing may wait while holding it.
	mu sync.Mutex
	// sessions is who is connected, by account and then by device. There is no
	// empty map in it.
	sessions map[string]map[string]*session
	calls    map[string]*call // by account, so a call is in here twice
	// rooms is the calls in groups, by group, and joined which of them an account
	// is in or is rung for.
	rooms  map[string]*room
	joined map[string]*room
	// waiting is who has something for whom: by the account it is for, and then
	// by the device that has it. What it is, the server does not know.
	waiting map[string]map[place]bool
	trunks  map[string]*trunk // by account, the lines that are open
	files   map[fileKey]*transfer
	turns   int64             // files that were accepted, to keep their order
	tickets map[string]ticket // by token
	stopped bool
}

// place is one device of an account.
type place struct{ number, device string }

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
		names:    limit.New(20),
		mails:    limit.Per(cfg.CodesPerHour, time.Hour),
		asks:     limit.Per(cfg.CodesPerNetwork, time.Hour),
		codes:    newCodes(),
		failures: limit.New(cfg.FailuresPerMinute),
		dials:    limit.New(30),
		renames:  limit.Per(5, 24*time.Hour),
		unknown:  limit.New(10),
		messages: limit.New(60),
		typings:  limit.New(60),
		mutes:    limit.New(60),
		notices:  limit.New(3),
		lineSets: limit.Per(20, time.Hour),
		trunks:   map[string]*trunk{},
		files:    map[fileKey]*transfer{},
		tickets:  map[string]ticket{},
		sessions: map[string]map[string]*session{},
		calls:    map[string]*call{},
		rooms:    map[string]*room{},
		joined:   map[string]*room{},
		waiting:  map[string]map[place]bool{},
	}
}

// nobody is the notifier of a server that does not send notifications.
type nobody struct{}

func (nobody) Ring(_, _, _, _, _ string) int { return 0 }
func (nobody) Message(_, _, _ string) int    { return 0 }
func (nobody) Reachable(string) bool         { return false }
func (nobody) Forget(string)                 {}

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
	return Stats{Accounts: h.accounts.Count(), Online: len(h.sessions), Calls: len(seen) + len(h.rooms), Lines: len(h.trunks), Files: len(h.files)}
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
	for _, devices := range h.sessions {
		for _, s := range devices {
			s.close("the server is stopping")
		}
	}
}

// Online reports whether an account has a device connected.
func (h *Hub) Online(number string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.sessions[number]) > 0
}

// here reports whether a session is still the one of its device. The caller
// holds mu.
func (h *Hub) here(s *session) bool { return h.sessions[s.number][s.device] == s }

func (h *Hub) present(s *session) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.here(s)
}

// others is every device of the account of s but its own. The caller holds mu.
func (h *Hub) others(s *session, v any) {
	for device, other := range h.sessions[s.number] {
		if device != s.device {
			other.send(v)
		}
	}
}

// changed tells the other devices of an account how it is now.
func (h *Hub) changed(s *session) {
	a, ok := h.accounts.Get(s.number)
	if !ok {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for device, other := range h.sessions[s.number] {
		if device != s.device {
			m := h.about(a, device)
			m["type"] = "account"
			other.send(m)
		}
	}
}

// Serve runs one connection until it ends. from is the address it came from,
// for the limits.
func (h *Hub) Serve(conn Conn, from string) {
	s := &session{
		hub: h, conn: conn, from: limit.Address(from),
		// Half a second of audio. More would be delay that nobody asked for.
		// The messages are for everything that can arrive at once when somebody
		// comes back and all their waiting messages with them.
		out: make(chan outgoing, 256), audio: newAudioQueue(25),
		closed: make(chan struct{}),
		watch:  map[string]bool{}, shown: map[string]bool{},
		unconfirmed: map[passed]string{}, vouched: map[string]bool{},
	}
	h.mu.Lock()
	stopped := h.stopped
	h.mu.Unlock()
	if stopped {
		conn.Close("the server is stopping")
		return
	}
	go s.write(h.cfg.PingInterval)
	s.send(map[string]any{"type": "hello", "version": Version, "server": h.accounts.server, "audio": h.cfg.Audio,
		"lines": h.cfg.Lines != nil, "maxFile": h.cfg.MaxFile, "maxGroupFile": h.maxGroupFile(), "fileRate": h.cfg.FileRate})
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
		// They may have been typed with capitals.
		m.Username, m.Who = strings.ToLower(m.Username), strings.ToLower(m.Who)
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
	// Username is one that is to be taken, and Who a username or a number to
	// look up. Everywhere else people are numbers.
	Username string `json:"username"`
	Who      string `json:"who"`

	Key    string `json:"key"`
	Device string `json:"device"`
	Label  string `json:"label"`
	Name   string `json:"name"`
	Email  string `json:"email"`
	Code   string `json:"code"`

	Numbers []string `json:"numbers"`
	To      string   `json:"to"`
	Via     string   `json:"via"`
	Call    string   `json:"call"`
	Muted   bool     `json:"muted"`
	Msg     string   `json:"msg"`
	Text    string   `json:"text"`

	Account  string `json:"account"`
	Password string `json:"password"`
	Digits   string `json:"digits"`
	File     string `json:"file"`
	Size     int64  `json:"size"`
	Pub      string `json:"pub"`
	Known    bool   `json:"known"`

	// Group is what a message or a call is in, if it is not between two. Then
	// Numbers is who it is for.
	Group *Group `json:"group"`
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
	if in && !h.present(s) {
		// This connection is about to be closed.
		s.answer(m.ID, nil, errReplaced)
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
	case "username":
		h.rename(s, m)
	case "lookup":
		h.lookup(s, m)
	case "device-remove":
		h.removeDevice(s, m)
	case "block":
		err := h.accounts.Block(s.number, m.Number)
		if err == nil {
			h.blocked(s.number, m.Number)
			h.changed(s)
		}
		s.answer(m.ID, nil, err)
	case "unblock":
		err := h.accounts.Unblock(s.number, m.Number)
		if err == nil {
			h.blocked(s.number, m.Number)
			h.changed(s)
		}
		s.answer(m.ID, nil, err)
	case "watch":
		h.watch(s, m)
	case "call":
		if m.Group != nil {
			h.startRoom(s, m)
		} else {
			h.startCall(s, m)
		}
	case "join":
		h.join(s, m)
	case "answer":
		h.answerCall(s, m)
	case "decline", "hangup":
		h.hangUp(s, m)
	case "message":
		if m.Group != nil {
			h.groupMessage(s, m)
		} else {
			h.message(s, m)
		}
	case "group-list":
		h.groupMessage(s, m)
	case "group-leave":
		h.groupTell(s, m)
	case "received":
		h.received(s, m)
	case "typing":
		if m.Group != nil {
			h.groupTell(s, m)
		} else {
			h.typing(s, m)
		}
	case "mute":
		h.mute(s, m)
	case "forget":
		h.forget(s, m)
	case "digits":
		h.digits(s, m)
	case "line-set":
		h.setLine(s, m)
	case "line-remove":
		h.removeLine(s, m)
	case "file-offer":
		if m.Group != nil {
			h.offerToGroup(s, m)
		} else {
			h.offerFile(s, m)
		}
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
	a, err := h.accounts.Login(m.Number, m.Device, m.Key)
	if !errors.Is(err, errLogin) {
		h.failures.Refund(s.from)
	}
	if err != nil {
		s.answer(m.ID, nil, err)
		return
	}
	h.enter(s, a.Number, m.Device, m.ID, h.about(a, m.Device))
}

// about is an account as its owner is told of it on one of its devices.
func (h *Hub) about(a Account, device string) map[string]any {
	blocked := []map[string]any{}
	for _, n := range a.Blocked {
		blocked = append(blocked, map[string]any{"number": n, "username": h.accounts.Username(n)})
	}
	devices := []map[string]any{}
	for _, d := range a.Devices {
		devices = append(devices, map[string]any{
			"device": d.handle(), "label": d.Label, "seen": d.Seen.Format(time.DateOnly), "here": d.ID == device,
		})
	}
	return map[string]any{"username": a.Username, "email": a.Email, "blocked": blocked, "devices": devices}
}

// lookup finds somebody by their username, or by their number.
func (h *Hub) lookup(s *session, m *request) {
	if !validUsername(m.Who) && !validNumber(m.Who) {
		s.answer(m.ID, nil, errInvalid)
		return
	}
	// Who is here can be found out by trying, so there is an end to that.
	if !h.unknown.Allow(s.number) {
		s.answer(m.ID, nil, errLimit)
		return
	}
	a, ok := h.accounts.Lookup(m.Who)
	if !ok {
		s.answer(m.ID, nil, errNumber)
		return
	}
	h.unknown.Refund(s.number)
	s.answer(m.ID, map[string]any{"number": a.Number, "username": a.Username}, nil)
}

// rename gives the account another username, and tells it to everybody who sees
// that it is online. The others find out when they next see or hear from it.
func (h *Hub) rename(s *session, m *request) {
	if !validUsername(m.Username) {
		s.answer(m.ID, nil, errInvalid)
		return
	}
	if h.accounts.Username(s.number) == m.Username {
		s.answer(m.ID, map[string]any{"username": m.Username}, nil)
		return
	}
	if !h.names.Allow(s.from) || !h.renames.Allow(s.number) {
		s.answer(m.ID, nil, errLimit)
		return
	}
	if err := h.accounts.SetUsername(s.number, m.Username); err != nil {
		h.renames.Refund(s.number)
		s.answer(m.ID, nil, err)
		return
	}
	s.answer(m.ID, map[string]any{"username": m.Username}, nil)
	h.changed(s)
	h.mu.Lock()
	defer h.mu.Unlock()
	// Asked for again, because another device may have changed it since.
	now := h.accounts.Username(s.number)
	for _, devices := range h.sessions {
		for _, other := range devices {
			if h.visible(other, s.number) {
				other.send(map[string]any{"type": "username", "number": s.number, "username": now})
			}
		}
	}
}

// enter puts a session in place of whatever its device had, and answers the
// login that did it. The answer is queued before anybody else can reach the
// session, so it is always the first thing a client hears.
func (h *Hub) enter(s *session, number, device string, id int64, reply map[string]any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	old := h.sessions[number][device]
	if old != nil {
		h.undelivered(old)
		// The client sends its contacts again in a moment. Until then it has
		// the same ones, or everybody would see it go away and come back.
		s.watch = old.watch
	}
	s.number, s.device = number, device
	if h.sessions[number] == nil {
		h.sessions[number] = map[string]*session{}
	}
	h.sessions[number][device] = s

	c := h.calls[number]
	// Ringing has not been answered by any device yet, so it is for this one
	// too. Anything further along belongs to the device it is on.
	ringing := c != nil && c.callee == number && !c.up
	if !ringing && c != nil && c.on[number] != device {
		c = nil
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
	r := h.joined[number]
	if r != nil && r.seats[number] != nil && r.seats[number].device == device {
		reply["call"] = map[string]any{"call": r.id, "group": r.group.ID, "state": "up"}
	}
	reply["queued"] = h.queuedFiles(place{number, device})
	s.answer(id, reply, nil)
	switch {
	case ringing:
		s.send(h.incoming(c))
	case c != nil:
		h.returned(c, number)
	}
	h.enterRooms(s)
	h.arrived(number)
	h.backInQueue(place{number, device})
	if old != nil {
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
	if s.number == "" || !h.here(s) {
		return nil
	}
	delete(h.sessions[s.number], s.device)
	last := len(h.sessions[s.number]) == 0
	if last {
		delete(h.sessions, s.number)
	}
	if _, ok := h.accounts.Get(s.number); ok {
		missed = h.undelivered(s)
	}
	if !last {
		// Another device is there to have them.
		missed = nil
		h.arrived(s.number)
	}
	for other := range s.watch {
		h.refresh(other, s.number)
	}
	if last {
		h.offersLeft(s.number)
	}
	h.leftQueue(place{s.number, s.device})
	if c := h.calls[s.number]; c != nil && c.on[s.number] == s.device {
		h.lost(c, s.number)
	}
	if r := h.joined[s.number]; r != nil && r.seats[s.number] != nil && r.seats[s.number].device == s.device {
		h.roomLost(r, s.number)
	}
	if h.trunks[s.number] != nil {
		h.lineLeft()
	}
	return missed
}

// removeDevice logs a device out, which can be the one that asks for it.
func (h *Hub) removeDevice(s *session, m *request) {
	h.entering.Lock()
	defer h.entering.Unlock()
	device, err := h.accounts.RemoveDevice(s.number, m.Device)
	s.answer(m.ID, nil, err)
	if err != nil {
		return
	}
	h.log.Info("account logged out on a device", "number", s.number)
	h.dropDevice(s.number, device)
	h.changed(s)
}

// dropDevice ends everything that goes on on a device that is not logged in any
// more. Its client finds out why when it comes back.
func (h *Hub) dropDevice(number, device string) {
	h.cfg.Notifier.Forget(device)
	h.mu.Lock()
	if c := h.calls[number]; c != nil && c.on[number] == device {
		h.end(c, "hangup")
	}
	if r := h.joined[number]; r != nil && r.seats[number] != nil && r.seats[number].device == device {
		h.stand(r, number)
		h.roomChanged(r)
	}
	h.endFilesOf(place{number, device})
	h.dropWaiting(place{number, device})
	s := h.sessions[number][device]
	h.mu.Unlock()
	if s != nil {
		h.leave(s)
		s.finish("logged out")
	} else {
		h.CloseIdleLines() // it may have been the last that could be woken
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
	a, err := h.accounts.Check(s.number, s.device, m.Key)
	if !errors.Is(err, errLogin) {
		h.failures.Refund(s.from)
	}
	if err == nil {
		err = h.accounts.Delete(s.number)
	}
	s.answer(m.ID, nil, err)
	if err != nil {
		return
	}
	h.log.Info("account deleted", "number", s.number)
	h.mu.Lock()
	h.end(h.calls[s.number], "hangup")
	h.leaveRooms(s.number)
	h.closeLine(s.number)
	h.endFiles(s.number, "")
	delete(h.waiting, s.number)
	h.mu.Unlock()
	for _, d := range a.Devices {
		h.dropDevice(s.number, d.ID)
	}
}

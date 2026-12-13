package core

import (
	"crypto/rand"
	"encoding/hex"
	"slices"
	"strings"
	"time"
	"unicode"
)

// Lines is how an account gets an outside line. The hub knows no more of the
// telephone network than this.
type Lines interface {
	// Check reads an account as its owner wrote it. What is wrong with it is
	// for them to read.
	Check(account, password string) (LineInfo, error)
	// Open starts a line. From then on the owner hears of everything about it.
	Open(account, password string, owner LineOwner) (Line, error)
}

// Line is one line. Nothing in it may wait, or call the owner from within,
// because the hub uses it while holding its lock.
type Line interface {
	Dial(to string) Outside
	Close()
}

// Outside is the far side of one call over a line. The same goes for it.
type Outside interface {
	Answer()
	// Hangup ends the call, or turns it away when it has not been answered. The
	// reason is one of those in PROTOCOL.md. It does nothing to a call that is
	// over already.
	Hangup(reason string)
	Audio(frame []byte)
	Digits(digits string)
	// Restarted says that the numbering of the audio begins again.
	Restarted()
}

// LineOwner hears from a line.
type LineOwner interface {
	LineState(state, detail string)
	LineIncoming(c Outside, from, name, codec string)
	// LineEarly is sound before the call is answered, such as the provider
	// explaining why it will not be.
	LineEarly(c Outside, codec string)
	LineUp(c Outside, codec string)
	LineEnded(c Outside, reason, detail string)
	LineAudio(c Outside, frame []byte)
}

// The states of a line. One that only calls out has nothing to register.
const (
	LineRegistering = "registering"
	LineRegistered  = "registered"
	LineFailed      = "failed"
	LineOutbound    = "outbound"
)

// LineInfo is what the owner of a line may see of it again. The password is
// not in it.
type LineInfo struct {
	Address   string `json:"address"`
	Server    string `json:"server"`
	Port      int    `json:"port"`
	User      string `json:"user"`
	Login     string `json:"login,omitempty"`
	Transport string `json:"transport"`
	Incoming  bool   `json:"incoming"`
}

// LineAccount is a line as it is stored with its account. A provider needs the
// password itself, so there is no hash of it that would do.
type LineAccount struct {
	Account  string `json:"account"`
	Password string `json:"password,omitempty"`
}

// maxLine bounds what somebody may write for an account.
const maxLine = 1000

// trunk is the open line of one account. What changes in it is under Hub.mu.
type trunk struct {
	hub           *Hub
	number        string
	line          Line
	info          LineInfo
	state, detail string
}

func (t *trunk) describe() map[string]any {
	m := map[string]any{"state": t.state, "account": t.info, "address": t.info.Address}
	if t.detail != "" {
		m["detail"] = t.detail
	}
	return m
}

// reachable reports whether any device of an account can be woken.
func (h *Hub) reachable(a Account) bool {
	return slices.ContainsFunc(a.Devices, func(d Device) bool { return h.cfg.Notifier.Reachable(d.ID) })
}

// OpenLines opens the lines of everybody who can be woken, after a start.
func (h *Hub) OpenLines() {
	for _, a := range h.accounts.Snapshot() {
		if a.Line != nil && h.reachable(a) {
			h.mu.Lock()
			h.openLine(a)
			h.mu.Unlock()
		}
	}
}

// openLine opens the line of an account that has one, unless it is open. The
// caller holds mu.
func (h *Hub) openLine(a Account) *trunk {
	if t := h.trunks[a.Number]; t != nil {
		return t
	}
	if a.Line == nil || h.cfg.Lines == nil || h.stopped {
		return nil
	}
	info, err := h.cfg.Lines.Check(a.Line.Account, a.Line.Password)
	t := &trunk{hub: h, number: a.Number, info: info, state: LineRegistering}
	if !info.Incoming {
		t.state = LineOutbound
	}
	if err == nil {
		t.line, err = h.cfg.Lines.Open(a.Line.Account, a.Line.Password, t)
	}
	if err != nil {
		// It was good when it was stored, so it is this server that has changed.
		t.state, t.detail = LineFailed, err.Error()
	}
	h.trunks[a.Number] = t
	return t
}

// closeLine ends what goes on over a line and then the line. The caller holds
// mu.
func (h *Hub) closeLine(number string) {
	t := h.trunks[number]
	if t == nil {
		return
	}
	delete(h.trunks, number)
	if c := h.calls[number]; c != nil && c.out != nil {
		h.end(c, "hangup")
	}
	if t.line != nil {
		t.line.Close()
	}
}

// lineLeft closes the line of somebody who has gone, if they do not come back
// and cannot be woken. Somebody calling it would hear ringing that nobody can
// answer.
func (h *Hub) lineLeft() {
	time.AfterFunc(h.cfg.ReturnWithin+time.Second, h.CloseIdleLines)
}

// CloseIdleLines closes the lines of everybody who is not here and cannot be
// woken. It is for when a device can no longer be notified.
func (h *Hub) CloseIdleLines() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for number := range h.trunks {
		a, _ := h.accounts.Get(number)
		if h.sessions[number] == nil && h.calls[number] == nil && !h.reachable(a) {
			h.closeLine(number)
		}
	}
}

func (h *Hub) setLine(s *session, m *request) {
	if h.cfg.Lines == nil {
		s.answer(m.ID, nil, errNoLine)
		return
	}
	if len(m.Account) > maxLine || len(m.Password) > maxLine {
		s.answer(m.ID, nil, errInvalid)
		return
	}
	if !h.lineSets.Allow(s.number) {
		s.answer(m.ID, nil, errLimit)
		return
	}
	info, err := h.cfg.Lines.Check(m.Account, m.Password)
	if err != nil {
		s.answer(m.ID, nil, newError("line", err.Error()))
		return
	}
	h.changeLine(s, m.ID, &LineAccount{Account: m.Account, Password: m.Password}, map[string]any{"address": info.Address})
}

func (h *Hub) removeLine(s *session, m *request) { h.changeLine(s, m.ID, nil, nil) }

// changeLine stores a line, or that there is none, and has it take effect.
func (h *Hub) changeLine(s *session, id int64, line *LineAccount, reply map[string]any) {
	h.entering.Lock()
	defer h.entering.Unlock()
	if !h.present(s) {
		s.answer(id, nil, errReplaced)
		return
	}
	if err := h.accounts.SetLine(s.number, line); err != nil {
		s.answer(id, nil, err)
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closeLine(s.number)
	s.answer(id, reply, nil)
	if a, ok := h.accounts.Get(s.number); ok && h.here(s) {
		if t := h.openLine(a); t != nil {
			t.tell()
		} else {
			h.others(s, map[string]any{"type": "line"})
		}
	}
}

// tell is the line as its owner sees it. The caller holds hub.mu.
func (t *trunk) tell() {
	m := t.describe()
	m["type"] = "line"
	t.hub.tell(t.number, m)
}

// validOutside reports something a telephone could dial: digits, the two other
// keys, and a plus in front.
func validOutside(s string) bool {
	s = strings.TrimPrefix(s, "+")
	return len(s) >= 1 && len(s) <= 32 && strings.Trim(s, "0123456789*#") == ""
}

// startOutside dials over the line of the caller.
func (h *Hub) startOutside(s *session, m *request) {
	if !validOutside(m.To) {
		s.answer(m.ID, nil, errInvalid)
		return
	}
	if !h.dials.Allow(s.number) {
		s.answer(m.ID, nil, errLimit)
		return
	}
	id, err := newCallID()
	if err != nil {
		s.answer(m.ID, nil, err)
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	t := h.trunks[s.number]
	switch {
	case !h.here(s):
		s.answer(m.ID, nil, errReplaced)
	case t == nil || t.line == nil || t.state != LineRegistered && t.state != LineOutbound:
		s.answer(m.ID, nil, errNoLine)
	case h.calls[s.number] != nil:
		s.answer(m.ID, nil, errBusy)
	default:
		// No timer. How long it rings is up to the provider, which gives up on
		// it long before a person would have to.
		c := &call{id: id, caller: s.number, on: map[string]string{s.number: s.device}, away: map[string]*time.Timer{}, far: m.To, codec: "opus"}
		h.calls[s.number] = c
		s.answer(m.ID, map[string]any{"call": c.id}, nil)
		s.send(state(c, "ringing", ""))
		c.out = t.line.Dial(m.To)
	}
}

func newCallID() (string, error) {
	id := make([]byte, 8)
	if _, err := rand.Read(id); err != nil {
		return "", err
	}
	return hex.EncodeToString(id), nil
}

func (h *Hub) digits(s *session, m *request) {
	if len(m.Digits) == 0 || len(m.Digits) > 32 || strings.Trim(m.Digits, "0123456789*#ABCD") != "" {
		s.answer(m.ID, nil, errInvalid)
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.mine(s, m.Call)
	if c == nil || !c.up || c.out == nil {
		s.answer(m.ID, nil, errNoCall)
		return
	}
	c.out.Digits(m.Digits)
	s.answer(m.ID, nil, nil)
}

// --------------------------------------------------- what the line says ----

// LineState implements LineOwner.
func (t *trunk) LineState(now, detail string) {
	h := t.hub
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.trunks[t.number] != t || now == t.state && detail == t.detail {
		return
	}
	if now == LineRegistering {
		return // it does so every few minutes, and the last outcome says more
	}
	t.state, t.detail = now, printable(detail)
	t.tell()
}

// LineIncoming implements LineOwner.
func (t *trunk) LineIncoming(out Outside, from, name, codec string) {
	id, err := newCallID()
	if err != nil {
		out.Hangup("failed")
		return
	}
	if t.ring(&call{
		id: id, callee: t.number, on: map[string]string{}, away: map[string]*time.Timer{},
		// Whatever the telephone network says. It can look like somebody here
		// by accident or on purpose, which is why a client is told about via.
		far: printable(from), farName: printable(name), out: out, codec: codec,
	}) {
		a, _ := t.hub.accounts.Get(t.number)
		for _, d := range a.Devices {
			t.hub.cfg.Notifier.Ring(d.ID, id, printable(name), printable(from), "Outside line")
		}
	}
}

func (t *trunk) ring(c *call) bool {
	h := t.hub
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.trunks[t.number] != t {
		c.out.Hangup("failed")
		return false
	}
	if h.calls[t.number] != nil {
		c.out.Hangup("busy")
		return false
	}
	c.ring = h.ringing(c)
	h.calls[t.number] = c
	h.tell(t.number, h.incoming(c))
	return true
}

// about finds the call that an event is about, if it is still there. The caller
// holds hub.mu.
func (t *trunk) about(out Outside) *call {
	if c := t.hub.calls[t.number]; c != nil && c.out != nil && c.out == out {
		return c
	}
	return nil
}

// LineEarly implements LineOwner.
func (t *trunk) LineEarly(out Outside, codec string) {
	t.hub.mu.Lock()
	defer t.hub.mu.Unlock()
	if c := t.about(out); c != nil && !c.up {
		c.early, c.codec = true, codec
		t.hub.ringingAt(c)
	}
}

// LineUp implements LineOwner.
func (t *trunk) LineUp(out Outside, codec string) {
	t.hub.mu.Lock()
	defer t.hub.mu.Unlock()
	if c := t.about(out); c != nil && !c.up {
		c.up, c.codec = true, codec
		t.hub.connected(c, t.number)
	}
}

// LineEnded implements LineOwner.
func (t *trunk) LineEnded(out Outside, reason, detail string) {
	t.hub.mu.Lock()
	defer t.hub.mu.Unlock()
	if c := t.about(out); c != nil {
		c.detail = printable(detail)
		t.hub.end(c, reason)
	}
}

// LineAudio implements LineOwner.
func (t *trunk) LineAudio(out Outside, frame []byte) {
	if len(frame) > maxFrame {
		return
	}
	t.hub.mu.Lock()
	var to *session
	if c := t.about(out); c != nil && (c.up || c.early) {
		to = t.hub.sessions[t.number][c.on[t.number]]
	}
	t.hub.mu.Unlock()
	if to != nil {
		to.sendAudio(frame)
	}
}

// printable makes something from outside fit to show: short, and with nothing
// in it that cannot be seen.
func printable(s string) string {
	s = strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, s)
	if r := []rune(s); len(r) > 100 {
		s = string(r[:100])
	}
	return strings.TrimSpace(s)
}

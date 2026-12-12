package core

import (
	"crypto/rand"
	"encoding/hex"
	"time"
)

const (
	// frameOpus is the first byte of an Opus frame, and frameHeader what comes
	// before the audio: that byte and a sequence number.
	frameOpus   = 1
	frameHeader = 5
	// maxFrame is far above what speech needs and below what would let a call
	// be used to move something else quickly.
	maxFrame = 1500
)

// call is one conversation, from the moment it is dialled. It knows numbers
// rather than connections, which is what lets a connection come and go under
// it. Everything in it is covered by Hub.mu.
type call struct {
	id             string
	caller, callee string
	up             bool
	over           bool
	// ghost is a call the callee knows nothing about, because they are busy or
	// have blocked the caller. Only the caller is ever told about it.
	ghost bool
	ring  *time.Timer
	away  map[string]*time.Timer // by number, for a connection that was lost
}

func (c *call) other(number string) string {
	if number == c.caller {
		return c.callee
	}
	return c.caller
}

func state(c *call, what, reason string) map[string]any {
	m := map[string]any{"type": "call-state", "call": c.id, "state": what}
	if reason != "" {
		m["reason"] = reason
	}
	return m
}

// connected tells a number that the call is up, and with whom. The caller holds
// mu.
func (h *Hub) connected(c *call, number string) {
	m := state(c, "up", "")
	m["codec"] = "opus"
	a, _ := h.accounts.Get(c.other(number))
	m["name"] = a.Name
	h.tell(number, m)
}

// tell sends to a number, if it is here. The caller holds mu.
func (h *Hub) tell(number string, v any) {
	if s := h.sessions[number]; s != nil {
		s.send(v)
	}
}

func (h *Hub) startCall(s *session, m *request) {
	if m.Via == "line" {
		s.answer(m.ID, nil, errNoLine)
		return
	}
	if m.Via != "" || !validNumber(m.To) || m.To == s.number {
		s.answer(m.ID, nil, errInvalid)
		return
	}
	if !h.dials.Allow(s.number) || !h.unknown.Allow(s.number) {
		s.answer(m.ID, nil, errLimit)
		return
	}
	callee, ok := h.accounts.Get(m.To)
	if !ok {
		s.answer(m.ID, nil, errNumber)
		return
	}
	h.unknown.Refund(s.number)

	id := make([]byte, 8)
	if _, err := rand.Read(id); err != nil {
		s.answer(m.ID, nil, err)
		return
	}
	c := &call{
		id: hex.EncodeToString(id), caller: s.number, callee: callee.Number,
		away: map[string]*time.Timer{},
	}
	if h.place(s, m.ID, c) {
		// Also when they are connected: a phone that is asleep in a pocket
		// often still is, and cannot ring by itself.
		me, _ := h.accounts.Get(s.number)
		h.cfg.Notifier.Ring(callee.Device, me.Name, me.Number, "")
	}
}

// place puts a call through, and reports whether the callee is to be woken.
func (h *Hub) place(s *session, id int64, c *call) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case h.sessions[c.caller] != s:
		s.answer(id, nil, errElsewhere)
		return false
	case h.calls[c.caller] != nil:
		s.answer(id, nil, errBusy)
		return false
	}
	h.calls[c.caller] = c
	s.answer(id, map[string]any{"call": c.id}, nil)

	blocked := h.accounts.HasBlocked(c.callee, c.caller)
	if !blocked && h.calls[c.callee] != nil {
		c.ghost = true
		h.end(c, "busy")
		return false
	}
	s.send(state(c, "ringing", ""))
	c.ring = time.AfterFunc(h.cfg.RingFor, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if !c.up {
			h.end(c, "no-answer")
		}
	})
	if blocked {
		c.ghost = true
		return false
	}
	h.calls[c.callee] = c
	h.tell(c.callee, h.incoming(c))
	return true
}

// incoming is a call as it is announced to the callee.
func (h *Hub) incoming(c *call) map[string]any {
	a, _ := h.accounts.Get(c.caller)
	return map[string]any{"type": "incoming", "call": c.id, "from": c.caller, "name": a.Name}
}

// describe is a call as a client that comes back to it needs to know it.
func (h *Hub) describe(c *call, number string) map[string]any {
	now := "ringing"
	if c.up {
		now = "up"
	}
	a, _ := h.accounts.Get(c.other(number))
	m := map[string]any{"call": c.id, "state": now, "number": c.other(number), "incoming": number == c.callee}
	if c.up {
		// Only somebody who answered has said who they are. Before that the
		// name of a number would be there for anybody who dials it.
		m["name"] = a.Name
	}
	return m
}

func (h *Hub) answerCall(s *session, m *request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.mine(s, m.Call)
	if c == nil || c.up || c.callee != s.number {
		s.answer(m.ID, nil, errNoCall)
		return
	}
	c.up = true
	c.ring.Stop()
	s.answer(m.ID, nil, nil)
	h.connected(c, c.caller)
	h.connected(c, c.callee)
}

func (h *Hub) hangUp(s *session, m *request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.mine(s, m.Call)
	if c == nil {
		s.answer(m.ID, nil, errNoCall)
		return
	}
	s.answer(m.ID, nil, nil)
	if c.callee == s.number && !c.up {
		h.end(c, "declined")
		return
	}
	h.end(c, "hangup")
}

// mine is the call this session is on, if it is the one it is talking about.
// A client may be a moment behind, and must not hang up the next call.
func (h *Hub) mine(s *session, id string) *call {
	c := h.calls[s.number]
	if c == nil || c.id != id || h.sessions[s.number] != s {
		return nil
	}
	return c
}

// end is the one way for a call to be over. The caller holds mu.
func (h *Hub) end(c *call, reason string) {
	if c == nil || c.over {
		return
	}
	c.over = true
	if c.ring != nil {
		c.ring.Stop()
	}
	for _, t := range c.away {
		t.Stop()
	}
	numbers := []string{c.caller, c.callee}
	if c.ghost {
		numbers = numbers[:1]
	}
	for _, n := range numbers {
		if h.calls[n] == c {
			delete(h.calls, n)
		}
		h.tell(n, state(c, "ended", reason))
	}
}

// lost is a connection going away under a call. The caller holds mu.
func (h *Hub) lost(c *call, number string) {
	if !c.up && c.callee == number {
		return // it goes on ringing, for whoever comes
	}
	var t *time.Timer
	t = time.AfterFunc(h.cfg.ReturnWithin, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		// A timer that was already on its way when it was stopped is not the
		// one in the map any more.
		if c.away[number] == t {
			h.end(c, "failed")
		}
	})
	c.away[number] = t
}

// returned is it coming back in time. The caller holds mu.
func (h *Hub) returned(c *call, number string) {
	if t := c.away[number]; t != nil {
		t.Stop()
		delete(c.away, number)
	}
	if c.up {
		h.connected(c, c.other(number))
	}
}

// relay passes audio to the other side. What is in it is between the clients.
func (h *Hub) relay(s *session, frame []byte) {
	if len(frame) <= frameHeader || len(frame) > maxFrame || frame[0] != frameOpus {
		return
	}
	h.mu.Lock()
	var to *session
	if c := h.calls[s.number]; c != nil && c.up && h.sessions[s.number] == s {
		to = h.sessions[c.other(s.number)]
	}
	h.mu.Unlock()
	if to != nil {
		to.sendAudio(frame)
	}
}

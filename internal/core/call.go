package core

import "time"

const (
	// frameOpus is the first byte of an Opus frame, and frameHeader what comes
	// before the audio: that byte and a sequence number.
	frameOpus   = 1
	frameHeader = 5
	// frameAsk and frameReply measure the delay of a call. They are a header
	// and nothing else, and wait in line with the audio, because that is the
	// wait they are there to measure.
	frameAsk   = 4
	frameReply = 5
	// maxFrame is far above what speech needs and below what would let a call
	// be used to move something else quickly.
	maxFrame = 1500
)

// call is one conversation, from the moment it is dialled. It knows accounts
// and devices rather than connections, which is what lets a connection come and
// go under it. Everything in it is covered by Hub.mu.
//
// An outside call has one account, as the caller or as the callee. The other one
// is empty and out is there instead.
type call struct {
	id             string
	caller, callee string
	// on is the device each of them is on. For the callee there is none until
	// somebody answers, and it rings on all of them.
	on map[string]string
	// muted is who has said that nothing is to be heard of them.
	muted map[string]bool
	up    bool
	over  bool
	// ghost is a call the callee knows nothing about, because they are busy or
	// have blocked the caller. Only the caller is ever told about it.
	ghost bool
	ring  *time.Timer
	away  map[string]*time.Timer // by account, for a connection that was lost

	out          Outside
	far, farName string // who is at the other end of out
	codec        string
	early        bool   // there is sound already, though nobody has answered
	detail       string // why it failed, in the words of the provider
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
	if c.detail != "" {
		m["detail"] = c.detail
	}
	return m
}

// connected tells an account that the call is up, and with whom. The caller holds
// mu.
func (h *Hub) connected(c *call, number string) {
	if number == "" {
		return
	}
	m := state(c, "up", "")
	if c.far != "" || c.out != nil {
		m["codec"] = c.codec
	} else {
		m["codec"] = "opus"
		m["muted"] = c.muted[c.other(number)]
	}
	h.tellOn(c, number, m)
}

// ringingAt tells the caller of an outside call that there is something to hear
// before it is answered, and in what. The caller holds mu.
func (h *Hub) ringingAt(c *call) {
	m := state(c, "ringing", "")
	m["early"], m["codec"] = true, c.codec
	h.tellOn(c, c.caller, m)
}

// tell sends to every device of an account that is here. The caller holds mu.
func (h *Hub) tell(number string, v any) {
	for _, s := range h.sessions[number] {
		s.send(v)
	}
}

// tellOn sends to the device somebody is in a call on, or to all of them while
// it rings. The caller holds mu.
func (h *Hub) tellOn(c *call, number string, v any) {
	device := c.on[number]
	if device == "" {
		h.tell(number, v)
	} else if s := h.sessions[number][device]; s != nil {
		s.send(v)
	}
}

func (h *Hub) startCall(s *session, m *request) {
	if m.Via == "line" {
		h.startOutside(s, m)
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

	id, err := newCallID()
	if err != nil {
		s.answer(m.ID, nil, err)
		return
	}
	c := &call{
		id: id, caller: s.number, callee: callee.Number,
		on: map[string]string{s.number: s.device}, muted: map[string]bool{}, away: map[string]*time.Timer{},
	}
	username := h.accounts.Username(s.number)
	if h.place(s, m.ID, c) {
		// Also when they are connected: a phone that is asleep in a pocket
		// often still is, and cannot ring by itself.
		for _, d := range callee.Devices {
			h.cfg.Notifier.Ring(d.ID, id, username, "", "")
		}
	}
}

// place puts a call through, and reports whether the callee is to be woken.
func (h *Hub) place(s *session, id int64, c *call) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case !h.here(s):
		s.answer(id, nil, errReplaced)
		return false
	case h.occupied(c.caller):
		s.answer(id, nil, errBusy)
		return false
	}
	h.calls[c.caller] = c
	s.answer(id, map[string]any{"call": c.id}, nil)

	blocked := h.accounts.HasBlocked(c.callee, c.caller)
	if !blocked && h.occupied(c.callee) {
		c.ghost = true
		h.end(c, "busy")
		return false
	}
	s.send(state(c, "ringing", ""))
	c.ring = h.ringing(c)
	if blocked {
		c.ghost = true
		return false
	}
	h.calls[c.callee] = c
	h.tell(c.callee, h.incoming(c))
	return true
}

// ringing ends a call that nobody answers.
func (h *Hub) ringing(c *call) *time.Timer {
	return time.AfterFunc(h.cfg.RingFor, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if !c.up {
			h.end(c, "no-answer")
		}
	})
}

// incoming is a call as it is announced to the callee.
func (h *Hub) incoming(c *call) map[string]any {
	if c.out != nil {
		return map[string]any{"type": "incoming", "call": c.id, "from": c.far, "name": c.farName, "via": "line"}
	}
	return map[string]any{"type": "incoming", "call": c.id, "from": c.caller, "username": h.accounts.Username(c.caller)}
}

// describe is a call as a client that comes back to it needs to know it.
func (h *Hub) describe(c *call, number string) map[string]any {
	now := "ringing"
	if c.up {
		now = "up"
	}
	if c.out != nil {
		m := map[string]any{
			"call": c.id, "state": now, "number": c.far, "name": c.farName, "incoming": number == c.callee,
			"via": "line", "codec": c.codec,
		}
		if c.early {
			m["early"] = true
		}
		return m
	}
	other := c.other(number)
	return map[string]any{
		"call": c.id, "state": now, "number": other, "username": h.accounts.Username(other), "incoming": number == c.callee,
		"muted": c.muted[other],
	}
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
	c.on[s.number] = s.device
	c.ring.Stop()
	h.others(s, state(c, "ended", "elsewhere"))
	if c.out != nil {
		c.out.Answer()
	}
	s.answer(m.ID, nil, nil)
	h.connected(c, c.caller)
	h.connected(c, c.callee)
}

func (h *Hub) hangUp(s *session, m *request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.hangUpRoom(s, m) {
		return
	}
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

// mute is remembered, for when the other side loses its connection, and told to
// them. It is not answered. An outside line has nobody to tell.
func (h *Hub) mute(s *session, m *request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if r := h.joined[s.number]; r != nil {
		h.muteRoom(s, r, m)
		return
	}
	c := h.mine(s, m.Call)
	if c == nil || !c.up || c.out != nil || c.muted[s.number] == m.Muted {
		return
	}
	c.muted[s.number] = m.Muted
	// Whoever goes on and on would fill the queue of the other side.
	if h.mutes.Allow(s.number) {
		h.tellOn(c, c.other(s.number), map[string]any{"type": "mute", "call": c.id, "muted": m.Muted})
	}
}

// mine is the call this session is on or is rung for, if it is the one it is
// talking about.
// A client may be a moment behind, and must not hang up the next call.
func (h *Hub) mine(s *session, id string) *call {
	c := h.calls[s.number]
	if c == nil || c.id != id || !h.here(s) || c.on[s.number] != "" && c.on[s.number] != s.device {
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
	if c.out != nil {
		c.out.Hangup(reason)
	}
	numbers := []string{c.caller, c.callee}
	if c.ghost {
		numbers = numbers[:1]
	}
	for _, n := range numbers {
		if h.calls[n] == c {
			delete(h.calls, n)
		}
		h.tellOn(c, n, state(c, "ended", reason))
	}
}

// lost is the connection of the device that is in a call going away. The caller holds mu.
func (h *Hub) lost(c *call, number string) {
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
	if c.out != nil {
		c.out.Restarted()
	} else if c.up {
		h.connected(c, c.other(number))
	}
}

// relay passes audio to the other side. What is in it is between the clients.
func (h *Hub) relay(s *session, frame []byte) {
	if len(frame) < frameHeader || len(frame) > maxFrame {
		return
	}
	measuring := frame[0] == frameAsk || frame[0] == frameReply
	if measuring != (len(frame) == frameHeader) {
		return
	}
	h.mu.Lock()
	var to *session
	var out Outside
	others, slot := h.listeners(s)
	if c := h.calls[s.number]; c != nil && (c.up || c.early) && c.on[s.number] == s.device && h.here(s) {
		if out = c.out; out == nil {
			other := c.other(s.number)
			to = h.sessions[other][c.on[other]]
		}
	}
	h.mu.Unlock()
	if out != nil && !measuring {
		out.Audio(frame)
	}
	if to != nil && (measuring || frame[0] == frameOpus) {
		to.sendAudio(0, frame)
	}
	if len(others) > 0 && frame[0] == frameOpus {
		// The slot comes from here, so nobody can speak as somebody else.
		voice := append([]byte{frameVoice, slot}, frame[1:]...)
		for _, other := range others {
			other.sendAudio(slot, voice)
		}
	}
}

package core

// maxWatched bounds a contact list.
const maxWatched = 1000

// watch takes a new contact list.
func (h *Hub) watch(s *session, m *request) {
	next := map[string]bool{}
	for _, n := range m.Numbers {
		if !validNumber(n) {
			s.answer(m.ID, nil, errInvalid)
			return
		}
		if n != s.number {
			next[n] = true
		}
	}
	if len(next) > maxWatched {
		s.answer(m.ID, nil, errLimit)
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sessions[s.number] != s {
		return
	}
	was := s.watch
	s.watch = next
	s.answer(m.ID, nil, nil)
	for n := range was {
		if !next[n] {
			delete(s.shown, n) // it knows that it took them off
			h.refresh(n, s.number)
		}
	}
	for n := range next {
		h.refresh(s.number, n)
		h.refresh(n, s.number)
	}
}

// visible reports whether viewer may see that target is online. It takes both
// to have the other as a contact, or anybody could follow when every number on
// the server is awake. The caller holds mu.
func (h *Hub) visible(viewer, target string) bool {
	v, t := h.sessions[viewer], h.sessions[target]
	return v != nil && t != nil && v.watch[target] && t.watch[viewer] &&
		!h.accounts.HasBlocked(target, viewer)
}

// refresh tells viewer about target, if what it was told last no longer holds.
// The caller holds mu.
func (h *Hub) refresh(viewer, target string) {
	v := h.sessions[viewer]
	if v == nil {
		return
	}
	now := h.visible(viewer, target)
	if now == v.shown[target] {
		return
	}
	if now {
		v.shown[target] = true
	} else {
		delete(v.shown, target)
	}
	v.send(map[string]any{"type": "presence", "number": target, "online": now})
}

// blocked brings everything in line after number changed its mind about other.
func (h *Hub) blocked(number, other string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.refresh(other, number)
	if h.accounts.HasBlocked(number, other) {
		h.endFiles(number, other)
	}
	if h.sessions[number] != nil {
		h.ready(other, number)
	}
	c := h.calls[number]
	if c == nil || c.other(number) != other || !h.accounts.HasBlocked(number, other) {
		return
	}
	if c.callee == number && !c.up {
		// Declining would tell them. For the caller it goes on ringing.
		c.ghost = true
		delete(h.calls, number)
		h.tell(number, state(c, "ended", "declined"))
		return
	}
	h.end(c, "hangup")
}

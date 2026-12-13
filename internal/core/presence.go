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
	if !h.here(s) {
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
// to have the other as a contact, or anybody could follow when everybody on the
// server is awake. Contacts are kept on a device, so for the target one that is
// connected has to have them. The caller holds mu.
func (h *Hub) visible(viewer *session, target string) bool {
	if !viewer.watch[target] || h.accounts.HasBlocked(target, viewer.number) {
		return false
	}
	for _, t := range h.sessions[target] {
		if t.watch[viewer.number] {
			return true
		}
	}
	return false
}

// refresh tells the devices of viewer about target, if what they were told last
// no longer holds. The caller holds mu.
func (h *Hub) refresh(viewer, target string) {
	for _, v := range h.sessions[viewer] {
		now := h.visible(v, target)
		if now == v.shown[target] {
			continue
		}
		if now {
			v.shown[target] = true
		} else {
			delete(v.shown, target)
		}
		m := map[string]any{"type": "presence", "number": target, "online": now}
		if now {
			// It may have another one since this client last saw it. Only here,
			// because an answer to any list of numbers would give away who is
			// behind all of them.
			m["username"] = h.accounts.Username(target)
		}
		v.send(m)
	}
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
		for from := range h.waiting[number] {
			if from.number == other {
				h.ready(from, number)
			}
		}
	}
	h.blockedInRoom(number, other)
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

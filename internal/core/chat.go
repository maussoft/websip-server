package core

const (
	// maxText is how long a message may be, in bytes.
	maxText = 4000
	// maxWaiting is how many numbers somebody can have messages waiting for.
	maxWaiting = 1000
)

// message passes a message on, or says that it has to wait. It is not stored
// here, and nothing that is in it goes to the log.
func (h *Hub) message(s *session, m *request) {
	if !validNumber(m.To) || m.To == s.number || !validID(m.Msg) || m.Text == "" || len(m.Text) > maxText {
		s.answer(m.ID, nil, errInvalid)
		return
	}
	to, ok := h.allowed(s, m)
	if ok && h.pass(s, m.ID, m.To, m.Msg, map[string]any{"type": "message", "msg": m.Msg, "text": m.Text}) {
		h.notify(s.number, to.Number)
	}
}

// allowed finds who something is for, and answers if it is too much or there is
// no such number.
func (h *Hub) allowed(s *session, m *request) (to Account, ok bool) {
	if !h.messages.Allow(s.number) || !h.unknown.Allow(s.number) {
		s.answer(m.ID, nil, errLimit)
		return Account{}, false
	}
	to, ok = h.accounts.Get(m.To)
	if !ok {
		s.answer(m.ID, nil, errNumber)
		return Account{}, false
	}
	h.unknown.Refund(s.number)
	return to, true
}

// notify says to a device that is not connected that from has written. It must
// not be called with mu held.
func (h *Hub) notify(from, number string) {
	to, ok := h.accounts.Get(number)
	if ok && h.notices.Allow(from+" "+number) {
		a, _ := h.accounts.Get(from)
		h.cfg.Notifier.Message(to.Device, a.Name, from)
	}
}

// pass sends something on if the receiver is there, and reports whether they are
// to be notified instead. msg is the id it is confirmed with.
func (h *Hub) pass(s *session, id int64, number, msg string, what map[string]any) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sessions[s.number] != s {
		s.answer(id, nil, errElsewhere)
		return false
	}
	// To somebody who is blocked the other is offline, and that is all.
	blocked := h.accounts.HasBlocked(number, s.number)
	if to := h.sessions[number]; to != nil && !blocked {
		a, _ := h.accounts.Get(s.number)
		to.unconfirmed[s.number]++
		what["from"] = s.number
		if what["type"] == "message" {
			what["name"] = a.Name
		} else {
			what["who"] = a.Name // the name of a file is the file's
		}
		to.send(what)
		s.answer(id, nil, nil)
		return false
	}
	known := h.waiting[number][s.number]
	if !known {
		if h.waitingFrom(s.number) >= maxWaiting {
			s.answer(id, nil, errLimit)
			return false
		}
		h.remember(s.number, number)
	}
	s.answer(id, nil, nil)
	s.send(map[string]any{"type": "waiting", "to": number, "msg": msg})
	// Once for all that is waiting. They know that they have to look.
	return !known && !blocked
}

// received tells the sender that a message has arrived. Only the client that
// showed it can say so.
func (h *Hub) received(s *session, m *request) {
	if !validNumber(m.To) || !validID(m.Msg) {
		s.answer(m.ID, nil, errInvalid)
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	// Also to somebody who has blocked this number since, or their message
	// would go on waiting. If they are gone they will send it again.
	if h.sessions[s.number] == s {
		if s.unconfirmed[m.To]--; s.unconfirmed[m.To] <= 0 {
			delete(s.unconfirmed, m.To)
		}
		h.tell(m.To, map[string]any{"type": "received", "from": s.number, "msg": m.Msg})
	}
	s.answer(m.ID, nil, nil)
}

// typing is passed on and never answered, whatever is wrong with it.
func (h *Hub) typing(s *session, m *request) {
	if !validNumber(m.To) || !h.typings.Allow(s.number) {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sessions[s.number] == s && !h.accounts.HasBlocked(m.To, s.number) {
		h.tell(m.To, map[string]any{"type": "typing", "from": s.number})
	}
}

// forget is the sender having closed the chat with messages still waiting.
func (h *Hub) forget(s *session, m *request) {
	if !validNumber(m.To) {
		s.answer(m.ID, nil, errInvalid)
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sessions[s.number] == s {
		h.noLongerWaiting(s.number, m.To)
		if to := h.sessions[m.To]; to != nil {
			delete(to.unconfirmed, s.number)
		}
	}
	s.answer(m.ID, nil, nil)
}

// arrived tells everybody with something for number that it is here. The caller
// holds mu.
func (h *Hub) arrived(number string) {
	for from := range h.waiting[number] {
		h.ready(from, number)
	}
}

// ready tells from that its messages for number can be sent, if there are any
// and they would get through. What is remembered goes with that: from sends
// them again now, or when it logs in again if it is not here. The caller holds
// mu and knows that number is online.
func (h *Hub) ready(from, number string) {
	if !h.waiting[number][from] || h.accounts.HasBlocked(number, from) {
		return
	}
	h.noLongerWaiting(from, number)
	h.tell(from, map[string]any{"type": "ready", "number": number})
}

// undelivered is what was passed on to a session that is gone, and that it did
// not confirm. The senders still have it, so it is waiting again. The caller
// holds mu.
func (h *Hub) undelivered(s *session) (from []string) {
	for who := range s.unconfirmed {
		if !h.accounts.HasBlocked(s.number, who) {
			h.remember(who, s.number)
			from = append(from, who)
		}
	}
	clear(s.unconfirmed)
	return from
}

func (h *Hub) remember(from, number string) {
	if h.waiting[number] == nil {
		h.waiting[number] = map[string]bool{}
	}
	h.waiting[number][from] = true
}

func (h *Hub) noLongerWaiting(from, number string) {
	delete(h.waiting[number], from)
	if len(h.waiting[number]) == 0 {
		delete(h.waiting, number)
	}
}

// dropWaiting forgets all that from has waiting. The caller holds mu.
func (h *Hub) dropWaiting(from string) {
	for number := range h.waiting {
		h.noLongerWaiting(from, number)
	}
}

func (h *Hub) waitingFrom(from string) int {
	n := 0
	for _, who := range h.waiting {
		if who[from] {
			n++
		}
	}
	return n
}

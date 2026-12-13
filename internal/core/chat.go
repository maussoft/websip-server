package core

import "slices"

const (
	// maxText is how long a message may be, in bytes.
	maxText = 4000
	// maxWaiting is how many people a device can have messages waiting for.
	// maxUnconfirmed is how many that were passed on are kept track of.
	maxWaiting     = 1000
	maxUnconfirmed = 1000
)

// message passes a message on, or says that it has to wait. It is not stored
// here, and nothing that is in it goes to the log.
func (h *Hub) message(s *session, m *request) {
	if !validNumber(m.To) || m.To == s.number || !validID(m.Msg) || m.Text == "" || len(m.Text) > maxText {
		s.answer(m.ID, nil, errInvalid)
		return
	}
	if h.allowed(s, m) && h.pass(s, m.ID, m.To, m.Msg, map[string]any{"type": "message", "msg": m.Msg, "text": m.Text}) {
		h.notify(s.number, m.To)
	}
}

// allowed reports whether something can be sent, and answers if it is too much
// or is for nobody there is.
func (h *Hub) allowed(s *session, m *request) bool {
	if !h.messages.Allow(s.number) || !h.unknown.Allow(s.number) {
		s.answer(m.ID, nil, errLimit)
		return false
	}
	if _, ok := h.accounts.Get(m.To); !ok {
		s.answer(m.ID, nil, errNumber)
		return false
	}
	h.unknown.Refund(s.number)
	return true
}

// notify says to the devices of somebody who has none connected that from has
// written. It must not be called with mu held.
func (h *Hub) notify(from, number string) {
	to, ok := h.accounts.Get(number)
	username := h.accounts.Username(from)
	if ok && username != "" && h.notices.Allow(from+" "+number) {
		for _, d := range to.Devices {
			h.cfg.Notifier.Message(d.ID, from, username)
		}
	}
}

// pass sends something on to every device of the receiver that is there, and
// reports whether they are to be notified instead. msg is the id it is confirmed
// with. The other devices of the sender get a copy of a message.
func (h *Hub) pass(s *session, id int64, number, msg string, what map[string]any) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.here(s) {
		s.answer(id, nil, errReplaced)
		return false
	}
	me := place{s.number, s.device}
	blocked := h.accounts.HasBlocked(number, s.number)
	if (h.sessions[number] == nil || blocked) && !h.waiting[number][me] && h.waitingFrom(me) >= maxWaiting {
		s.answer(id, nil, errLimit)
		return false
	}
	if what["type"] == "message" {
		h.others(s, map[string]any{"type": "sent", "to": number, "username": h.accounts.Username(number), "msg": msg, "text": what["text"]})
	}
	s.answer(id, nil, nil)
	what["from"], what["username"] = s.number, h.accounts.Username(s.number)
	return h.deliver(s, number, msg, what)
}

// deliver hands something to one person, or remembers that it is waiting, and
// reports whether they are to be notified of it. The caller holds mu.
func (h *Hub) deliver(s *session, number, msg string, what map[string]any) bool {
	// To somebody who is blocked the other is offline, and that is all.
	blocked := h.accounts.HasBlocked(number, s.number)
	me := place{s.number, s.device}
	if h.sessions[number] != nil && !blocked {
		for _, to := range h.sessions[number] {
			if len(to.unconfirmed) < maxUnconfirmed {
				to.unconfirmed[passed{s.number, msg}] = s.device
			}
			to.send(what)
		}
		return false
	}
	known := h.waiting[number][me]
	if !known {
		h.remember(me, number)
	}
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
	// Also to somebody who was blocked since, or their message would go on
	// waiting. If they are gone they will send it again. One device that has it
	// is enough.
	if h.here(s) {
		for _, device := range h.sessions[s.number] {
			delete(device.unconfirmed, passed{m.To, m.Msg})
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
	if h.here(s) && !h.accounts.HasBlocked(m.To, s.number) {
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
	if h.here(s) {
		h.noLongerWaiting(place{s.number, s.device}, m.To)
		for _, to := range h.sessions[m.To] {
			for p, device := range to.unconfirmed {
				if p.from == s.number && device == s.device {
					delete(to.unconfirmed, p)
				}
			}
		}
	}
	s.answer(m.ID, nil, nil)
}

// arrived tells every device with something for number that it is here. The caller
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
func (h *Hub) ready(from place, number string) {
	if !h.waiting[number][from] || h.accounts.HasBlocked(number, from.number) {
		return
	}
	h.noLongerWaiting(from, number)
	if s := h.sessions[from.number][from.device]; s != nil {
		s.send(map[string]any{"type": "ready", "number": number})
	}
}

// undelivered is what was passed on to a session that is gone, and that it did
// not confirm. The senders still have it, so it is waiting again. The caller
// holds mu.
func (h *Hub) undelivered(s *session) (from []string) {
	for p, device := range s.unconfirmed {
		if !h.accounts.HasBlocked(s.number, p.from) {
			h.remember(place{p.from, device}, s.number)
			if !slices.Contains(from, p.from) {
				from = append(from, p.from)
			}
		}
	}
	clear(s.unconfirmed)
	return from
}

func (h *Hub) remember(from place, number string) {
	if h.waiting[number] == nil {
		h.waiting[number] = map[place]bool{}
	}
	h.waiting[number][from] = true
}

func (h *Hub) noLongerWaiting(from place, number string) {
	delete(h.waiting[number], from)
	if len(h.waiting[number]) == 0 {
		delete(h.waiting, number)
	}
}

// dropWaiting forgets all that from has waiting. The caller holds mu.
func (h *Hub) dropWaiting(from place) {
	for number := range h.waiting {
		h.noLongerWaiting(from, number)
	}
}

func (h *Hub) waitingFrom(from place) int {
	n := 0
	for _, who := range h.waiting {
		if who[from] {
			n++
		}
	}
	return n
}

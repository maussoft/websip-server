package core

import (
	"slices"
	"time"
)

// frameVoice is the first byte of audio in a group call on its way to a client,
// and voiceHeader what comes before the audio: that byte, who is talking, and
// their sequence number.
const (
	frameVoice  = 6
	voiceHeader = 6
)

// room is a call in a group. It is there from the moment somebody starts it until
// one person is left and it rings for nobody. Everything in it is covered by
// Hub.mu.
type room struct {
	id    string
	from  string // who started it
	group *Group // the newest list that was seen
	// invited is who has to do with the call: those on the list who have not left
	// the group, and who have not blocked whoever started it.
	invited map[string]bool
	seats   map[string]*seat // who is in it
	ringing map[string]bool
	// ghosts is who blocked the caller. To the others it rings for them, or they
	// would know.
	ghosts map[string]bool
	ring   *time.Timer
	next   byte      // the slot to try first
	since  time.Time // when the second one came in
	over   bool
	failed bool // the last one who went had lost their connection
}

// seat is somebody in a room, on one of their devices.
type seat struct {
	device string
	slot   byte
	muted  bool
	away   *time.Timer // for a connection that was lost
}

// occupied reports whether somebody is in a call or is rung for one, of either
// kind. The caller holds mu.
func (h *Hub) occupied(number string) bool { return h.calls[number] != nil || h.joined[number] != nil }

// slot gives out a number for a voice. One that was in use is not used again soon,
// so that audio that comes late is not taken for somebody else.
func (r *room) slot() byte {
	for {
		slot := r.next
		r.next++
		if !slices.ContainsFunc(r.people(), func(n string) bool { return r.seats[n].slot == slot }) {
			return slot
		}
	}
}

// people is who is in it, in the order of the list.
func (r *room) people() []string {
	return slices.DeleteFunc(slices.Clone(r.group.Members), func(n string) bool { return r.seats[n] == nil })
}

// startRoom starts a call in a group, or joins the one that is there already.
func (h *Hub) startRoom(s *session, m *request) {
	if len(m.Numbers) == 0 || len(m.Numbers) > maxMembers || !distinct(m.Numbers) || slices.Contains(m.Numbers, s.number) {
		s.answer(m.ID, nil, errInvalid)
		return
	}
	if !h.vouched(s, m) {
		return
	}
	for _, n := range m.Numbers {
		if !slices.Contains(m.Group.Members, n) {
			s.answer(m.ID, nil, errInvalid)
			return
		}
	}
	id, err := newCallID()
	if err != nil {
		s.answer(m.ID, nil, err)
		return
	}
	username := h.accounts.Username(s.number)
	for _, n := range h.placeRoom(s, m, id) {
		if a, ok := h.accounts.Get(n); ok {
			for _, d := range a.Devices {
				h.cfg.Notifier.Ring(d.ID, id, username, "", "")
			}
		}
	}
}

// placeRoom returns who is to be woken.
func (h *Hub) placeRoom(s *session, m *request, id string) (ring []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.here(s) {
		s.answer(m.ID, nil, errReplaced)
		return nil
	}
	h.relist(m.Group)
	r := h.rooms[m.Group.ID]
	// Two people can do this at once, and then it rings for the second one.
	if h.occupied(s.number) && (r == nil || !r.ringing[s.number]) {
		s.answer(m.ID, nil, errBusy)
		return nil
	}
	if r != nil {
		if !slices.Contains(r.group.Members, s.number) {
			s.answer(m.ID, nil, errNoCall)
			return nil
		}
		h.sit(r, s, m.ID)
		return nil
	}
	// Each person it rings for counts as a call.
	for range m.Numbers {
		if !h.dials.Allow(s.number) {
			s.answer(m.ID, nil, errLimit)
			return nil
		}
	}
	r = &room{id: id, from: s.number, group: m.Group, invited: map[string]bool{}, seats: map[string]*seat{}, ringing: map[string]bool{}, ghosts: map[string]bool{}}
	for _, n := range m.Numbers {
		if _, ok := h.accounts.Get(n); !ok {
			continue
		}
		if h.accounts.HasBlocked(n, s.number) {
			r.ghosts[n] = true
			continue
		}
		r.invited[n] = true
		// Somebody in another call sees that there is one, and can come after it.
		if !h.occupied(n) {
			r.ringing[n] = true
			h.joined[n] = r
			ring = append(ring, n)
		}
	}
	h.rooms[r.group.ID] = r
	r.ring = time.AfterFunc(h.cfg.RingFor, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if r.over || len(r.ringing)+len(r.ghosts) == 0 {
			return
		}
		clear(r.ghosts)
		for n := range r.ringing {
			h.stopRinging(r, n)
		}
		h.roomChanged(r)
	})
	h.sit(r, s, m.ID)
	return ring
}

// sit puts somebody in a room and answers them. The caller holds mu, and knows
// that they are in no other call.
func (h *Hub) sit(r *room, s *session, id int64) {
	delete(r.ringing, s.number)
	r.invited[s.number] = true
	slot := r.slot()
	r.seats[s.number] = &seat{device: s.device, slot: slot}
	h.joined[s.number] = r
	if len(r.seats) == 2 && r.since.IsZero() {
		r.since = time.Now()
	}
	s.answer(id, map[string]any{"call": r.id, "slot": slot}, nil)
	h.roomChanged(r)
}

// join is somebody coming into a call, whether it rings for them or not.
func (h *Hub) join(s *session, m *request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := h.room(m.Call)
	if r == nil || !h.here(s) || !r.invited[s.number] || !slices.Contains(r.group.Members, s.number) {
		s.answer(m.ID, nil, errNoCall)
		return
	}
	if h.calls[s.number] != nil || h.joined[s.number] != nil && !r.ringing[s.number] {
		s.answer(m.ID, nil, errBusy)
		return
	}
	h.sit(r, s, m.ID)
}

func (h *Hub) room(id string) *room {
	for _, r := range h.rooms {
		if r.id == id {
			return r
		}
	}
	return nil
}

// hangUpRoom is somebody who leaves the call or does not want it. It reports
// whether the call is one in a group. The caller holds mu.
func (h *Hub) hangUpRoom(s *session, m *request) bool {
	r := h.room(m.Call)
	if r == nil {
		return false
	}
	in := r.seats[s.number]
	if !h.here(s) || h.joined[s.number] != r || in != nil && in.device != s.device {
		s.answer(m.ID, nil, errNoCall)
		return true
	}
	s.answer(m.ID, nil, nil)
	r.failed = false
	h.stand(r, s.number)
	h.roomChanged(r)
	return true
}

// stand takes somebody out of a room, or stops it ringing for them. The caller
// holds mu and calls roomChanged.
func (h *Hub) stand(r *room, number string) {
	h.stopRinging(r, number)
	delete(r.ghosts, number)
	if in := r.seats[number]; in != nil {
		if in.away != nil {
			in.away.Stop()
		}
		delete(r.seats, number)
		delete(h.joined, number)
	}
}

func (h *Hub) stopRinging(r *room, number string) {
	if r.ringing[number] {
		delete(r.ringing, number)
		delete(h.joined, number)
	}
}

// removeFromRoom is for somebody who has nothing to do with the group any more.
// The caller holds mu and calls roomChanged.
func (h *Hub) removeFromRoom(r *room, number string) {
	h.stand(r, number)
	if r.invited[number] {
		delete(r.invited, number)
		h.tell(number, map[string]any{"type": "group-call", "call": r.id, "group": map[string]any{"id": r.group.ID}, "over": true, "reason": "removed"})
	}
}

// blockedInRoom stops a call ringing for somebody who has just blocked whoever
// started it. The caller holds mu.
func (h *Hub) blockedInRoom(number, other string) {
	r := h.joined[number]
	if r == nil || r.from != other || !r.ringing[number] || !h.accounts.HasBlocked(number, other) {
		return
	}
	h.stopRinging(r, number)
	delete(r.invited, number)
	r.ghosts[number] = true
	h.tell(number, map[string]any{"type": "group-call", "call": r.id, "group": map[string]any{"id": r.group.ID}, "over": true, "reason": "declined"})
}

// relist takes a newer list into the call that is going on in its group. The
// caller holds mu and has seen that the list is a real one.
func (h *Hub) relist(g *Group) {
	if g == nil {
		return
	}
	r := h.rooms[g.ID]
	if r == nil || g.Version <= r.group.Version || g.Owner != r.group.Owner {
		return
	}
	was := r.group.Members
	for _, n := range was {
		if !slices.Contains(g.Members, n) {
			h.removeFromRoom(r, n)
		}
	}
	for _, n := range g.Members {
		if !slices.Contains(was, n) && !h.accounts.HasBlocked(n, r.from) {
			r.invited[n] = true
		}
	}
	r.group = g
	h.roomChanged(r)
}

// roomChanged ends a call that has nobody left to talk to, and tells everybody
// who has to do with it how it is now. The caller holds mu.
func (h *Hub) roomChanged(r *room) {
	if r.over {
		return
	}
	if len(r.seats) == 0 || len(r.seats) == 1 && len(r.ringing)+len(r.ghosts) == 0 {
		r.over = true
		r.ring.Stop()
		delete(h.rooms, r.group.ID)
		reason := "hangup"
		if r.since.IsZero() && len(r.seats) == 1 {
			reason = "no-answer"
		} else if r.failed {
			reason = "failed"
		}
		for n := range r.invited {
			h.stand(r, n)
			h.tell(n, map[string]any{"type": "group-call", "call": r.id, "group": map[string]any{"id": r.group.ID}, "over": true, "reason": reason})
		}
		return
	}
	m := h.describeRoom(r)
	for n := range r.invited {
		h.tell(n, m)
	}
}

// describeRoom is a call as its group is told of it. It has all of the list,
// because this may be the first that somebody hears of the group.
func (h *Hub) describeRoom(r *room) map[string]any {
	people := []map[string]any{}
	for _, n := range r.people() {
		people = append(people, map[string]any{"number": n, "slot": r.seats[n].slot, "muted": r.seats[n].muted})
	}
	ringing := []string{}
	for _, n := range r.group.Members {
		if r.ringing[n] || r.ghosts[n] {
			ringing = append(ringing, n)
		}
	}
	m := map[string]any{"type": "group-call", "call": r.id, "from": r.from, "username": h.accounts.Username(r.from),
		"group": r.group, "usernames": h.usernames(r.group), "people": people, "ringing": ringing}
	if !r.since.IsZero() {
		m["seconds"] = int(time.Since(r.since).Seconds())
	}
	return m
}

// roomLost is the connection of somebody in a room going away. The caller holds mu.
func (h *Hub) roomLost(r *room, number string) {
	in := r.seats[number]
	var t *time.Timer
	t = time.AfterFunc(h.cfg.ReturnWithin, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if r.seats[number] == in && in.away == t {
			r.failed = true
			h.stand(r, number)
			h.roomChanged(r)
		}
	})
	in.away = t
}

// enterRooms tells a device that has just logged in of the calls in its groups,
// and gives it back its place in one. Whoever was reloaded numbers its audio from
// the start again, and gets another slot so that nobody mixes the two up. The
// caller holds mu.
func (h *Hub) enterRooms(s *session) {
	for _, r := range h.rooms {
		if !r.invited[s.number] {
			continue
		}
		if in := r.seats[s.number]; in != nil && in.device == s.device {
			if in.away != nil {
				in.away.Stop()
				in.away = nil
			}
			in.slot = r.slot()
			h.roomChanged(r)
		} else {
			s.send(h.describeRoom(r))
		}
	}
}

// leaveRooms is for an account that is no more. The caller holds mu.
func (h *Hub) leaveRooms(number string) {
	for _, r := range h.rooms {
		if r.invited[number] {
			h.stand(r, number)
			delete(r.invited, number)
			h.roomChanged(r)
		}
	}
}

// muteRoom remembers who is muted, for those who come in later. The caller holds
// mu.
func (h *Hub) muteRoom(s *session, r *room, m *request) {
	in := r.seats[s.number]
	if r.id != m.Call || in == nil || in.device != s.device || in.muted == m.Muted {
		return
	}
	in.muted = m.Muted
	if !h.mutes.Allow(s.number) {
		return
	}
	for n, other := range r.seats {
		if n != s.number && h.sessions[n][other.device] != nil {
			h.sessions[n][other.device].send(map[string]any{"type": "mute", "call": r.id, "number": s.number, "muted": m.Muted})
		}
	}
}

// listeners is who hears s in a group call, and what comes before its audio there.
// The caller holds mu.
func (h *Hub) listeners(s *session) (to []*session, slot byte) {
	r := h.joined[s.number]
	if r == nil || r.seats[s.number] == nil || r.seats[s.number].device != s.device || !h.here(s) {
		return nil, 0
	}
	for n, other := range r.seats {
		if there := h.sessions[n][other.device]; n != s.number && there != nil {
			to = append(to, there)
		}
	}
	return to, r.seats[s.number].slot
}

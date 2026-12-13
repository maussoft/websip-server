package core

import (
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// maxMembers is how many people a group can have. maxTold is more, because
	// a new list also goes to those who are not on it any more.
	maxMembers   = 8
	maxTold      = 2 * maxMembers
	maxGroupName = 40 // characters
	// maxVouched is how many lists a connection is remembered to have used.
	maxVouched = 200
)

// Group is the list of who is in a group, signed by whoever started it. The
// server never keeps one, other than for as long as there is a call in it.
type Group struct {
	ID      string   `json:"id"`
	Pub     string   `json:"pub"`
	Version int64    `json:"version"`
	Owner   string   `json:"owner"`
	Members []string `json:"members"`
	Name    string   `json:"name,omitempty"`
	Sig     string   `json:"sig"`
}

// signed is what the signature is over. There can be no line break in any part
// of it, so two lists never give the same text. web/groups.js has the same.
func (g *Group) signed() []byte {
	return []byte(strings.Join([]string{"websip group", g.ID, strconv.FormatInt(g.Version, 10), g.Owner,
		strings.Join(g.Members, ","), g.Name}, "\n"))
}

// valid reports whether this is a list that its owner made.
func (g *Group) valid() bool {
	if g == nil || g.Version < 1 || g.Version > 1<<50 || len(g.Members) < 1 || len(g.Members) > maxMembers ||
		!distinct(g.Members) || !slices.Contains(g.Members, g.Owner) || !validGroupName(g.Name) {
		return false
	}
	pub, err := base64.RawURLEncoding.DecodeString(g.Pub)
	if err != nil {
		return false
	}
	id := sha256.Sum256(pub)
	if g.ID != base64.RawURLEncoding.EncodeToString(id[:]) {
		return false
	}
	// This is what finds out whether it is a point on the curve.
	if _, err := ecdh.P256().NewPublicKey(pub); err != nil {
		return false
	}
	sig, err := base64.RawURLEncoding.DecodeString(g.Sig)
	if err != nil || len(sig) != 64 {
		return false
	}
	key := &ecdsa.PublicKey{Curve: elliptic.P256(), X: new(big.Int).SetBytes(pub[1:33]), Y: new(big.Int).SetBytes(pub[33:])}
	hash := sha256.Sum256(g.signed())
	return ecdsa.Verify(key, hash[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:]))
}

// distinct reports whether these are all numbers, and none of them twice.
func distinct(numbers []string) bool {
	seen := map[string]bool{}
	for _, n := range numbers {
		if !validNumber(n) || seen[n] {
			return false
		}
		seen[n] = true
	}
	return true
}

// validGroupName refuses what could break a line or turn the text around it.
func validGroupName(name string) bool {
	if !utf8.ValidString(name) || utf8.RuneCountInString(name) > maxGroupName {
		return false
	}
	for _, r := range name {
		if unicode.IsControl(r) || r == 0x2028 || r == 0x2029 || unicode.Is(unicode.Bidi_Control, r) {
			return false
		}
	}
	return true
}

// vouched reports whether the sender may use this list: it is a real one, and they
// are on it. If not they have been answered. People on it that do not exist count
// as people who were tried, or groups would be a way to try seven at a time. They
// do that once, because somebody may have deleted their account since.
func (h *Hub) vouched(s *session, m *request) bool {
	g := m.Group
	if !g.valid() || !slices.Contains(g.Members, s.number) {
		s.answer(m.ID, nil, errInvalid)
		return false
	}
	if s.vouched[g.Sig] {
		return true
	}
	for _, n := range g.Members {
		if _, ok := h.accounts.Get(n); !ok && !h.unknown.Allow(s.number) {
			s.answer(m.ID, nil, errLimit)
			return false
		}
	}
	if len(s.vouched) >= maxVouched {
		clear(s.vouched)
	}
	s.vouched[g.Sig] = true
	return true
}

// usernames is what the members are called, in the same order.
func (h *Hub) usernames(g *Group) []string {
	all := make([]string, len(g.Members))
	for i, n := range g.Members {
		all[i] = h.accounts.Username(n)
	}
	return all
}

// groupMessage passes a message on to several people at once, or with it a new
// list from the owner. It counts as one.
func (h *Hub) groupMessage(s *session, m *request) {
	list := m.Type == "group-list"
	if !validID(m.Msg) || !validRecipients(s, m.Numbers, maxTold) || !list && (m.Text == "" || len(m.Text) > maxText) {
		s.answer(m.ID, nil, errInvalid)
		return
	}
	if !h.messages.Allow(s.number) {
		s.answer(m.ID, nil, errLimit)
		return
	}
	if !h.vouched(s, m) {
		return
	}
	// Only the owner has anything to say to somebody who is not on the list: that
	// they are not.
	g := m.Group
	if (list || outsiders(m)) && (g.Owner != s.number || !list) {
		s.answer(m.ID, nil, errInvalid)
		return
	}
	there, gone, ok := h.whoIsThere(s, m)
	if !ok {
		return
	}

	what := map[string]any{"type": m.Type, "msg": m.Msg, "group": g, "usernames": h.usernames(g)}
	if !list {
		what["text"] = m.Text
	}
	for _, n := range h.passAll(s, m.ID, there, gone, m.Msg, what) {
		h.notify(s.number, n)
	}
}

// validRecipients reports whether these can be who something is for.
func validRecipients(s *session, numbers []string, most int) bool {
	return len(numbers) > 0 && len(numbers) <= most && distinct(numbers) && !slices.Contains(numbers, s.number)
}

// outsiders reports whether it is for somebody who is not in the group.
func outsiders(m *request) bool {
	return slices.ContainsFunc(m.Numbers, func(n string) bool { return !slices.Contains(m.Group.Members, n) })
}

// whoIsThere tells those who have an account from those who do not any more. If
// too many of them never had one the sender has been answered.
func (h *Hub) whoIsThere(s *session, m *request) (there, gone []string, ok bool) {
	gone = []string{}
	for _, n := range m.Numbers {
		if _, ok := h.accounts.Get(n); ok {
			there = append(there, n)
			continue
		}
		if !slices.Contains(m.Group.Members, n) && !h.unknown.Allow(s.number) {
			s.answer(m.ID, nil, errLimit)
			return nil, nil, false
		}
		gone = append(gone, n)
	}
	return there, gone, true
}

// passAll is pass for several people, and returns who of them is to be notified.
func (h *Hub) passAll(s *session, id int64, numbers, gone []string, msg string, what map[string]any) (asleep []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.here(s) {
		s.answer(id, nil, errReplaced)
		return nil
	}
	if h.waitingFrom(place{s.number, s.device})+len(numbers) > maxWaiting {
		s.answer(id, nil, errLimit)
		return nil
	}
	g, _ := what["group"].(*Group)
	h.relist(g)
	what["from"], what["username"] = s.number, h.accounts.Username(s.number)
	if what["type"] != "file-offer" { // which is up to the device that has the file
		h.others(s, what)
	}
	s.answer(id, map[string]any{"gone": gone}, nil)
	for _, n := range numbers {
		// A list is not something to wake anybody for.
		if h.deliver(s, n, msg, what) && what["type"] != "group-list" {
			asleep = append(asleep, n)
		}
	}
	return asleep
}

// groupTell passes on what nobody has to confirm: who is typing, and who leaves.
// The server has no list to see who is in the group. The clients do.
func (h *Hub) groupTell(s *session, m *request) {
	if m.Group == nil || !validID(m.Group.ID) || len(m.Numbers) > maxMembers || !distinct(m.Numbers) || !h.typings.Allow(s.number) {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.here(s) {
		return
	}
	what := map[string]any{"type": m.Type, "from": s.number, "group": map[string]any{"id": m.Group.ID}}
	if m.Type == "group-leave" {
		h.others(s, what)
		if r := h.rooms[m.Group.ID]; r != nil && r.invited[s.number] {
			h.removeFromRoom(r, s.number)
			h.roomChanged(r)
		}
	}
	for _, n := range m.Numbers {
		if n != s.number && !h.accounts.HasBlocked(n, s.number) {
			h.tell(n, what)
		}
	}
}

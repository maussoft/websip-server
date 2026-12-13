package core

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"sync"
	"time"
)

const (
	// maxPiece is the largest message on a file connection, and sealed how much
	// longer a piece is than what is in it. It is small, because a piece goes in
	// one go and a call has to wait for it.
	maxPiece = 4 << 10
	sealed   = 16
	// maxOffers is how many files somebody may have on offer at once.
	maxOffers = 100
	// joinWithin is how long a token works, and tokenWithin how long a
	// connection may take to show one.
	joinWithin  = time.Minute
	tokenWithin = 10 * time.Second
)

// fileKey is one offered file. The id is the sender's, so it only means
// something together with who they are.
type fileKey struct{ from, to, file string }

// transfer is a file on offer, and later on its way. The server never has more
// of it than the piece it is passing on. Everything but the channels is under
// Hub.mu.
type transfer struct {
	fileKey
	size     int64
	accepted bool
	// The devices the file is on and goes to, the second once it is accepted.
	fromDevice, toDevice string
	conns                [2]Conn // the sender and the receiver
	join                 *time.Timer

	ready chan struct{} // closed once both are there
	done  chan struct{} // closed once it is over, however
	once  sync.Once
}

const (
	sending = iota
	receiving
)

// ticket is what a token is good for.
type ticket struct {
	t    *transfer
	side int
}

// offerFile passes an offer on the way a message is. The file id is what the
// receiver confirms.
func (h *Hub) offerFile(s *session, m *request) {
	name, ok := cleanFile(m.Name)
	if !validNumber(m.To) || m.To == s.number || !validID(m.File) || !ok || !validPub(m.Pub) || m.Size < 0 {
		s.answer(m.ID, nil, errInvalid)
		return
	}
	if m.Size > h.cfg.MaxFile {
		s.answer(m.ID, nil, errTooLarge)
		return
	}
	if !h.allowed(s, m) || !h.putOnOffer(s, m) {
		return
	}
	if m.Known {
		// The receiver has the offer. It is this server that did not, because
		// the sender was away or it was restarted.
		s.answer(m.ID, nil, nil)
		return
	}
	if h.pass(s, m.ID, m.To, m.File, map[string]any{
		"type": "file-offer", "file": m.File, "name": name, "size": m.Size, "pub": m.Pub,
	}) {
		h.notify(s.number, m.To)
	}
}

func (h *Hub) putOnOffer(s *session, m *request) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.here(s) {
		s.answer(m.ID, nil, errReplaced)
		return false
	}
	key := fileKey{s.number, m.To, m.File}
	if t := h.files[key]; t != nil {
		if t.fromDevice != s.device { // which picks its ids badly
			s.answer(m.ID, nil, errInvalid)
			return false
		}
		return true
	}
	n := 0
	for k := range h.files {
		if k.from == s.number {
			n++
		}
	}
	if n >= maxOffers {
		s.answer(m.ID, nil, errLimit)
		return false
	}
	h.files[key] = &transfer{fileKey: key, size: m.Size, fromDevice: s.device, ready: make(chan struct{}), done: make(chan struct{})}
	return true
}

// acceptFile gives both sides a token to meet with.
func (h *Hub) acceptFile(s *session, m *request) {
	if !validNumber(m.To) || !validID(m.File) || !validPub(m.Pub) {
		s.answer(m.ID, nil, errInvalid)
		return
	}
	var tokens [2]string
	for i := range tokens {
		b := make([]byte, 24)
		if _, err := rand.Read(b); err != nil {
			s.answer(m.ID, nil, err)
			return
		}
		tokens[i] = hex.EncodeToString(b)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	t := h.files[fileKey{m.To, s.number, m.File}]
	switch {
	case !h.here(s):
		s.answer(m.ID, nil, errReplaced)
		return
	case h.sessions[m.To] == nil, t != nil && !t.accepted && h.sessions[m.To][t.fromDevice] == nil:
		// The file is with them, and not here.
		s.answer(m.ID, nil, errAway)
		return
	case t == nil || t.accepted:
		s.answer(m.ID, nil, errNoFile)
		return
	}
	t.accepted, t.toDevice = true, s.device
	for side, token := range tokens {
		h.tickets[token] = ticket{t, side}
	}
	t.join = time.AfterFunc(joinWithin, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, token := range tokens {
			delete(h.tickets, token)
		}
		select {
		case <-t.ready:
		default:
			h.endFile(t, "failed", nil)
		}
	})
	s.answer(m.ID, nil, nil)
	h.others(s, map[string]any{"type": "file-cancel", "from": t.from, "file": t.file, "reason": "elsewhere"})
	from := h.sessions[t.from][t.fromDevice]
	from.send(map[string]any{"type": "file-accept", "from": t.to, "file": t.file, "pub": m.Pub})
	from.send(map[string]any{"type": "file-go", "with": t.to, "file": t.file, "token": tokens[sending]})
	s.send(map[string]any{"type": "file-go", "with": t.from, "file": t.file, "token": tokens[receiving]})
}

// cancelFile is either side not wanting it, at any moment.
func (h *Hub) cancelFile(s *session, m *request) {
	if !validNumber(m.To) || !validID(m.File) {
		s.answer(m.ID, nil, errInvalid)
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.here(s) {
		if t := h.files[fileKey{s.number, m.To, m.File}]; t != nil && t.fromDevice == s.device {
			h.endFile(t, "cancelled", s)
		}
		// Any device can turn an offer down. After that it is up to the one that
		// is receiving it.
		if t := h.files[fileKey{m.To, s.number, m.File}]; t != nil && (!t.accepted || t.toDevice == s.device) {
			h.endFile(t, "cancelled", s)
		}
	}
	s.answer(m.ID, nil, nil)
}

// endFile is the one way for a file to be over. Both sides are told, unless it
// was done, and except for the one that ended it: they know. The caller holds
// mu.
func (h *Hub) endFile(t *transfer, reason string, by *session) {
	if h.files[t.fileKey] != t {
		return
	}
	delete(h.files, t.fileKey)
	if t.join != nil {
		t.join.Stop()
		for token, k := range h.tickets {
			if k.t == t {
				delete(h.tickets, token)
			}
		}
	}
	if reason != "done" {
		if s := h.sessions[t.from][t.fromDevice]; s != nil && s != by {
			s.send(map[string]any{"type": "file-cancel", "from": t.to, "file": t.file, "reason": reason})
		}
		for device, s := range h.sessions[t.to] {
			// Somebody who has blocked the sender never heard of the file.
			heard := t.accepted && device == t.toDevice || !t.accepted && !h.accounts.HasBlocked(t.to, t.from)
			if heard && s != by {
				s.send(map[string]any{"type": "file-cancel", "from": t.from, "file": t.file, "reason": reason})
			}
		}
	}
	close(t.done)
	for _, c := range t.conns {
		if c != nil {
			go c.Close(reason) // it may be in the middle of a write
		}
	}
}

// endFiles ends those of an account, or those between two of them. The caller
// holds mu.
func (h *Hub) endFiles(number, other string) {
	for k, t := range h.files {
		if (k.from == number && (other == "" || k.to == other)) || (k.to == number && (other == "" || k.from == other)) {
			h.endFile(t, "cancelled", nil)
		}
	}
}

// endFilesOf ends those a device is one side of. The caller holds mu.
func (h *Hub) endFilesOf(p place) {
	for k, t := range h.files {
		if p == (place{k.from, t.fromDevice}) || p == (place{k.to, t.toDevice}) {
			h.endFile(t, "cancelled", nil)
		}
	}
}

func (h *Hub) endAllFiles() {
	for _, t := range h.files {
		h.endFile(t, "failed", nil)
	}
}

// offersLeft forgets what an account has on offer when its last connection goes.
// Its devices offer them again when they come back. What is on its way has a connection of
// its own and goes on. The caller holds mu.
func (h *Hub) offersLeft(number string) {
	for k, t := range h.files {
		if k.from == number && !t.accepted {
			delete(h.files, k)
		}
	}
}

// ServeFile runs one side of a file connection until it ends.
func (h *Hub) ServeFile(conn Conn) {
	late := time.AfterFunc(tokenWithin, func() { conn.Close("no token") })
	binary, token, err := conn.Read()
	late.Stop()
	if err != nil || binary {
		conn.Close("no token")
		return
	}
	t, side := h.joinFile(string(token), conn)
	if t == nil {
		conn.Close("no such file")
		return
	}
	go h.keepAwake(conn, t)
	select {
	case <-t.ready:
	case <-t.done:
		return
	}
	reason := "failed"
	if side == sending {
		h.copyFile(t)
		// All of it has been passed on. The receiver says when it has it.
		select {
		case <-t.done:
		case <-time.After(joinWithin):
		}
	} else if binary, data, err := conn.Read(); err == nil && !binary && string(data) == "done" {
		reason = "done"
	}
	h.mu.Lock()
	h.endFile(t, reason, nil)
	h.mu.Unlock()
}

func (h *Hub) joinFile(token string, conn Conn) (*transfer, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	k, ok := h.tickets[token]
	if !ok {
		return nil, 0
	}
	delete(h.tickets, token)
	k.t.conns[k.side] = conn
	if k.t.conns[0] != nil && k.t.conns[1] != nil {
		close(k.t.ready)
	}
	return k.t, k.side
}

// keepAwake tells a slow side from one that has gone.
func (h *Hub) keepAwake(conn Conn, t *transfer) {
	tick := time.NewTicker(h.cfg.PingInterval)
	defer tick.Stop()
	for {
		select {
		case <-t.done:
			return
		case <-tick.C:
			if conn.Ping() != nil {
				return
			}
		}
	}
}

// copyFile passes pieces on one by one. The next is only read when the last has
// been taken and its time has passed, so a slow receiver slows the sender down
// and no file is faster than it may be. It stops at the size that was offered:
// this is not a way to move anything else.
func (h *Hub) copyFile(t *transfer) {
	left := t.size
	next := time.Now()
	for {
		binary, piece, err := t.conns[sending].Read()
		if err != nil || !binary || len(piece) < sealed || len(piece) > maxPiece {
			break
		}
		left -= int64(len(piece) - sealed)
		if left < 0 {
			break
		}
		if t.conns[receiving].Write(true, piece) != nil {
			break
		}
		if left == 0 {
			return
		}
		if h.cfg.FileRate > 0 {
			// Counted from when the last one was due, so that a timer that is
			// late does not add up. Time that was lost is not made up for.
			if now := time.Now(); next.Before(now.Add(-time.Second)) {
				next = now
			}
			next = next.Add(time.Duration(len(piece)) * 8 * time.Second / time.Duration(h.cfg.FileRate))
			select {
			case <-time.After(time.Until(next)):
			case <-t.done:
				return
			}
		}
	}
	h.mu.Lock()
	h.endFile(t, "failed", nil)
	h.mu.Unlock()
}

// validPub checks the public half of an X25519 key.
func validPub(s string) bool {
	b, err := base64.RawURLEncoding.DecodeString(s)
	return err == nil && len(b) == 32
}

// cleanFile tidies the name of a file.
func cleanFile(s string) (string, bool) {
	s = printable(s)
	return s, s != ""
}

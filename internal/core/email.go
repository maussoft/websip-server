package core

import (
	"crypto/rand"
	"crypto/subtle"
	"math/big"
	"strings"
	"sync"
	"time"
)

const (
	// codeLasts and codeTries are what a code of six letters needs to be out of
	// reach of guessing.
	codeLasts = 15 * time.Minute
	codeTries = 5
	// maxCodes bounds how many are waiting at once.
	maxCodes = 10000
)

// asker is an email address and the device that says it has it. A code belongs
// to both, so that a stranger who asks for one cannot use up somebody else's
// attempts.
type asker struct{ email, device string }

type code struct {
	letters string
	left    int
	until   time.Time
}

// codes are the ones that have been sent and not used yet. They are in memory
// only.
type codes struct {
	now   func() time.Time
	mu    sync.Mutex
	sent  map[asker]*code
	swept time.Time
}

func newCodes() *codes { return &codes{now: time.Now, sent: map[asker]*code{}} }

// room reports whether there is space for another, after throwing out what has
// expired.
func (c *codes) room() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if len(c.sent) < maxCodes && now.Sub(c.swept) < time.Minute {
		return true
	}
	c.swept = now
	for who, sent := range c.sent {
		if !now.Before(sent.until) {
			delete(c.sent, who)
		}
	}
	return len(c.sent) < maxCodes
}

// put makes letters the code for who, in place of any other.
func (c *codes) put(who asker, letters string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sent[who] = &code{letters: letters, left: codeTries, until: c.now().Add(codeLasts)}
}

// try checks a code. A right one goes on working until it is used, and a wrong
// one is answered with the number of attempts that are left.
func (c *codes) try(who asker, letters string) (ok bool, left int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	sent := c.sent[who]
	if sent == nil || !c.now().Before(sent.until) {
		delete(c.sent, who)
		return false, 0
	}
	letters = strings.ToUpper(strings.TrimSpace(letters))
	if subtle.ConstantTimeCompare([]byte(letters), []byte(sent.letters)) == 1 {
		return true, sent.left
	}
	sent.left--
	if sent.left <= 0 {
		delete(c.sent, who)
	}
	return false, sent.left
}

func (c *codes) use(who asker) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.sent, who)
}

// newCode is six letters, which are easy to tell apart and to type.
func newCode() (string, error) {
	b := make([]byte, 6)
	for i := range b {
		n, err := rand.Int(rand.Reader, big.NewInt(26))
		if err != nil {
			return "", err
		}
		b[i] = 'A' + byte(n.Int64())
	}
	return string(b), nil
}

// email sends a code. Nothing in the answer, or in how it comes about, depends
// on whether the address has an account.
func (h *Hub) email(s *session, m *request) {
	email, ok := cleanEmail(m.Email)
	device := h.deviceOf(s, m)
	if !ok || !validDevice(device) {
		s.answer(m.ID, nil, errInvalid)
		return
	}
	if h.cfg.Mailer == nil {
		s.answer(m.ID, nil, errMail)
		return
	}
	// The network address first: one that is over its limit must not be able to
	// use up that of an email address as well.
	if !h.asks.Allow(s.from) || !h.codes.room() || !h.mails.Allow(email) {
		s.answer(m.ID, nil, errLimit)
		return
	}
	letters, err := newCode()
	if err != nil {
		s.answer(m.ID, nil, err)
		return
	}
	if err := h.cfg.Mailer.SendCode(email, letters); err != nil {
		// Whoever sends the mail likes to repeat the address it is complaining about,
		// and the log is no place for it.
		h.mails.Refund(email)
		h.log.Error("a code could not be mailed", "err", strings.ReplaceAll(err.Error(), email, "(address)"))
		s.answer(m.ID, nil, errMail)
		return
	}
	// Only now, so that a mail that failed leaves an earlier code working.
	h.codes.put(asker{email, device}, letters)
	if s.number == "" {
		s.late.Reset(h.cfg.LoginWithin + codeLasts)
	}
	s.answer(m.ID, nil, nil)
}

// deviceOf is the device a code is for. Once logged in that is no longer for the
// client to say.
func (h *Hub) deviceOf(s *session, m *request) string {
	if s.number == "" {
		return m.Device
	}
	return s.device
}

// changeEmail gives the account somebody is logged in on another email address,
// with a code that was sent there.
func (h *Hub) changeEmail(s *session, m *request) {
	email, ok := cleanEmail(m.Email)
	if !ok {
		s.answer(m.ID, nil, errInvalid)
		return
	}
	h.entering.Lock()
	defer h.entering.Unlock()
	if !h.present(s) {
		s.answer(m.ID, nil, errReplaced)
		return
	}
	who := asker{email, h.deviceOf(s, m)}
	if ok, left := h.codes.try(who, m.Code); !ok {
		s.answer(m.ID, nil, errCode.plus("left", left))
		return
	}
	// That the address has an account is only said to whoever can read its mail.
	was, err := h.accounts.SetEmail(s.number, email)
	if err != nil {
		s.answer(m.ID, nil, err)
		return
	}
	h.codes.use(who)
	s.answer(m.ID, map[string]any{"email": email}, nil)
	if was == email {
		return
	}
	h.changed(s)
	h.log.Info("account given another email address", "number", s.number)
	// The address is what gets an account back, so a change that its owner did
	// not make has to reach them. Nobody waits for it.
	number, username := s.number, h.accounts.Username(s.number)
	go func() {
		if err := h.cfg.Mailer.SendChanged(was, username); err != nil {
			h.log.Error("a changed address could not be mailed", "number", number,
				"err", strings.ReplaceAll(err.Error(), was, "(address)"))
		}
	}()
}

// confirm logs a device in with a code: to the account the email address has,
// or to a new one under the username that came along.
func (h *Hub) confirm(s *session, m *request) {
	email, ok := cleanEmail(m.Email)
	if !ok || !validDevice(m.Device) || m.Username != "" && !validUsername(m.Username) {
		s.answer(m.ID, nil, errInvalid)
		return
	}
	// Held from looking at the code to having used it, or it would work twice.
	h.entering.Lock()
	defer h.entering.Unlock()
	who := asker{email, m.Device}
	if ok, left := h.codes.try(who, m.Code); !ok {
		s.answer(m.ID, nil, errCode.plus("left", left))
		return
	}

	var key, out string
	var err error
	label := printable(m.Label)
	a, known := h.accounts.ByEmail(email)
	if known {
		a, key, out, err = h.accounts.AddDevice(a.Number, m.Device, label)
	} else {
		a, key, err = h.create(s, m.Username, email, m.Device, label)
	}
	if err != nil {
		// The code is still good for another try.
		s.answer(m.ID, nil, err)
		return
	}
	h.codes.use(who)
	if out != "" {
		h.dropDevice(a.Number, out)
	}
	if known {
		h.log.Info("account logged in on a device", "number", a.Number)
	} else {
		h.log.Info("account created", "number", a.Number)
	}
	reply := h.about(a, m.Device)
	reply["new"], reply["number"], reply["key"] = !known, a.Number, key
	h.enter(s, a.Number, m.Device, m.ID, reply)
	h.changed(s)
}

// create makes an account, if its username is there to be had.
func (h *Hub) create(s *session, username, email, device, label string) (Account, string, error) {
	if username == "" {
		return Account{}, "", errNoName
	}
	// Who is here can be found out by trying names, so there is an end to that.
	if !h.names.Allow(s.from) {
		return Account{}, "", errLimit
	}
	if _, taken := h.accounts.Lookup(username); taken {
		return Account{}, "", errNameTaken
	}
	if !h.creates.Allow(s.from) {
		return Account{}, "", errLimit
	}
	return h.accounts.Create(username, email, device, label)
}

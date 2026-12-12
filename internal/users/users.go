// Package users is the list of who exists.
//
// A user is a six digit number, a password and a name. The number is what
// people dial, which is the whole reason it is a number and not a name: an
// extension has to be sayable down a telephone and typeable on a keypad.
package users

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"strings"
	"sync"
	"time"
)

// ErrFull reports a system that has as many users as it was told to hold.
var ErrFull = errors.New("users: no room for another account")

// ErrUnknown reports an extension nobody has.
var ErrUnknown = errors.New("users: no such extension")

// ExtensionDigits is how long an extension is. Six digits is nine hundred
// thousand of them, which is enough that minting one at random and checking it
// is free, and short enough to read out loud.
const ExtensionDigits = 6

// User is one account.
type User struct {
	Extension string    `json:"extension"`
	Name      string    `json:"name"`
	Password  string    `json:"password"`
	Created   time.Time `json:"created"`
	LastSeen  time.Time `json:"last_seen,omitempty"`
}

// Store holds them, and writes them down.
type Store struct {
	log    *slog.Logger
	domain string
	max    int

	mu    sync.RWMutex
	byExt map[string]*User
	dirty bool
}

// New makes a store. Loading whatever was written down is the caller's job,
// via Load, so that a failure to read the file is a decision rather than a
// silent empty list.
func New(domain string, max int, log *slog.Logger) *Store {
	if log == nil {
		log = slog.Default()
	}
	return &Store{log: log, domain: domain, max: max, byExt: map[string]*User{}}
}

// Restore takes in the users that were written down. An extension that is not
// one is dropped rather than kept: it can never be dialled, and holding it
// would only reserve a number nobody can use.
func (s *Store) Restore(saved []*User) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, u := range saved {
		if !ValidExtension(u.Extension) {
			s.log.Warn("dropping an account with an impossible extension", "extension", u.Extension)
			continue
		}
		s.byExt[u.Extension] = u
	}
}

// Snapshot is what gets written, taken under the lock.
func (s *Store) Snapshot() []*User {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*User, 0, len(s.byExt))
	for _, u := range s.byExt {
		copied := *u
		out = append(out, &copied)
	}
	return out
}

// Mint makes an account nobody asked for by name: a random extension that is
// not taken, and a password nobody has to remember.
func (s *Store) Mint(name string) (User, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.max > 0 && len(s.byExt) >= s.max {
		return User{}, ErrFull
	}
	ext, err := s.freeExtension()
	if err != nil {
		return User{}, err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		// A line with no name is known by its number, which is worse to read
		// and never blank.
		name = ext
	}
	if len(name) > 64 {
		name = name[:64]
	}
	u := &User{
		Extension: ext,
		Name:      name,
		Password:  password(),
		Created:   time.Now().UTC(),
	}
	s.byExt[ext] = u
	s.dirty = true
	return *u, nil
}

// freeExtension picks a six digit number nobody has. The birthday problem does
// not apply: this is not looking for any collision, it is looking for one
// specific number to be free, so with n accounts a draw fails with probability
// n/900000 and a handful of tries covers a system far larger than this one.
func (s *Store) freeExtension() (string, error) {
	for try := 0; try < 100; try++ {
		ext := randomExtension()
		if _, taken := s.byExt[ext]; !taken {
			return ext, nil
		}
	}
	return "", ErrFull
}

func randomExtension() string {
	// 100000 to 999999: always six digits, never one with a leading zero that
	// would be dropped by anything that treats it as a number.
	n, err := rand.Int(rand.Reader, big.NewInt(900000))
	if err != nil {
		panic("users: out of randomness: " + err.Error())
	}
	return fmt.Sprintf("%06d", n.Int64()+100000)
}

// password is 18 random bytes in base64url, which is a hundred and forty four
// bits and nothing anybody types twice.
func password() string {
	b := make([]byte, 18)
	if _, err := rand.Read(b); err != nil {
		panic("users: out of randomness: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// ValidExtension reports the six digit form, which is the only thing that can
// be an account here.
func ValidExtension(ext string) bool {
	if len(ext) != ExtensionDigits {
		return false
	}
	for i := 0; i < len(ext); i++ {
		if ext[i] < '0' || ext[i] > '9' {
			return false
		}
	}
	return ext[0] != '0'
}

// Lookup finds one account.
func (s *Store) Lookup(ext string) (User, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	u, ok := s.byExt[ext]
	if !ok {
		return User{}, false
	}
	return *u, true
}

// Password answers the one question the registrar asks. It is a separate
// method from Lookup so that the thing checking a digest is visibly asking for
// exactly one field.
func (s *Store) Password(ext string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	u, ok := s.byExt[ext]
	if !ok {
		return "", false
	}
	return u.Password, true
}

// Seen records that an account was heard from, which is what tells an account
// that is in use from one minted and never touched again.
func (s *Store) Seen(ext string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if u, ok := s.byExt[ext]; ok {
		u.LastSeen = time.Now().UTC()
		s.dirty = true
	}
}

// Delete removes an account.
func (s *Store) Delete(ext string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.byExt[ext]; !ok {
		return false
	}
	delete(s.byExt, ext)
	s.dirty = true
	return true
}

// Count is how many there are.
func (s *Store) Count() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.byExt)
}

// AccountLine writes the account the way baresip does, which is the one
// dialect of this that people already have written down and the one websip-
// server reads.
//
//	"100123" <sip:100123:secret@ws.belfabriek.app;transport=udp>;regint=300;audio_codecs=opus
//
// The codec list is not decoration. This server carries Opus and nothing else,
// so an account that offers G.711 as well only makes a call that gets refused
// with a description of why.
func (u User) AccountLine(domain, transport, outbound string, regint int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%q <sip:%s:%s@%s", u.Name, u.Extension, u.Password, domain)
	if transport != "" && !strings.EqualFold(transport, "udp") {
		b.WriteString(";transport=" + strings.ToLower(transport))
	}
	b.WriteString(">")
	fmt.Fprintf(&b, ";regint=%d", regint)
	if outbound != "" {
		// Always quoted. An outbound proxy may carry parameters of its own,
		// and a semicolon inside an unquoted value ends the parameter early
		// and silently, turning the rest of the proxy address into nonsense
		// the account parser then complains about.
		b.WriteString(";outbound=" + quoteParam(outbound))
	}
	b.WriteString(";audio_codecs=opus")
	return b.String()
}

// quoteParam puts quotes round a parameter value.
func quoteParam(v string) string {
	return `"` + strings.ReplaceAll(v, `"`, "") + `"`
}

// Dirty reports whether anything has changed since it was last written.
func (s *Store) Dirty() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.dirty
}

// Clean marks the store as written.
func (s *Store) Clean() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dirty = false
}

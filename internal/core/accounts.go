// Package core is the part of websip that knows numbers and the calls between
// them. PROTOCOL.md describes what it speaks. It knows nothing about SIP.
package core

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
)

// maxBlocked bounds a list that its owner can make longer at will.
const maxBlocked = 1000

// Account is somebody's number, and all that is kept about them.
type Account struct {
	Number string `json:"number"`
	// KeyHash is the SHA-256 of the key, in hex. The key has 144 random bits,
	// so there is nothing a slower hash would protect it against.
	KeyHash string `json:"key_hash"`
	Name    string `json:"name,omitempty"`
	// Device is the one this account is logged in on.
	Device  string    `json:"device"`
	Blocked []string  `json:"blocked,omitempty"`
	Created time.Time `json:"created"`
	// Seen is the day somebody last logged in, and deliberately no more exact.
	// It is there to tell an account in use from one that was abandoned.
	Seen time.Time `json:"seen"`
}

func (a *Account) copy() Account {
	c := *a
	c.Blocked = slices.Clone(a.Blocked)
	return c
}

// Accounts is everybody there is.
type Accounts struct {
	max  int
	save func() error

	// changing is held for a whole change, the saving included, so that undoing
	// one that could not be saved never undoes another. mu is only held to look
	// or to write, because saving calls Snapshot.
	changing sync.Mutex
	mu       sync.RWMutex
	byNumber map[string]*Account
}

// NewAccounts makes an empty list for at most max accounts, 0 for no limit.
// save writes the state down, and is called before a change is confirmed to
// anybody.
func NewAccounts(max int, save func() error) *Accounts {
	if save == nil {
		save = func() error { return nil }
	}
	return &Accounts{max: max, save: save, byNumber: map[string]*Account{}}
}

// Snapshot is a copy of all of them, for the state file.
func (s *Accounts) Snapshot() []Account {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Account, 0, len(s.byNumber))
	for _, a := range s.byNumber {
		out = append(out, a.copy())
	}
	return out
}

// Restore puts back a snapshot. Anything doubtful in it is an error rather
// than a shorter list, because leaving an account out and then saving is how it
// is lost.
func (s *Accounts) Restore(saved []Account) error {
	next := make(map[string]*Account, len(saved))
	for i := range saved {
		a := saved[i].copy()
		if hash, err := hex.DecodeString(a.KeyHash); !validNumber(a.Number) || err != nil || len(hash) != sha256.Size {
			return fmt.Errorf("account %d in the state file is not a usable one", i)
		}
		if next[a.Number] != nil {
			return fmt.Errorf("%s is in the state file twice", a.Number)
		}
		next[a.Number] = &a
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.byNumber = next
	return nil
}

// Count is how many there are.
func (s *Accounts) Count() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.byNumber)
}

// Get is one account.
func (s *Accounts) Get(number string) (Account, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	a, ok := s.byNumber[number]
	if !ok {
		return Account{}, false
	}
	return a.copy(), true
}

// HasBlocked reports whether number wants to hear nothing from other.
func (s *Accounts) HasBlocked(number, other string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	a, ok := s.byNumber[number]
	return ok && slices.Contains(a.Blocked, other)
}

// Create makes an account on a device. The key is returned here and can never
// be had again.
func (s *Accounts) Create(device string) (a Account, key string, err error) {
	s.changing.Lock()
	defer s.changing.Unlock()
	if s.max > 0 && s.Count() >= s.max {
		return Account{}, "", errFull
	}
	number, err := s.freeNumber()
	if err != nil {
		return Account{}, "", err
	}
	key = newKey()
	a = Account{
		Number: number, KeyHash: hashKey(key), Device: device,
		Created: time.Now().UTC(), Seen: today(),
	}
	if err := s.replace(number, &a); err != nil {
		return Account{}, "", err
	}
	return a.copy(), key, nil
}

// Check finds the account that goes with a number and its key. The answer is
// the same whether the number or the key is wrong.
func (s *Accounts) Check(number, key string) (Account, error) {
	a, ok := s.Get(number)
	// Compared either way, so that the time it takes says nothing either.
	same := subtle.ConstantTimeCompare([]byte(a.KeyHash), []byte(hashKey(key))) == 1
	if !ok || !same {
		return Account{}, errLogin
	}
	return a, nil
}

// Login checks the key and puts the account on a device. If it is on another
// one that takes move, and from is then the device it was on.
func (s *Accounts) Login(number, key, device string, move bool) (a Account, from string, err error) {
	if _, err := s.Check(number, key); err != nil {
		return Account{}, "", err
	}
	s.changing.Lock()
	defer s.changing.Unlock()
	a, ok := s.Get(number)
	if !ok {
		return Account{}, "", errLogin // deleted since
	}
	if a.Device == device {
		if day := today(); !a.Seen.Equal(day) {
			// Not worth a write of its own. The next one takes it along.
			a.Seen = day
			s.put(number, &a)
		}
		return a.copy(), "", nil
	}
	if !move {
		return Account{}, "", errElsewhere
	}
	from = a.Device
	a.Device, a.Seen = device, today()
	if err := s.replace(number, &a); err != nil {
		return Account{}, "", err
	}
	return a.copy(), from, nil
}

// Rename sets the name others see. An empty one leaves just the number.
func (s *Accounts) Rename(number, name string) error {
	name, ok := cleanName(name)
	if !ok {
		return errInvalid
	}
	return s.edit(number, func(a *Account) error { a.Name = name; return nil })
}

// Block adds a number to somebody's list. Whether the number exists is not
// said, and does not matter.
func (s *Accounts) Block(number, other string) error {
	if !validNumber(other) || other == number {
		return errInvalid
	}
	return s.edit(number, func(a *Account) error {
		if slices.Contains(a.Blocked, other) {
			return nil
		}
		if len(a.Blocked) >= maxBlocked {
			return errLimit
		}
		a.Blocked = append(a.Blocked, other)
		return nil
	})
}

// Unblock takes it off again.
func (s *Accounts) Unblock(number, other string) error {
	if !validNumber(other) {
		return errInvalid
	}
	return s.edit(number, func(a *Account) error {
		a.Blocked = slices.DeleteFunc(a.Blocked, func(b string) bool { return b == other })
		return nil
	})
}

// Delete removes an account and everything kept about it.
func (s *Accounts) Delete(number string) error {
	s.changing.Lock()
	defer s.changing.Unlock()
	return s.replace(number, nil)
}

func (s *Accounts) edit(number string, change func(*Account) error) error {
	s.changing.Lock()
	defer s.changing.Unlock()
	a, ok := s.Get(number)
	if !ok {
		return errLogin
	}
	if err := change(&a); err != nil {
		return err
	}
	return s.replace(number, &a)
}

// replace changes one account, or removes it, and saves. If that fails
// everything is as it was. The caller holds changing.
func (s *Accounts) replace(number string, a *Account) error {
	was := s.put(number, a)
	if err := s.save(); err != nil {
		s.put(number, was)
		return fmt.Errorf("saving the accounts: %w", err)
	}
	return nil
}

func (s *Accounts) put(number string, a *Account) (was *Account) {
	s.mu.Lock()
	defer s.mu.Unlock()
	was = s.byNumber[number]
	if a == nil {
		delete(s.byNumber, number)
	} else {
		s.byNumber[number] = a
	}
	return was
}

func (s *Accounts) freeNumber() (string, error) {
	for try := 0; try < 100; try++ {
		// From 100000, so that none begins with a zero that something treating
		// it as an amount would drop.
		n, err := rand.Int(rand.Reader, big.NewInt(900000))
		if err != nil {
			return "", err
		}
		number := fmt.Sprintf("%06d", n.Int64()+100000)
		if _, taken := s.Get(number); !taken {
			return number, nil
		}
	}
	return "", errFull
}

func newKey() string {
	b := make([]byte, 18)
	if _, err := rand.Read(b); err != nil {
		panic("core: out of randomness: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func hashKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

func today() time.Time { return time.Now().UTC().Truncate(24 * time.Hour) }

// validNumber reports six digits that do not begin with a zero.
func validNumber(s string) bool {
	return len(s) == 6 && s[0] != '0' && strings.Trim(s, "0123456789") == ""
}

// validDevice checks the id a device gave itself: hex, and long enough that
// two of them are never the same by accident.
func validDevice(s string) bool {
	return len(s) >= 16 && len(s) <= 64 && strings.Trim(s, "0123456789abcdef") == ""
}

// cleanName tidies a name. Other people's screens show it, so it is short and
// has nothing in it that cannot be seen.
func cleanName(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if len([]rune(s)) > 64 {
		return "", false
	}
	for _, r := range s {
		if !unicode.IsPrint(r) {
			return "", false
		}
	}
	return s, true
}

// Package core is the part of websip that knows accounts and the calls between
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
	"net/mail"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	// maxBlocked bounds a list that its owner can make longer at will.
	maxBlocked = 1000
	// maxDevices is how many devices an account can be logged in on. One more
	// logs out the one that was used the longest ago.
	maxDevices = 10
	// serverDigits is how much of a number says which server it is on, and
	// ownDigits how much is left to tell the accounts there apart.
	serverDigits = 3
	ownDigits    = 6
)

// Account is somebody, and all that is kept about them.
type Account struct {
	// Number is what an account is known by to the server and to clients, and it
	// never changes. A client does not show it. The first three digits are the
	// server it is on, and the other six are random.
	Number string `json:"number"`
	// Username is what people know it by. It can be changed.
	Username string `json:"username"`
	// Email is what it was made with and how to get it back, in lower case. It
	// is shown to nobody else.
	Email   string   `json:"email"`
	Devices []Device `json:"devices"`
	// Line is never changed, only replaced.
	Line    *LineAccount `json:"line,omitempty"`
	Blocked []string     `json:"blocked,omitempty"`
	Created time.Time    `json:"created"`

	// An account had one device once, and this is how that was written down.
	// Restore makes a Device of it.
	OldDevice  string     `json:"device,omitempty"`
	OldKeyHash string     `json:"key_hash,omitempty"`
	OldSeen    *time.Time `json:"seen,omitempty"`
}

// Device is a browser or an app that an account is logged in on.
type Device struct {
	ID string `json:"id"`
	// KeyHash is the SHA-256 of its key, in hex. The key has 144 random bits,
	// so there is nothing a slower hash would protect it against.
	KeyHash string `json:"key_hash"`
	// Label is what it calls itself, for its owner to know it by.
	Label string `json:"label,omitempty"`
	// Seen is the day it last logged in, and deliberately no more exact. It is
	// there to tell a device in use from one that was abandoned.
	Seen time.Time `json:"seen"`
}

// handle is what a device is called to its owner. The id itself lets whoever
// has it arrange its notifications, so that one is shown to nobody.
func (d Device) handle() string { return hashKey(d.ID)[:16] }

func (a *Account) device(id string) int {
	return slices.IndexFunc(a.Devices, func(d Device) bool { return d.ID == id })
}

func (a *Account) copy() Account {
	c := *a
	c.Blocked, c.Devices = slices.Clone(a.Blocked), slices.Clone(a.Devices)
	return c
}

// Accounts is everybody there is.
type Accounts struct {
	server string // what the numbers given out here begin with
	max    int
	save   func() error

	// changing is held for a whole change, the saving included, so that undoing
	// one that could not be saved never undoes another. mu is only held to look
	// or to write, because saving calls Snapshot.
	changing sync.Mutex
	mu       sync.RWMutex
	byNumber map[string]*Account
	byEmail  map[string]*Account
	byName   map[string]*Account
}

// ValidServer reports what can be the id of a server: three digits that do not
// begin with a zero.
func ValidServer(id string) bool {
	return len(id) == serverDigits && id[0] != '0' && strings.Trim(id, "0123456789") == ""
}

// NewAccounts makes an empty list for at most max accounts, 0 for no limit, on
// the server with an id.
// save writes the state down, and is called before a change is confirmed to
// anybody.
func NewAccounts(server string, max int, save func() error) *Accounts {
	if save == nil {
		save = func() error { return nil }
	}
	return &Accounts{server: server, max: max, save: save, byNumber: map[string]*Account{}, byEmail: map[string]*Account{}, byName: map[string]*Account{}}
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
	byEmail := make(map[string]*Account, len(saved))
	byName := make(map[string]*Account, len(saved))
	for i := range saved {
		a := saved[i].copy()
		if a.OldKeyHash != "" && len(a.Devices) == 0 {
			d := Device{ID: a.OldDevice, KeyHash: a.OldKeyHash}
			if a.OldSeen != nil {
				d.Seen = *a.OldSeen
			}
			a.Devices = []Device{d}
		}
		a.OldDevice, a.OldKeyHash, a.OldSeen = "", "", nil
		if a.Username == "" && len(a.Number) == ownDigits {
			// From before there were usernames, when a number was only what is
			// the end of it now. Others know them by that, so it is their
			// username until they choose something else.
			a.Username, a.Number = a.Number, s.server+a.Number
			for i, n := range a.Blocked {
				a.Blocked[i] = s.server + n
			}
		}
		named := validUsername(a.Username) || validNumber(a.Number) && a.Username == a.Number[serverDigits:]
		email, ok := cleanEmail(a.Email)
		if !validNumber(a.Number) || !named || !ok || email != a.Email || !usable(a.Devices) {
			return fmt.Errorf("account %d in the state file is not a usable one", i)
		}
		if next[a.Number] != nil {
			return fmt.Errorf("%s is in the state file twice", a.Number)
		}
		if other := byEmail[a.Email]; other != nil {
			return fmt.Errorf("%s and %s in the state file have the same email address", other.Number, a.Number)
		}
		if other := byName[a.Username]; other != nil {
			return fmt.Errorf("%s and %s in the state file have the same username", other.Number, a.Number)
		}
		next[a.Number], byEmail[a.Email], byName[a.Username] = &a, &a, &a
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.byNumber, s.byEmail, s.byName = next, byEmail, byName
	return nil
}

// usable checks the devices of an account. There can be none, when it was logged
// out everywhere: its email address gets it back.
func usable(devices []Device) bool {
	seen := map[string]bool{}
	for _, d := range devices {
		hash, err := hex.DecodeString(d.KeyHash)
		if err != nil || len(hash) != sha256.Size || !validDevice(d.ID) || seen[d.ID] {
			return false
		}
		seen[d.ID] = true
	}
	return true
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

// ByEmail is the account an email address has, if it has one.
func (s *Accounts) ByEmail(email string) (Account, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	a, ok := s.byEmail[email]
	if !ok {
		return Account{}, false
	}
	return a.copy(), true
}

// Lookup is the telephone book: the account that somebody means by a username,
// or by a number.
func (s *Accounts) Lookup(who string) (Account, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	a, ok := s.byName[who]
	if !ok {
		a, ok = s.byNumber[who]
	}
	if !ok {
		return Account{}, false
	}
	return a.copy(), true
}

// Username is what the account with a number is called, or nothing if there is
// none.
func (s *Accounts) Username(number string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if a := s.byNumber[number]; a != nil {
		return a.Username
	}
	return ""
}

// HasBlocked reports whether number wants to hear nothing from other.
func (s *Accounts) HasBlocked(number, other string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	a, ok := s.byNumber[number]
	return ok && slices.Contains(a.Blocked, other)
}

// Create makes an account on a device, for an email address that has none, and
// gives it a number. The key is returned here and can never be had again.
func (s *Accounts) Create(username, email, device, label string) (a Account, key string, err error) {
	if !validUsername(username) {
		return Account{}, "", errInvalid
	}
	s.changing.Lock()
	defer s.changing.Unlock()
	if _, has := s.ByEmail(email); has {
		return Account{}, "", fmt.Errorf("that email address has an account already")
	}
	if s.max > 0 && s.Count() >= s.max {
		return Account{}, "", errFull
	}
	if _, taken := s.Lookup(username); taken {
		return Account{}, "", errNameTaken
	}
	number, err := s.newNumber()
	if err != nil {
		return Account{}, "", err
	}
	key = newKey()
	a = Account{
		Number: number, Username: username, Email: email, Created: time.Now().UTC(),
		Devices: []Device{{ID: device, KeyHash: hashKey(key), Label: label, Seen: today()}},
	}
	if err := s.replace(number, &a); err != nil {
		return Account{}, "", err
	}
	return a.copy(), key, nil
}

// AddDevice logs an account in on a device, with a key of its own. If it was
// there already its old key stops working. out is a device that had to make
// room, if one did.
func (s *Accounts) AddDevice(number, device, label string) (a Account, key, out string, err error) {
	key = newKey()
	err = s.edit(number, func(b *Account) error {
		if i := b.device(device); i >= 0 {
			b.Devices = slices.Delete(b.Devices, i, i+1)
		}
		if len(b.Devices) >= maxDevices {
			oldest := 0
			for i, d := range b.Devices {
				if d.Seen.Before(b.Devices[oldest].Seen) {
					oldest = i
				}
			}
			out = b.Devices[oldest].ID
			b.Devices = slices.Delete(b.Devices, oldest, oldest+1)
		}
		b.Devices = append(b.Devices, Device{ID: device, KeyHash: hashKey(key), Label: label, Seen: today()})
		a = b.copy()
		return nil
	})
	if err != nil {
		return Account{}, "", "", err
	}
	return a, key, out, nil
}

// RemoveDevice logs an account out on the device with a handle, and returns
// which that was.
func (s *Accounts) RemoveDevice(number, handle string) (device string, err error) {
	err = s.edit(number, func(a *Account) error {
		i := slices.IndexFunc(a.Devices, func(d Device) bool { return d.handle() == handle })
		if i < 0 {
			return errInvalid
		}
		device = a.Devices[i].ID
		a.Devices = slices.Delete(a.Devices, i, i+1)
		return nil
	})
	return device, err
}

// Check finds the account that goes with a number, a device and its key. The
// answer is the same whichever of them is wrong.
func (s *Accounts) Check(number, device, key string) (Account, error) {
	a, _ := s.Get(number)
	var hash string
	if i := a.device(device); i >= 0 {
		hash = a.Devices[i].KeyHash
	}
	// Compared either way, so that the time it takes says nothing either.
	if subtle.ConstantTimeCompare([]byte(hash), []byte(hashKey(key))) != 1 {
		return Account{}, errLogin
	}
	return a, nil
}

// Login checks the key of a device.
func (s *Accounts) Login(number, device, key string) (Account, error) {
	s.changing.Lock()
	defer s.changing.Unlock()
	a, err := s.Check(number, device, key)
	if err != nil {
		return Account{}, err
	}
	if d, day := &a.Devices[a.device(device)], today(); !d.Seen.Equal(day) {
		// Not worth a write of its own. The next one takes it along.
		d.Seen = day
		s.put(number, &a)
	}
	return a.copy(), nil
}

// SetEmail gives an account another email address, and returns the one it had.
func (s *Accounts) SetEmail(number, email string) (was string, err error) {
	err = s.edit(number, func(a *Account) error {
		if other, ok := s.ByEmail(email); ok && other.Number != number {
			return errTaken
		}
		was, a.Email = a.Email, email
		return nil
	})
	return was, err
}

// SetUsername gives an account another username. The one it had is free then.
func (s *Accounts) SetUsername(number, username string) error {
	if !validUsername(username) {
		return errInvalid
	}
	return s.edit(number, func(a *Account) error {
		if other, taken := s.Lookup(username); taken && other.Number != number {
			return errNameTaken
		}
		a.Username = username
		return nil
	})
}

// Block adds somebody to somebody's list. Whether they exist is not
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

// SetLine gives an account an outside line, or takes it away with nil.
func (s *Accounts) SetLine(number string, line *LineAccount) error {
	return s.edit(number, func(a *Account) error { a.Line = line; return nil })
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
	if was != nil {
		delete(s.byEmail, was.Email)
		delete(s.byName, was.Username)
	}
	if a == nil {
		delete(s.byNumber, number)
	} else {
		s.byNumber[number], s.byEmail[a.Email], s.byName[a.Username] = a, a, a
	}
	return was
}

// newNumber picks one that nobody has. The caller holds changing.
func (s *Accounts) newNumber() (string, error) {
	for try := 0; try < 100; try++ {
		n, err := rand.Int(rand.Reader, big.NewInt(1000000))
		if err != nil {
			return "", err
		}
		number := fmt.Sprintf("%s%0*d", s.server, ownDigits, n.Int64())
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

// validUsername reports a name somebody can choose: 3 to 20 characters that are
// easy to type anywhere. It begins with a letter, so that it is never the number
// of somebody else, or looks like one of a telephone.
func validUsername(s string) bool {
	return len(s) >= 3 && len(s) <= 20 && s[0] >= 'a' && s[0] <= 'z' &&
		strings.Trim(s, "abcdefghijklmnopqrstuvwxyz0123456789_-") == ""
}

// validNumber reports what can be the number of an account, here or on another
// server: nine digits that do not begin with a zero.
func validNumber(s string) bool {
	return len(s) == serverDigits+ownDigits && s[0] != '0' && strings.Trim(s, "0123456789") == ""
}

// validID checks an id a client made up for a message: short, and without
// anything that cannot be seen.
func validID(s string) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] <= ' ' || s[i] > '~' {
			return false
		}
	}
	return true
}

// validDevice checks the id a device gave itself: hex, and long enough that
// two of them are never the same by accident.
func validDevice(s string) bool {
	return len(s) >= 16 && len(s) <= 64 && strings.Trim(s, "0123456789abcdef") == ""
}

// cleanEmail brings an email address to the one way it is written here. It
// takes a bare address only, because what it returns goes into the header of a
// mail.
func cleanEmail(s string) (string, bool) {
	s = strings.ToLower(strings.TrimSpace(s))
	if len(s) > 254 {
		return "", false
	}
	a, err := mail.ParseAddress(s)
	if err != nil || a.Address != s || a.Name != "" {
		return "", false
	}
	// Not an address in brackets, which would have a mail server connect to
	// wherever somebody wants.
	domain := s[strings.LastIndexByte(s, '@')+1:]
	return s, !strings.HasPrefix(domain, "[")
}

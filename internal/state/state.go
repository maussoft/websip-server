// Package state is what a restart would otherwise cost.
//
// Everything this server holds is memory: the accounts a browser handed over,
// the registrations standing on them, and the push subscriptions that are the
// only way to reach a telephone whose page is shut. A restart drops all three,
// and every phone goes quiet until somebody opens the page again. On a machine
// that gets deployed to, that is the difference between a telephone and a
// telephone that works on Tuesdays.
//
// So it is written down. One file, JSON, replaced atomically, mode 0600,
// rewritten every few minutes and once on the way out, so a crash costs what
// arrived since the last write rather than everything.
//
// The accounts are in it, which means the SIP passwords are in it. There is no
// way around that part: sending a REGISTER means answering a digest challenge,
// answering a digest challenge means having the password, and a server that
// has to register after a restart with nobody there to tell it anything has to
// have kept one.
//
// So the contents are encrypted, AES-256-GCM under a key of their own, with a
// fresh nonce on every write. What that is worth depends entirely on where the
// key is, and it is worth saying which is which. Against somebody who can read
// the directory, a key in the file next to it is decoration and this buys
// nothing. Against the state file turning up somewhere the key did not, which
// is a backup, a snapshot, an rsync or a support bundle, it is the difference
// between a credential leak and an opaque blob. Hand the key over through the
// environment instead, as systemd can from a TPM sealed credential, and the
// first case is covered too.
//
// Being an AEAD, it also means a state file that has been altered is refused
// rather than half believed, which a plain file could not tell you.
//
// There is no database here on purpose. This is a few kilobytes with no
// queries in it, read once at startup and rewritten on a timer, by one
// writer. A file is the right size of answer, and it keeps the dependency list
// empty, which is a stronger promise than merely having no cgo in it.
package state

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/mevdschee/websip-server/internal/push"
)

// version is the shape of what is inside. A file from a future build is left
// alone rather than half read: coming back to an older binary should cost the
// notifications until everybody visits again, not the file.
//
// A file with a switchboard in it is version 2. A build that only knows version
// 1 would read the phones out of it, not notice the accounts, and write them
// away five minutes later. A file without one is still written as version 1,
// so that going back costs nothing when there is nothing to lose.
const (
	version            = 1
	versionSwitchboard = 2
)

// magic marks an encrypted file and says which format it is, so that one
// written by a later build is refused rather than decrypted into nonsense. It
// is also the additional data the seal is bound to, which is what stops a file
// being passed off as a different format by rewriting its first ten bytes.
var magic = []byte("WSASSTATE1")

// nonceSize is what GCM wants, and a fresh one is drawn for every write.
const nonceSize = 12

// Phone is one browser as it survives a restart: which telephone it is, what
// it configured, when it was last seen, and where to notify it.
type Phone struct {
	ID       string              `json:"id"`
	Accounts string              `json:"accounts"`
	Seen     time.Time           `json:"seen"`
	Subs     []push.Subscription `json:"subscriptions,omitempty"`
}

// Contents is everything that is kept.
type Contents struct {
	Phones []Phone
	// Switchboard belongs to our own switchboard, which is the only thing that
	// knows what is in it. A server running without one has to hand back what
	// it was given: these are accounts, and nobody else has the passwords.
	Switchboard json.RawMessage
}

type contents struct {
	Version     int             `json:"version"`
	Written     string          `json:"written"`
	Phones      []Phone         `json:"phones"`
	Switchboard json.RawMessage `json:"switchboard,omitempty"`
}

// File is the state on disk, encrypted under key.
type File struct {
	path string
	aead cipher.AEAD
	log  *slog.Logger
	mu   sync.Mutex
}

// Open names the file and the key its contents are sealed under. It is not
// read or created here; a server with nowhere to write should still start, and
// say so.
func Open(path string, key []byte, log *slog.Logger) (*File, error) {
	if log == nil {
		log = slog.Default()
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("state: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("state: %w", err)
	}
	return &File{path: path, aead: aead, log: log}, nil
}

// Path is where the state is kept.
func (f *File) Path() string { return f.path }

// Load reads what was there. A file that is not there at all is a first run
// rather than a problem.
func (f *File) Load() (Contents, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	b, err := os.ReadFile(f.path)
	if os.IsNotExist(err) {
		return Contents{}, nil
	}
	if err != nil {
		return Contents{}, err
	}
	plain, err := f.open(b)
	if err != nil {
		return Contents{}, err
	}
	var c contents
	if err := json.Unmarshal(plain, &c); err != nil {
		return Contents{}, fmt.Errorf("state: %s is not readable: %w", f.path, err)
	}
	if c.Version != version && c.Version != versionSwitchboard {
		return Contents{}, fmt.Errorf("state: %s was written by version %d, this build reads up to %d",
			f.path, c.Version, versionSwitchboard)
	}
	return Contents{Phones: c.Phones, Switchboard: c.Switchboard}, nil
}

// Save replaces the file, or leaves the old one exactly as it was.
//
// The write goes to a temporary file beside it and is renamed over the top,
// which on any filesystem this runs on is atomic. Writing in place would mean
// a machine that lost power mid-write came back to half a file, and half a
// file here is every telephone silent rather than the last few minutes lost.
func (f *File) Save(c Contents) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	v := version
	if len(c.Switchboard) > 0 {
		v = versionSwitchboard
	}
	b, err := json.MarshalIndent(contents{
		Version:     v,
		Written:     time.Now().UTC().Format(time.RFC3339),
		Phones:      c.Phones,
		Switchboard: c.Switchboard,
	}, "", "  ")
	if err != nil {
		return err
	}
	sealed, err := f.seal(b)
	if err != nil {
		return err
	}

	dir := filepath.Dir(f.path)
	tmp, err := os.CreateTemp(dir, ".state-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name) // a no-op once the rename has taken it away

	// The accounts are in here, so it is never briefly world readable.
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(sealed); err != nil {
		tmp.Close()
		return err
	}
	// Fsync before the rename, or the rename can land ahead of the bytes.
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, f.path)
}

// seal encrypts one whole file: the marker, a fresh nonce, and the sealed
// contents. The marker is bound in as additional data, so it cannot be swapped
// for another format's without the seal failing.
func (f *File) seal(plain []byte) ([]byte, error) {
	nonce := make([]byte, nonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(magic)+nonceSize+len(plain)+f.aead.Overhead())
	out = append(out, magic...)
	out = append(out, nonce...)
	return f.aead.Seal(out, nonce, plain, magic), nil
}

// open is seal backwards, and says which of the several ways it can fail this
// was, because they mean different things: a key that has changed, a file from
// a later build, and a file somebody edited are three different conversations.
func (f *File) open(b []byte) ([]byte, error) {
	if !bytes.HasPrefix(b, magic) {
		if len(b) > 0 && b[0] == '{' {
			// Written before this was encrypted. It is read once and the next
			// write seals it, so an upgrade costs nothing and the plaintext
			// stops existing at the next tick.
			f.log.Warn("the state file is not encrypted; it will be on the next write",
				"path", f.path)
			return b, nil
		}
		return nil, fmt.Errorf("state: %s is not a state file this build wrote", f.path)
	}
	rest := b[len(magic):]
	if len(rest) < nonceSize+f.aead.Overhead() {
		return nil, fmt.Errorf("state: %s is too short to be one", f.path)
	}
	plain, err := f.aead.Open(nil, rest[:nonceSize], rest[nonceSize:], magic)
	if err != nil {
		return nil, fmt.Errorf("state: %s will not decrypt, so either the key has "+
			"changed or the file has", f.path)
	}
	return plain, nil
}

// ------------------------------------------------------------- the keeper --

// Every is how often the file is rewritten. It is a compromise with a crash:
// what is lost is whatever arrived since the last write, and five minutes of
// subscriptions is a handful of browsers having to visit again rather than all
// of them. It is not a setting, because there is no interesting answer to what
// it should be on one machine as against another.
const Every = 5 * time.Minute

// ErrStopped reports a write asked for after the last one.
var ErrStopped = errors.New("state: the server is stopping")

// Keeper writes the file on a timer, when asked to, and once more on the way
// out.
type Keeper struct {
	f       *File
	collect func() (Contents, error)
	every   time.Duration
	log     *slog.Logger

	// mu is held from collecting to having written. Otherwise of two writes at
	// once the one that looked first could land last, and undo the other.
	mu      sync.Mutex
	stopped bool

	quit chan struct{}
	done chan struct{}
}

// NewKeeper starts the writer. collect is asked for everything worth keeping,
// on the keeper's own goroutine, so it must not block.
func NewKeeper(f *File, collect func() (Contents, error), every time.Duration, log *slog.Logger) *Keeper {
	if log == nil {
		log = slog.Default()
	}
	if every <= 0 {
		every = Every
	}
	k := &Keeper{
		f: f, collect: collect, every: every, log: log,
		quit: make(chan struct{}),
		done: make(chan struct{}),
	}
	go k.run()
	return k
}

func (k *Keeper) run() {
	defer close(k.done)
	t := time.NewTicker(k.every)
	defer t.Stop()
	for {
		select {
		case <-k.quit:
			return
		case <-t.C:
			k.try()
		}
	}
}

// Write writes the file now, for what cannot wait for the timer.
func (k *Keeper) Write() error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.stopped {
		return ErrStopped
	}
	return k.save()
}

func (k *Keeper) save() error {
	c, err := k.collect()
	if err != nil {
		return err
	}
	return k.f.Save(c)
}

func (k *Keeper) try() {
	if err := k.Write(); err != nil {
		k.log.Error("could not write the state file", "path", k.f.Path(), "err", err)
	}
}

// Stop writes once more and waits for it. What is in memory at shutdown is
// newer than anything on disk, and a clean stop is the one moment that is
// certain to be worth keeping. Nothing is written through the keeper after it.
func (k *Keeper) Stop() {
	close(k.quit)
	<-k.done
	k.try()
	k.mu.Lock()
	k.stopped = true
	k.mu.Unlock()
}

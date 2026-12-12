// Package state is what a restart would otherwise cost.
//
// Everything this server holds is memory: the accounts it has minted and the
// registrations standing on them. A restart drops both, and every telephone
// that had one goes quiet with no way to get it back, because nobody wrote the
// password down anywhere: this server minted it and handed it over once.
//
// So it is written down. One file, JSON, replaced atomically, mode 0600,
// rewritten every few minutes and once on the way out, so a crash costs what
// arrived since the last write rather than everything.
//
// The accounts are in it, which means the SIP passwords are in it. There is no
// way around that part: answering a digest challenge means having the password
// on both sides of it.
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
// queries in it, read once at startup and rewritten on a timer, by one writer.
// A file is the right size of answer, and it keeps the dependency list empty.
package state

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// magic marks an encrypted file and says which format it is, so that one
// written by a later build is refused rather than decrypted into nonsense. It
// is also the additional data the seal is bound to, which is what stops a file
// being passed off as a different format by rewriting its first ten bytes.
var magic = []byte("WSACCTSTA1")

// nonceSize is what GCM wants, and a fresh one is drawn for every write.
const nonceSize = 12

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

// Load reads what was there into v. A file that is not there at all is a first
// run rather than a problem, and reports false.
//
// A file this build cannot read is moved aside to .unreadable rather than
// written over. Going back to an older binary for an afternoon should not
// destroy the accounts the newer one was holding, and an account lost here is
// lost for good: nobody else has the password.
func (f *File) Load(v any) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	b, err := os.ReadFile(f.path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	plain, err := f.open(b)
	if err == nil {
		err = json.Unmarshal(plain, v)
		if err != nil {
			err = fmt.Errorf("state: %s is not readable: %w", f.path, err)
		}
	}
	if err != nil {
		aside := f.path + ".unreadable"
		if renameErr := os.Rename(f.path, aside); renameErr == nil {
			return false, fmt.Errorf("%w; it has been moved to %s", err, aside)
		}
		return false, err
	}
	return true, nil
}

// Save replaces the file, or leaves the old one exactly as it was.
//
// The write goes to a temporary file beside it and is renamed over the top,
// which on any filesystem this runs on is atomic. Writing in place would mean
// a machine that lost power mid-write came back to half a file, and half a
// file here is every account gone rather than the last few minutes lost.
func (f *File) Save(v any) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	sealed, err := f.seal(b)
	if err != nil {
		return err
	}

	dir := filepath.Dir(f.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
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
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, f.path)
}

func (f *File) seal(plain []byte) ([]byte, error) {
	nonce := make([]byte, nonceSize)
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(magic)+nonceSize+len(plain)+f.aead.Overhead())
	out = append(out, magic...)
	out = append(out, nonce...)
	return f.aead.Seal(out, nonce, plain, magic), nil
}

func (f *File) open(b []byte) ([]byte, error) {
	if !bytes.HasPrefix(b, magic) {
		return nil, fmt.Errorf("state: %s was not written by this build", f.path)
	}
	body := b[len(magic):]
	if len(body) < nonceSize+f.aead.Overhead() {
		return nil, fmt.Errorf("state: %s is truncated", f.path)
	}
	plain, err := f.aead.Open(nil, body[:nonceSize], body[nonceSize:], magic)
	if err != nil {
		return nil, fmt.Errorf("state: %s will not decrypt: wrong key, or it was edited", f.path)
	}
	return plain, nil
}

// ------------------------------------------------------------- the keeper --

// Every is how often the file is rewritten. It is a compromise with a crash:
// what is lost is whatever arrived since the last write, and five minutes of
// minted accounts is a handful of telephones having to ask for a new one
// rather than all of them. It is not a setting, because there is no
// interesting answer to what it should be on one machine as against another.
const Every = 5 * time.Minute

// Keeper writes the file on a timer, and once more on the way out.
type Keeper struct {
	f       *File
	collect func() any
	dirty   func() bool
	clean   func()
	every   time.Duration
	log     *slog.Logger

	quit chan struct{}
	done chan struct{}
}

// NewKeeper starts the writer. collect is asked for everything worth keeping,
// on the keeper's own goroutine, so it must not block. dirty says whether
// anything has changed since the last write, so an idle server rewrites
// nothing; either may be nil, and a nil dirty means always write.
func NewKeeper(f *File, collect func() any, dirty func() bool, clean func(), every time.Duration, log *slog.Logger) *Keeper {
	if log == nil {
		log = slog.Default()
	}
	if every <= 0 {
		every = Every
	}
	k := &Keeper{
		f: f, collect: collect, dirty: dirty, clean: clean, every: every, log: log,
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
			k.write(false)
		}
	}
}

func (k *Keeper) write(force bool) {
	if !force && k.dirty != nil && !k.dirty() {
		return
	}
	if err := k.f.Save(k.collect()); err != nil {
		k.log.Error("could not write the state file", "path", k.f.Path(), "err", err)
		return
	}
	if k.clean != nil {
		k.clean()
	}
}

// Stop writes once more and waits for it. What is in memory at shutdown is
// newer than anything on disk, and a clean stop is the one moment that is
// certain to be worth keeping.
func (k *Keeper) Stop() {
	close(k.quit)
	<-k.done
	k.write(true)
}

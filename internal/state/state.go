// Package state is what has to survive a restart: the accounts, and how to
// notify the devices they are on. The accounts exist nowhere else.
//
// It is one file, JSON, replaced atomically, mode 0600, written before an
// account is confirmed to anybody, every few minutes, and once on the way out.
//
// The SIP passwords of the outside lines are in it. There is no way around that
// part: sending a REGISTER means answering a digest challenge, answering a
// digest challenge means having the password, and a server that has to register
// after a restart with nobody there to tell it anything has to have kept one.
//
// It is not encrypted. The server has to be able to read it by itself, so the key
// would be on the same machine, and whoever can read the one can read the other.
// What protects it is that nobody else may read the file. A copy of it, such as
// a backup, needs protection of its own.
//
// There is no database here on purpose. This is a few kilobytes with no
// queries in it, read once at startup and rewritten on a timer, by one
// writer. A file is the right size of answer, and it keeps the dependency list
// empty, which is a stronger promise than merely having no cgo in it.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Contents is everything that is kept.
type Contents struct {
	// Core is the accounts, with how to notify them. Only the server's main
	// program knows what is in it.
	Core json.RawMessage
}

type contents struct {
	Written string          `json:"written"`
	Core    json.RawMessage `json:"core,omitempty"`
}

// File is the state on disk.
type File struct {
	path string
	log  *slog.Logger
	mu   sync.Mutex
}

// Open names the file. It is not read or created here; a server with nowhere to
// write should still start, and say so.
func Open(path string, log *slog.Logger) *File {
	if log == nil {
		log = slog.Default()
	}
	return &File{path: path, log: log}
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
	var c contents
	if err := json.Unmarshal(b, &c); err != nil {
		return Contents{}, fmt.Errorf("state: %s is not readable: %w", f.path, err)
	}
	// Taking that for a first run would write over whatever it is.
	if len(c.Core) == 0 {
		return Contents{}, fmt.Errorf("state: there are no accounts in %s, not even an empty list", f.path)
	}
	return Contents{Core: c.Core}, nil
}

// Save replaces the file, or leaves the old one exactly as it was.
//
// The write goes to a temporary file beside it and is renamed over the top,
// which on any filesystem this runs on is atomic. Writing in place would mean
// a machine that lost power mid-write came back to half a file, and half a
// file here is every account gone.
func (f *File) Save(c Contents) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	b, err := json.MarshalIndent(contents{
		Written: time.Now().UTC().Format(time.RFC3339),
		Core:    c.Core,
	}, "", "  ")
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
	if _, err := tmp.Write(b); err != nil {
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

// ------------------------------------------------------------- the keeper --

// Every is how often the file is rewritten. It is a compromise with a crash:
// what is lost is whatever arrived since the last write that did not ask for one
// itself, and five minutes of subscriptions is a handful of browsers having to
// visit again rather than all of them. It is not a setting, because there is no interesting answer to what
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

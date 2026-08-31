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
// way around that and it is worth being plain about rather than dressing up:
// sending a REGISTER means answering a digest challenge, answering a digest
// challenge means having the password, and a server that has to register after
// a restart with nobody there to tell it anything has to have kept one.
// Encrypting the file would only move the question to where the key lives, and
// a key kept beside the thing it encrypts is decoration. So the file is 0600,
// it goes in the same place the signing key already does, and the honest
// summary is that this machine now holds the credentials.
//
// There is no database here on purpose. This is a few kilobytes with no
// queries in it, read once at startup and rewritten on a timer, by one
// writer. A file is the right size of answer, and it keeps the dependency list
// empty, which is a stronger promise than merely having no cgo in it.
package state

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/mevdschee/websocket-audio-server/internal/push"
)

// version is the shape of the file. A file from a future build is left alone
// rather than half read: coming back to an older binary should cost the
// notifications until everybody visits again, not the file.
const version = 1

// Phone is one browser as it survives a restart: which telephone it is, what
// it configured, when it was last seen, and where to notify it.
type Phone struct {
	ID       string              `json:"id"`
	Accounts string              `json:"accounts"`
	Seen     time.Time           `json:"seen"`
	Subs     []push.Subscription `json:"subscriptions,omitempty"`
}

type contents struct {
	Version int     `json:"version"`
	Written string  `json:"written"`
	Phones  []Phone `json:"phones"`
}

// File is the state on disk.
type File struct {
	path string
	log  *slog.Logger
	mu   sync.Mutex
}

// Open names the file. It is not read or created here; a server with nowhere
// to write should still start, and say so.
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
func (f *File) Load() ([]Phone, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	b, err := os.ReadFile(f.path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var c contents
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("state: %s is not readable: %w", f.path, err)
	}
	if c.Version != version {
		return nil, fmt.Errorf("state: %s was written by version %d, this build reads %d",
			f.path, c.Version, version)
	}
	return c.Phones, nil
}

// Save replaces the file, or leaves the old one exactly as it was.
//
// The write goes to a temporary file beside it and is renamed over the top,
// which on any filesystem this runs on is atomic. Writing in place would mean
// a machine that lost power mid-write came back to half a file, and half a
// file here is every telephone silent rather than the last few minutes lost.
func (f *File) Save(phones []Phone) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	b, err := json.MarshalIndent(contents{
		Version: version,
		Written: time.Now().UTC().Format(time.RFC3339),
		Phones:  phones,
	}, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')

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
// what is lost is whatever arrived since the last write, and five minutes of
// subscriptions is a handful of browsers having to visit again rather than all
// of them. It is not a setting, because there is no interesting answer to what
// it should be on one machine as against another.
const Every = 5 * time.Minute

// Keeper writes the file on a timer, and once more on the way out.
type Keeper struct {
	f       *File
	collect func() []Phone
	every   time.Duration
	log     *slog.Logger

	quit chan struct{}
	done chan struct{}
}

// NewKeeper starts the writer. collect is asked for everything worth keeping,
// on the keeper's own goroutine, so it must not block.
func NewKeeper(f *File, collect func() []Phone, every time.Duration, log *slog.Logger) *Keeper {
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
			k.write()
		}
	}
}

func (k *Keeper) write() {
	if err := k.f.Save(k.collect()); err != nil {
		k.log.Error("could not write the state file", "path", k.f.Path(), "err", err)
	}
}

// Stop writes once more and waits for it. What is in memory at shutdown is
// newer than anything on disk, and a clean stop is the one moment that is
// certain to be worth keeping.
func (k *Keeper) Stop() {
	close(k.quit)
	<-k.done
	k.write()
}

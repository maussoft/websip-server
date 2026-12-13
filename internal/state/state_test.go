package state

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func sample() Contents {
	return Contents{Core: json.RawMessage(`{"number":"482913","line":"\"Front desk\" <sip:1001:secret@pbx.example.com>"}`)}
}

// same compares what they say, however it is written down.
func same(t *testing.T, a, b json.RawMessage) bool {
	t.Helper()
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		t.Fatalf("not json: %q and %q", a, b)
	}
	return reflect.DeepEqual(x, y)
}

func TestItComesBackTheWayItWentIn(t *testing.T) {
	f := Open(filepath.Join(t.TempDir(), "state.json"), quiet())
	if err := f.Save(sample()); err != nil {
		t.Fatalf("save: %v", err)
	}
	got, err := f.Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if !same(t, got.Core, sample().Core) {
		t.Errorf("came back as %s", got.Core)
	}
}

// The accounts are in it, so it is never readable by anybody else.
func TestOnlyItsOwnerCanReadTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := Open(path, quiet()).Save(sample()); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("the state file is mode %o", perm)
	}
}

// A file that is not there is a first run, not a failure.
func TestAMissingFileIsAFirstRun(t *testing.T) {
	f := Open(filepath.Join(t.TempDir(), "nothing.json"), quiet())
	got, err := f.Load()
	if err != nil || got.Core != nil {
		t.Errorf("load gave %s, %v", got.Core, err)
	}
}

// Half a file is every account gone, so a write either replaces the whole
// thing or leaves the old one exactly as it was.
func TestSaveReplacesOrLeavesAlone(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	f := Open(path, quiet())
	if err := f.Save(sample()); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)

	// A directory that cannot be written to is the case that matters: the
	// temporary file cannot be created, and the good one must survive.
	if os.Geteuid() == 0 {
		t.Skip("root can write into a directory with no write bit")
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })

	if err := f.Save(Contents{}); err == nil {
		t.Error("saving into an unwritable directory reported success")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("the old file went: %v", err)
	}
	if string(after) != string(before) {
		t.Error("a failed write changed the file")
	}
	// And nothing was left lying around beside it.
	names, _ := filepath.Glob(filepath.Join(dir, ".state-*"))
	if len(names) != 0 {
		t.Errorf("a temporary file was left behind: %v", names)
	}
}

// Whatever it is, starting without the accounts and then saving is how they are
// lost.
func TestNonsenseIsRefused(t *testing.T) {
	f := Open(filepath.Join(t.TempDir(), "state.json"), quiet())
	for _, text := range []string{"", "{not json", `{"core":{"accounts":[`, "{}", "null"} {
		if err := os.WriteFile(f.Path(), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := f.Load(); err == nil {
			t.Errorf("%q was read anyway", text)
		}
	}
}

// The keeper writes on its timer, so a crash costs what arrived since the last
// one rather than everything, and writes once more on the way out because what
// is in memory then is the newest there is.
func TestTheKeeperWritesOnATimerAndOnceAtTheEnd(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	f := Open(path, quiet())

	// Counted from the keeper's own goroutine and read from this one.
	var asked atomic.Int32
	k := NewKeeper(f, func() (Contents, error) {
		asked.Add(1)
		return sample(), nil
	}, 30*time.Millisecond, quiet())

	time.Sleep(200 * time.Millisecond)
	ticks := asked.Load()
	if ticks < 2 {
		t.Fatalf("the timer produced %d writes in seven of its intervals", ticks)
	}
	got, err := f.Load()
	if err != nil || !same(t, got.Core, sample().Core) {
		t.Fatalf("while running: %s, %v", got.Core, err)
	}

	k.Stop()
	if asked.Load() <= ticks {
		t.Error("stopping did not write what was in memory")
	}
	// And nothing is written after it has stopped.
	settled := asked.Load()
	time.Sleep(150 * time.Millisecond)
	if asked.Load() != settled {
		t.Error("the keeper went on writing after it was stopped")
	}
}

// Five minutes is the cadence, and it is not a setting.
func TestTheCadenceIsFiveMinutes(t *testing.T) {
	if Every != 5*time.Minute {
		t.Errorf("the state is written every %v", Every)
	}
}

// Of two writes at once, the one that looked first must not land last.
func TestAWriteNeverUndoesANewerOne(t *testing.T) {
	f := Open(filepath.Join(t.TempDir(), "state.json"), quiet())
	var made atomic.Int64
	k := NewKeeper(f, func() (Contents, error) {
		n := made.Load()
		time.Sleep(time.Millisecond)
		return Contents{Core: json.RawMessage(strconv.FormatInt(n, 10))}, nil
	}, time.Hour, quiet())

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			mine := made.Add(1)
			if err := k.Write(); err != nil {
				t.Error(err)
				return
			}
			got, err := f.Load()
			if err != nil {
				t.Error(err)
				return
			}
			if n, _ := strconv.ParseInt(string(got.Core), 10, 64); n < mine {
				t.Errorf("%d was written, and the file says %d", mine, n)
			}
		}()
	}
	wg.Wait()
	k.Stop()
	if err := k.Write(); !errors.Is(err, ErrStopped) {
		t.Errorf("writing after the end got %v", err)
	}
}

package state

import (
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mevdschee/websocket-audio-server/internal/push"
)

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func sample() []Phone {
	var sub push.Subscription
	sub.Endpoint = "https://push.example.net/push/abc"
	sub.Keys.P256dh = "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4"
	sub.Keys.Auth = "BTBZMqHH6r4Tts7J_aSIgg"
	return []Phone{{
		ID:       "0123456789abcdef0123456789abcdef",
		Accounts: `"Front desk" <sip:1001:secret@pbx.example.com>`,
		Seen:     time.Now().Add(-time.Hour).Truncate(time.Second).UTC(),
		Subs:     []push.Subscription{sub},
	}}
}

func TestItComesBackTheWayItWentIn(t *testing.T) {
	f := Open(filepath.Join(t.TempDir(), "state.json"), quiet())
	want := sample()
	if err := f.Save(want); err != nil {
		t.Fatalf("save: %v", err)
	}
	got, err := f.Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d phones", len(got))
	}
	if got[0].ID != want[0].ID || got[0].Accounts != want[0].Accounts {
		t.Errorf("came back as %+v", got[0])
	}
	if !got[0].Seen.Equal(want[0].Seen) {
		t.Errorf("seen came back as %v, want %v", got[0].Seen, want[0].Seen)
	}
	if len(got[0].Subs) != 1 || got[0].Subs[0].Endpoint != want[0].Subs[0].Endpoint {
		t.Errorf("the subscription came back as %+v", got[0].Subs)
	}
}

// The accounts are in it, so it is never readable by anybody else, and never
// briefly readable on the way to not being.
func TestTheFileIsNotReadableByAnybodyElse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	f := Open(path, quiet())
	if err := f.Save(sample()); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("the state file is mode %o", perm)
	}
	// And the password really is in there, which is what the mode is for.
	b, _ := os.ReadFile(path)
	if !strings.Contains(string(b), "secret") {
		t.Error("the test is not testing what it thinks it is")
	}
}

// A file that is not there is a first run, not a failure.
func TestAMissingFileIsAFirstRun(t *testing.T) {
	f := Open(filepath.Join(t.TempDir(), "nothing.json"), quiet())
	got, err := f.Load()
	if err != nil || got != nil {
		t.Errorf("load gave %v, %v", got, err)
	}
}

// Half a file is every telephone silent, so a write either replaces the whole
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

	if err := f.Save(nil); err == nil {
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

// A file from a build that writes a different shape is left alone rather than
// half read, so going back to an older binary costs a visit and not the file.
func TestAFileFromAnotherVersionIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	b, _ := json.Marshal(map[string]any{"version": version + 1, "phones": sample()})
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path, quiet()).Load(); err == nil {
		t.Error("a file from another version was read anyway")
	}
}

func TestNonsenseIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	os.WriteFile(path, []byte("{not json"), 0o600)
	if _, err := Open(path, quiet()).Load(); err == nil {
		t.Error("a file that is not json was read anyway")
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
	k := NewKeeper(f, func() []Phone {
		asked.Add(1)
		return sample()
	}, 30*time.Millisecond, quiet())

	time.Sleep(200 * time.Millisecond)
	ticks := asked.Load()
	if ticks < 2 {
		t.Fatalf("the timer produced %d writes in seven of its intervals", ticks)
	}
	got, err := f.Load()
	if err != nil || len(got) != 1 {
		t.Fatalf("while running: %v, %v", got, err)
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

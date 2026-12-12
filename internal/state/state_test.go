package state

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mevdschee/websip-server/internal/push"
)

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// testKey is a key of the right size, so a test says what it means rather than
// generating one and hoping.
func testKey(fill byte) []byte {
	k := make([]byte, KeySize)
	for i := range k {
		k[i] = fill + byte(i)
	}
	return k
}

// open is Open with the errors turned into a failure, since every test here
// needs a working one.
func open(t *testing.T, path string, key []byte) *File {
	t.Helper()
	f, err := Open(path, key, quiet())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return f
}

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
	f := open(t, filepath.Join(t.TempDir(), "state.json"), testKey(1))
	want := sample()
	if err := f.Save(Contents{Phones: want}); err != nil {
		t.Fatalf("save: %v", err)
	}
	loaded, err := f.Load()
	got := loaded.Phones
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

// The accounts are in it, so it is never readable by anybody else, and the
// password never appears in it at all.
func TestTheFileGivesNothingAway(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	f := open(t, path, testKey(1))
	if err := f.Save(Contents{Phones: sample()}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("the state file is mode %o", perm)
	}

	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Not the password, and not the address it belongs to either.
	for _, giveaway := range []string{"secret", "pbx.example.com", "Front desk", "sip:"} {
		if strings.Contains(string(b), giveaway) {
			t.Errorf("%q is in the file in plain sight", giveaway)
		}
	}
	if !bytes.HasPrefix(b, magic) {
		t.Errorf("the file does not say what it is: %q", b[:min(len(b), 16)])
	}
}

// The key is what makes any of that worth anything, so the wrong one has to
// fail rather than produce something.
func TestTheWrongKeyWillNotOpenIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := open(t, path, testKey(1)).Save(Contents{Phones: sample()}); err != nil {
		t.Fatal(err)
	}
	if _, err := open(t, path, testKey(9)).Load(); err == nil {
		t.Fatal("another key opened it")
	}
	loaded, err := open(t, path, testKey(1)).Load()
	got := loaded.Phones
	if err != nil || len(got) != 1 {
		t.Fatalf("the right key gave %v, %v", got, err)
	}
}

// Being an AEAD, a file somebody edited is refused rather than half believed,
// which a plain file could not tell you.
func TestAnAlteredFileIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	f := open(t, path, testKey(1))
	if err := f.Save(Contents{Phones: sample()}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)

	// One bit, anywhere in it: in the marker, in the nonce, in the ciphertext.
	for _, at := range []int{2, len(magic) + 3, len(b) - 5} {
		altered := append([]byte(nil), b...)
		altered[at] ^= 0x01
		if err := os.WriteFile(path, altered, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := f.Load(); err == nil {
			t.Errorf("a file altered at byte %d was accepted", at)
		}
	}
}

// Every write draws a fresh nonce, so the same state twice is not the same
// bytes twice. Anybody watching the file would otherwise learn when it had
// actually changed.
func TestEveryWriteLooksDifferent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	f := open(t, path, testKey(1))
	if err := f.Save(Contents{Phones: sample()}); err != nil {
		t.Fatal(err)
	}
	first, _ := os.ReadFile(path)
	if err := f.Save(Contents{Phones: sample()}); err != nil {
		t.Fatal(err)
	}
	second, _ := os.ReadFile(path)
	if bytes.Equal(first, second) {
		t.Error("two writes of the same state produced the same bytes")
	}
}

// A file from before this was encrypted is read once and sealed on the next
// write, so an upgrade costs nothing and the plaintext stops existing.
func TestAPlaintextFileIsReadAndThenSealed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	plain, err := json.Marshal(contents{Version: version, Phones: sample()})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, plain, 0o600); err != nil {
		t.Fatal(err)
	}

	f := open(t, path, testKey(1))
	loaded, err := f.Load()
	got := loaded.Phones
	if err != nil {
		t.Fatalf("an older file was not readable: %v", err)
	}
	if len(got) != 1 || got[0].Accounts != sample()[0].Accounts {
		t.Fatalf("it read %+v", got)
	}
	if err := f.Save(loaded); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	if !bytes.HasPrefix(b, magic) {
		t.Error("the next write did not seal it")
	}
	if strings.Contains(string(b), "secret") {
		t.Error("the password is still in the file")
	}
}

// A file that is not there is a first run, not a failure.
// A file that is not there is a first run, not a failure.
func TestAMissingFileIsAFirstRun(t *testing.T) {
	f := open(t, filepath.Join(t.TempDir(), "nothing.json"), testKey(1))
	loaded, err := f.Load()
	got := loaded.Phones
	if err != nil || got != nil {
		t.Errorf("load gave %v, %v", got, err)
	}
}

// Half a file is every telephone silent, so a write either replaces the whole
// thing or leaves the old one exactly as it was.
func TestSaveReplacesOrLeavesAlone(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	f := open(t, path, testKey(1))
	if err := f.Save(Contents{Phones: sample()}); err != nil {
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

// A file from a build that writes a different shape is left alone rather than
// half read, so going back to an older binary costs a visit and not the file.
func TestAFileFromAnotherVersionIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	b, _ := json.Marshal(map[string]any{"version": versionSwitchboard + 1, "phones": sample()})
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := open(t, path, testKey(1)).Load(); err == nil {
		t.Error("a file from another version was read anyway")
	}
}

func TestNonsenseIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	os.WriteFile(path, []byte("{not json"), 0o600)
	if _, err := open(t, path, testKey(1)).Load(); err == nil {
		t.Error("a file that is not json was read anyway")
	}
}

// The keeper writes on its timer, so a crash costs what arrived since the last
// one rather than everything, and writes once more on the way out because what
// is in memory then is the newest there is.
func TestTheKeeperWritesOnATimerAndOnceAtTheEnd(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	f := open(t, path, testKey(1))

	// Counted from the keeper's own goroutine and read from this one.
	var asked atomic.Int32
	k := NewKeeper(f, func() (Contents, error) {
		asked.Add(1)
		return Contents{Phones: sample()}, nil
	}, 30*time.Millisecond, quiet())

	time.Sleep(200 * time.Millisecond)
	ticks := asked.Load()
	if ticks < 2 {
		t.Fatalf("the timer produced %d writes in seven of its intervals", ticks)
	}
	loaded, err := f.Load()
	got := loaded.Phones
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

// A build from before there was a switchboard refuses version 2 and moves it
// aside. Had it been written as version 1, that build would have read the
// phones, not noticed the accounts, and written them away.
func TestOnlyAFileWithAccountsInItIsTheNewVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	f := open(t, path, testKey(1))
	for _, c := range []struct {
		board string
		want  int
	}{{"", 1}, {`{"users":[]}`, 2}} {
		if err := f.Save(Contents{Phones: sample(), Switchboard: json.RawMessage(c.board)}); err != nil {
			t.Fatal(err)
		}
		b, _ := os.ReadFile(path)
		plain, err := f.open(b)
		if err != nil {
			t.Fatal(err)
		}
		var got struct{ Version int }
		json.Unmarshal(plain, &got)
		if got.Version != c.want {
			t.Errorf("with switchboard %q it is version %d, want %d", c.board, got.Version, c.want)
		}
		if _, err := f.Load(); err != nil {
			t.Errorf("it cannot read its own file back: %v", err)
		}
	}
}

// Of two writes at once, the one that looked first must not land last.
func TestAWriteNeverUndoesANewerOne(t *testing.T) {
	f := open(t, filepath.Join(t.TempDir(), "state.json"), testKey(1))
	var made atomic.Int64
	k := NewKeeper(f, func() (Contents, error) {
		n := made.Load()
		time.Sleep(time.Millisecond)
		return Contents{Switchboard: json.RawMessage(strconv.FormatInt(n, 10))}, nil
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
			if n, _ := strconv.ParseInt(string(got.Switchboard), 10, 64); n < mine {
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

package phone

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeMinter is the account service seen from a test: it hands back whatever
// line it was given, counts how often it was asked, and can be made to take
// its time so that two asks overlap.
type fakeMinter struct {
	line string
	err  error

	mu    sync.Mutex
	calls int
	names []string
	block chan struct{} // when set, Mint waits on it before answering
	asked chan struct{} // closed on the first ask, so a test can wait for it
	once  sync.Once
}

func (f *fakeMinter) Mint(ctx context.Context, name, _ string) (string, error) {
	f.mu.Lock()
	f.calls++
	f.names = append(f.names, name)
	block := f.block
	f.mu.Unlock()
	if f.asked != nil {
		f.once.Do(func() { close(f.asked) })
	}
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	if f.err != nil {
		return "", f.err
	}
	return f.line, nil
}

func (f *fakeMinter) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// mintBench is a manager and a switch, with nothing configured on the phone.
// The ordinary bench registers an account before handing itself over, which is
// the one thing these tests need not to have happened yet.
func mintBench(t *testing.T, rtpLow int, minter Minter) (*Manager, *testPBX) {
	t.Helper()
	level := slog.LevelWarn
	if testing.Verbose() {
		level = slog.LevelInfo
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	pbx := newTestPBX(t, "1001", "s3cret")
	m := New(Config{
		Audio:        AudioConfig{SampleRate: 48000, Channels: 1, FrameMs: 20, Bitrate: 16000},
		RTPLow:       rtpLow,
		RTPHigh:      rtpLow + 20,
		PingInterval: time.Minute,
		Minter:       minter,
		Logger:       log,
	})
	t.Cleanup(m.Shutdown)
	return m, pbx
}

// openPhone puts a page on the manager and waits for it to be greeted.
func openPhone(t *testing.T, m *Manager, id string) *fakeBrowser {
	t.Helper()
	b := newFakeBrowser()
	go m.Serve(id, b, "127.0.0.1")
	b.await(t, "hello", nil, 3*time.Second)
	return b
}

func TestATelephoneWithNoAccountIsGivenOne(t *testing.T) {
	// The whole point of the thing: a browser opens with nothing in its local
	// storage, and instead of a box asking for credentials it does not have,
	// it is handed a telephone number.
	minter := &fakeMinter{}
	m, pbx := mintBench(t, 41900, minter)
	minter.line = accountLine(pbx, "Minted")

	b := openPhone(t, m, testPhoneID)
	b.say(map[string]any{"type": "accounts", "config": ""})

	// The account has to reach the browser before anything else happens with
	// it. This server writes it nowhere, so a minted account that never got
	// saved is a number nobody can ever use again.
	got := b.await(t, "config", nil, 10*time.Second)
	text, _ := got["text"].(string)
	if text != minter.line {
		t.Fatalf("the browser was handed %q, want %q", text, minter.line)
	}
	if note, _ := got["note"].(string); note == "" {
		t.Error("the browser was given no reason for a line it did not ask for")
	}

	// And then it registers, which is what the account was for.
	state := b.account(t, "0", func(a map[string]any) bool {
		return a["state"] == "registered" || a["state"] == "failed" || a["state"] == "unreadable"
	}, 10*time.Second)
	if state["state"] != "registered" {
		t.Fatalf("the minted account did not register: %v", state)
	}
	select {
	case <-pbx.registered:
	case <-time.After(5 * time.Second):
		t.Fatal("the switch never saw the minted account register")
	}
	if got := minter.count(); got != 1 {
		t.Errorf("asked for %d accounts, want 1", got)
	}
}

func TestATelephoneThatHasAnAccountIsNotGivenAnother(t *testing.T) {
	minter := &fakeMinter{}
	m, pbx := mintBench(t, 41920, minter)
	minter.line = accountLine(pbx, "Minted")

	b := openPhone(t, m, testPhoneID)
	b.say(map[string]any{"type": "accounts", "config": accountLine(pbx, "Front desk")})
	b.account(t, "0", func(a map[string]any) bool { return a["state"] == "registered" }, 10*time.Second)

	if got := minter.count(); got != 0 {
		t.Errorf("a telephone that already had an account was given %d more", got)
	}
}

func TestASwitchedOffAccountIsStillAnAccount(t *testing.T) {
	// A line with a # in front of it is an account switched off, not an
	// absence of one. Minting over the top of it would give somebody who
	// deliberately turned their line off a second one they never asked for.
	minter := &fakeMinter{}
	m, pbx := mintBench(t, 41940, minter)
	minter.line = accountLine(pbx, "Minted")

	b := openPhone(t, m, testPhoneID)
	b.say(map[string]any{"type": "accounts", "config": "# " + accountLine(pbx, "Front desk")})
	b.account(t, "0", func(a map[string]any) bool { return a["enabled"] == false }, 10*time.Second)

	// Give the mint that must not happen time to happen.
	time.Sleep(300 * time.Millisecond)
	if got := minter.count(); got != 0 {
		t.Errorf("a switched off account was taken for no account, and %d were minted", got)
	}
}

// sawType reports whether a control message of this type was ever sent. The
// harness has await for something that must happen; this is for the tests
// about something that must not.
func sawType(b *fakeBrowser, typ string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, m := range b.control {
		if m["type"] == typ {
			return true
		}
	}
	return false
}

func TestAPhoneIsNotGivenAnAccountWhenThereIsNowhereToAsk(t *testing.T) {
	// The setting is off by default, and a server with no account service
	// behind it has to carry on exactly as it did before there was one.
	m, _ := mintBench(t, 41960, nil)
	b := openPhone(t, m, testPhoneID)
	b.say(map[string]any{"type": "accounts", "config": ""})

	// Give the thing that must not happen time to happen.
	time.Sleep(300 * time.Millisecond)
	if sawType(b, "config") {
		t.Error("a telephone was handed an account by a server with nowhere to get one")
	}
}

func TestAMintThatFailsIsSaidRatherThanSwallowed(t *testing.T) {
	minter := &fakeMinter{err: errors.New("the account server is not answering")}
	m, _ := mintBench(t, 41980, minter)

	b := openPhone(t, m, testPhoneID)
	b.say(map[string]any{"type": "accounts", "config": ""})

	note := b.await(t, "note", func(n map[string]any) bool {
		text, _ := n["text"].(string)
		return strings.Contains(text, "no account")
	}, 10*time.Second)
	if text, _ := note["text"].(string); !strings.Contains(text, "not answering") {
		t.Errorf("the note does not say what went wrong: %q", text)
	}
}

func TestATelephoneIsOnlyGivenOneAccountAtATime(t *testing.T) {
	// A browser that reconnects twice in quick succession would otherwise be
	// handed two accounts and keep the second, leaving the first registered to
	// a password no browser has.
	minter := &fakeMinter{
		block: make(chan struct{}),
		asked: make(chan struct{}),
	}
	m, pbx := mintBench(t, 42000, minter)
	minter.line = accountLine(pbx, "Minted")

	b := openPhone(t, m, testPhoneID)
	b.say(map[string]any{"type": "accounts", "config": ""})
	select {
	case <-minter.asked:
	case <-time.After(5 * time.Second):
		t.Fatal("the first ask never happened")
	}

	// A second ask while the first is still out.
	b.say(map[string]any{"type": "accounts", "config": ""})
	time.Sleep(200 * time.Millisecond)
	close(minter.block)

	b.await(t, "config", nil, 10*time.Second)
	if got := minter.count(); got != 1 {
		t.Errorf("two overlapping asks minted %d accounts, want 1", got)
	}
}

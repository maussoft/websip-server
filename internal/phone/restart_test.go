package phone

import (
	"log/slog"
	"os"
	"testing"
	"time"
)

// A restart is the case the state file exists for. The accounts come back
// registered with no browser attached, the switch sees them, and a call still
// arrives and is pushed at the handset, which is what a restart used to cost.
func TestAccountsComeBackAfterARestart(t *testing.T) {
	pusher := newFakePusher(true)
	bn := newBenchWith(t, testPhoneID, 42300, func(c *Config) {
		c.Park = time.Minute
		c.RingWait = 20 * time.Second
		c.Pusher = pusher
	})

	// What the state file would have been handed.
	saved := bn.m.Export()
	if len(saved) != 1 || saved[0].ID != testPhoneID {
		t.Fatalf("exported %+v", saved)
	}
	if saved[0].Accounts != bn.config {
		t.Errorf("the accounts came out as %q", saved[0].Accounts)
	}

	// The process goes away, taking every registration with it.
	bn.m.Shutdown()
	waitFor(t, 3*time.Second, func() bool { return !bn.m.holds(testPhoneID) })

	// And a new one starts, reads the file, and puts it all back.
	level := slog.LevelWarn
	if testing.Verbose() {
		level = slog.LevelInfo
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	next := New(Config{
		Audio:        AudioConfig{SampleRate: 48000, Channels: 1, FrameMs: 20, Bitrate: 16000},
		RTPLow:       42320,
		RTPHigh:      42340,
		PingInterval: time.Minute,
		Park:         time.Minute,
		RingWait:     20 * time.Second,
		Pusher:       pusher,
		Logger:       log,
	})
	t.Cleanup(next.Shutdown)
	bn.m = next

	before := bn.pbx.regs.Load()
	if !next.Restore(saved[0]) {
		t.Fatal("the phone was not brought back")
	}
	waitFor(t, 10*time.Second, func() bool { return bn.pbx.regs.Load() > before })

	// No browser is attached, so it is exactly where a parked phone would be.
	if !next.holds(testPhoneID) || !next.parked(testPhoneID) {
		t.Error("it did not come back parked")
	}
	if got := next.registrations(); got != 1 {
		t.Errorf("it came back with %d registrations", got)
	}

	// A call now arrives and is pushed, which is the whole point.
	bn.pbx.ring("call-after-a-restart", "0612345678")
	got := pusher.await(t, 5*time.Second)
	if got.phone != testPhoneID || got.number != "0612345678" || got.to != "Front desk" {
		t.Errorf("the handset was told %+v", got)
	}
	awaitStatus(t, bn, 180, 5*time.Second)

	// And opening the page finds the call still ringing.
	b := bn.reopen()
	call := b.await(t, "call", isCall("incoming"), 10*time.Second)
	if call["number"] != "0612345678" {
		t.Errorf("caller id: want 0612345678, got %v", call["number"])
	}
}

// A restart is not a reason to give a telephone more time than it had. One
// gone for longer than Park would not have been held, so it does not come
// back merely because it was written down.
func TestAPhoneGoneTooLongDoesNotComeBack(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	m := New(Config{
		RTPLow: 42360, RTPHigh: 42380,
		Park: time.Hour, Pusher: newFakePusher(true), Logger: quiet,
	})
	t.Cleanup(m.Shutdown)

	fresh := Saved{ID: testPhoneID, Accounts: `<sip:1@127.0.0.1:9>`, Seen: time.Now()}
	stale := Saved{ID: "fedcba9876543210", Accounts: `<sip:2@127.0.0.1:9>`,
		Seen: time.Now().Add(-2 * time.Hour)}
	empty := Saved{ID: "abcdef0123456789", Accounts: "   ", Seen: time.Now()}

	if !m.Restore(fresh) {
		t.Error("a phone seen a moment ago did not come back")
	}
	if m.Restore(stale) {
		t.Error("a phone gone for twice the park came back anyway")
	}
	if m.Restore(empty) {
		t.Error("a phone with no accounts came back")
	}
	// And the one that did come back is counting down what was left of its
	// park rather than starting a fresh one.
	if !m.parked(testPhoneID) {
		t.Error("the restored phone is not parked")
	}
	if m.Restore(fresh) {
		t.Error("restoring the same phone twice made two of it")
	}
}

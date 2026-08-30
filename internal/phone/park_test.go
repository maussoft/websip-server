package phone

import (
	"sync"
	"testing"
	"time"
)

// fakePusher stands in for the notifications: it says whether anybody is
// listening and records what it was asked to tell them.
type fakePusher struct {
	mu    sync.Mutex
	on    bool
	rings []ring
	woke  chan struct{}
}

type ring struct{ room, name, number string }

func newFakePusher(on bool) *fakePusher {
	return &fakePusher{on: on, woke: make(chan struct{}, 8)}
}

func (p *fakePusher) Subscribed(string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.on
}

func (p *fakePusher) Ring(room, name, number string) int {
	p.mu.Lock()
	p.rings = append(p.rings, ring{room, name, number})
	on := p.on
	p.mu.Unlock()
	select {
	case p.woke <- struct{}{}:
	default:
	}
	if on {
		return 1
	}
	return 0
}

func (p *fakePusher) await(t *testing.T, d time.Duration) ring {
	t.Helper()
	select {
	case <-p.woke:
	case <-time.After(d):
		t.Fatalf("nothing was pushed within %v", d)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.rings[len(p.rings)-1]
}

func (p *fakePusher) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.rings)
}

// parked reports whether the manager is still holding a line for a room.
func (m *Manager) parked(room string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	l := m.lines[room]
	return l != nil && l.owner == ""
}

func (m *Manager) holds(room string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lines[room] != nil
}

// awaitStatus waits for the phone to answer one of the switch's INVITEs.
func awaitStatus(t *testing.T, bn *bench, want int, d time.Duration) {
	t.Helper()
	deadline := time.After(d)
	var seen []int
	for {
		select {
		case code := <-bn.pbx.statuses:
			if code == want {
				return
			}
			seen = append(seen, code)
		case <-deadline:
			t.Fatalf("no %d within %v; saw %v", want, d, seen)
		}
	}
}

// A page that closes takes its line with it when there is nobody to notify:
// keeping a registration alive to ring an empty room is worse than useless,
// because the caller waits for it.
func TestTheLineGoesWhenThereIsNobodyToWake(t *testing.T) {
	pusher := newFakePusher(false)
	bn := newBenchWith(t, "quiet-room", 41600, func(c *Config) {
		c.Park = time.Minute
		c.Pusher = pusher
	})

	bn.b.Close(0, "")
	waitFor(t, 3*time.Second, func() bool { return !bn.m.holds("quiet-room") })
}

// The line outliving the page is the whole point: the registration stands, so
// the call still arrives, and the handset is notified to come and take it.
func TestAHeldLineRingsAPageThatIsGone(t *testing.T) {
	pusher := newFakePusher(true)
	bn := newBenchWith(t, "held-room", 41700, func(c *Config) {
		c.Park = time.Minute
		c.RingWait = 20 * time.Second
		c.Pusher = pusher
	})

	bn.b.Close(0, "")
	waitFor(t, 3*time.Second, func() bool { return bn.m.parked("held-room") })

	bn.pbx.ring("call-to-a-closed-page", "0612345678")

	// The caller id travels with the notification, because a notice saying
	// only that something is ringing is not worth putting on a screen.
	got := pusher.await(t, 5*time.Second)
	if got.room != "held-room" || got.number != "0612345678" || got.name != "Test Caller" {
		t.Errorf("the handset was told %+v", got)
	}

	// And the caller hears ringback rather than being turned away, which is
	// what buys the time for somebody to pick the telephone up.
	awaitStatus(t, bn, 180, 5*time.Second)

	// Opening the page takes the line back and finds the call still ringing.
	b := bn.reopen()
	b.await(t, "peer-join", nil, 10*time.Second)
	info := b.await(t, "peer-info", nil, 5*time.Second)
	if info["number"] != "0612345678" {
		t.Errorf("caller id: want 0612345678, got %v", info["number"])
	}
	b.await(t, "peer-state", func(m map[string]any) bool { return m["active"] == true }, 5*time.Second)

	if !bn.m.holds("held-room") || bn.m.parked("held-room") {
		t.Error("the line was not taken back by the page that came home")
	}
}

// A caller listening to ringback nobody is going to answer should be told so,
// rather than left holding a line that is never picked up.
func TestAHeldCallIsGivenUpInTheEnd(t *testing.T) {
	pusher := newFakePusher(true)
	bn := newBenchWith(t, "unanswered-room", 41800, func(c *Config) {
		c.Park = time.Minute
		c.RingWait = 500 * time.Millisecond
		c.Pusher = pusher
	})

	bn.b.Close(0, "")
	waitFor(t, 3*time.Second, func() bool { return bn.m.parked("unanswered-room") })

	bn.pbx.ring("call-nobody-takes", "0612345678")
	pusher.await(t, 5*time.Second)
	awaitStatus(t, bn, 180, 5*time.Second)
	awaitStatus(t, bn, 480, 5*time.Second)

	// The line is free again, so the next call is not told the phone is busy.
	bn.pbx.ring("call-after-the-wait", "0698765432")
	awaitStatus(t, bn, 180, 5*time.Second)
	if pusher.count() < 2 {
		t.Error("the second call did not wake anybody")
	}
}

// A page that is open is notified too. On a handset the page is asleep within
// seconds of not being on screen, and a sleeping page cannot make a sound.
func TestAnOpenPageIsNotifiedAsWell(t *testing.T) {
	pusher := newFakePusher(true)
	bn := newBenchWith(t, "awake-room", 41900, func(c *Config) {
		c.Park = time.Minute
		c.Pusher = pusher
	})

	bn.pbx.ring("call-to-an-open-page", "0612345678")
	bn.b.await(t, "peer-join", nil, 5*time.Second)
	if got := pusher.await(t, 5*time.Second); got.number != "0612345678" {
		t.Errorf("the handset was told %+v", got)
	}
}

// The account belongs to the browser that handed it over. Somebody else
// opening the call URL while the line is parked must not switch it off, or a
// shared call URL becomes a way to take a telephone off the hook.
func TestAGuestDoesNotHangUpAParkedLine(t *testing.T) {
	pusher := newFakePusher(true)
	bn := newBenchWith(t, "guest-room", 42000, func(c *Config) {
		c.Park = time.Minute
		c.Pusher = pusher
	})

	bn.b.Close(0, "")
	waitFor(t, 3*time.Second, func() bool { return bn.m.parked("guest-room") })

	guest := newFakeBrowser()
	go bn.h.Serve("guest-room", "1111222233334444", guest)
	guest.await(t, "hello", nil, 3*time.Second)
	guest.say(map[string]any{"type": "sip-configure", "sip": Settings{Enabled: false}})
	guest.await(t, "sip-status", func(m map[string]any) bool { return m["state"] == "off" }, 5*time.Second)

	if !bn.m.holds("guest-room") {
		t.Fatal("a guest with no account of their own switched the line off")
	}
	// And the line still works: the call reaches the room the guest is in.
	bn.pbx.ring("call-with-a-guest-in-the-room", "0612345678")
	guest.await(t, "peer-join", nil, 5*time.Second)
}

// waitFor polls a condition, because what it is waiting for happens on another
// goroutine and there is nothing to receive from.
func waitFor(t *testing.T, d time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("the condition was still not true after %v", d)
}

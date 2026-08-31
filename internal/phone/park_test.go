package phone

import (
	"testing"
	"time"
)

// A page that closes takes its accounts with it when there is nobody to
// notify: keeping a registration alive to ring a page that is never going to
// open is worse than useless, because the caller waits for it.
func TestTheAccountsGoWhenThereIsNobodyToWake(t *testing.T) {
	pusher := newFakePusher(false)
	bn := newBenchWith(t, testPhoneID, 41400, func(c *Config) {
		c.Park = time.Minute
		c.Pusher = pusher
	})

	bn.b.Close(0, "")
	waitFor(t, 3*time.Second, func() bool { return !bn.m.holds(testPhoneID) })
}

// The registrations outliving the page is the whole point: the call still
// arrives, and the handset is notified to come and take it. The notification
// says which line rang, because a person with several of them needs to know
// before they decide whether to answer.
func TestHeldAccountsRingAPageThatIsGone(t *testing.T) {
	pusher := newFakePusher(true)
	bn := newBenchWith(t, testPhoneID, 41420, func(c *Config) {
		c.Park = time.Minute
		c.RingWait = 20 * time.Second
		c.Pusher = pusher
	})

	bn.b.Close(0, "")
	waitFor(t, 3*time.Second, func() bool { return bn.m.parked(testPhoneID) })

	bn.pbx.ring("call-to-a-closed-page", "0612345678")

	got := pusher.await(t, 5*time.Second)
	if got.phone != testPhoneID || got.number != "0612345678" {
		t.Errorf("the handset was told %+v", got)
	}
	// Who it is from, and which of this telephone's lines it came in on.
	if got.name != "Test Caller" || got.to != "Front desk" {
		t.Errorf("the notification said from %q to %q", got.name, got.to)
	}

	// And the caller hears ringback rather than being turned away, which is
	// what buys the time for somebody to pick the telephone up.
	awaitStatus(t, bn, 180, 5*time.Second)

	// Opening the page finds the call still ringing.
	b := bn.reopen()
	call := b.await(t, "call", isCall("incoming"), 10*time.Second)
	if call["number"] != "0612345678" {
		t.Errorf("caller id: want 0612345678, got %v", call["number"])
	}
	if call["label"] != "Front desk" {
		t.Errorf("account: want Front desk, got %v", call["label"])
	}
	if !bn.m.holds(testPhoneID) || bn.m.parked(testPhoneID) {
		t.Error("the accounts were not taken back by the page that came home")
	}
}

// A caller listening to ringback nobody is going to answer should be told so,
// rather than left holding a line that is never picked up.
func TestAHeldCallIsGivenUpInTheEnd(t *testing.T) {
	pusher := newFakePusher(true)
	bn := newBenchWith(t, testPhoneID, 41440, func(c *Config) {
		c.Park = time.Minute
		c.RingWait = 500 * time.Millisecond
		c.Pusher = pusher
	})

	bn.b.Close(0, "")
	waitFor(t, 3*time.Second, func() bool { return bn.m.parked(testPhoneID) })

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
	bn := newBenchWith(t, testPhoneID, 41460, func(c *Config) {
		c.Park = time.Minute
		c.Pusher = pusher
	})

	bn.pbx.ring("call-to-an-open-page", "0612345678")
	bn.b.await(t, "call", isCall("incoming"), 5*time.Second)
	if got := pusher.await(t, 5*time.Second); got.number != "0612345678" {
		t.Errorf("the handset was told %+v", got)
	}
}

// A phone whose accounts nobody came back for gives them up, so a registrar is
// not left sending calls at a process that has stopped answering.
func TestParkedAccountsAreGivenUpInTheEnd(t *testing.T) {
	pusher := newFakePusher(true)
	bn := newBenchWith(t, testPhoneID, 41480, func(c *Config) {
		c.Park = 300 * time.Millisecond
		c.Pusher = pusher
	})

	bn.b.Close(0, "")
	waitFor(t, 5*time.Second, func() bool { return !bn.m.holds(testPhoneID) })
}

// A parked phone is held only because a notification can bring it back, so the
// last subscription going away ends it there and then, rather than at the end
// of a park now measured in months.
func TestLosingTheLastSubscriptionGivesTheAccountsUp(t *testing.T) {
	pusher := newFakePusher(true)
	bn := newBenchWith(t, testPhoneID, 41520, func(c *Config) {
		c.Park = time.Hour
		c.Pusher = pusher
	})

	bn.b.Close(0, "")
	waitFor(t, 3*time.Second, func() bool { return bn.m.parked(testPhoneID) })

	// The notifications are switched off, or the push service says the browser
	// behind them is gone. Either way there is nothing left to wake.
	pusher.stop()
	bn.m.Unsubscribed(testPhoneID)

	waitFor(t, 3*time.Second, func() bool { return !bn.m.holds(testPhoneID) })
	if got := bn.m.registrations(); got != 0 {
		t.Errorf("the registration is still standing: %d", got)
	}
}

// One that resubscribed in the meantime keeps everything. From here a handset
// that has just come back looks exactly like one that has stopped answering,
// and the store is what tells them apart.
func TestAResubscribedPhoneKeepsItsAccounts(t *testing.T) {
	pusher := newFakePusher(true)
	bn := newBenchWith(t, testPhoneID, 41540, func(c *Config) {
		c.Park = time.Hour
		c.Pusher = pusher
	})

	bn.b.Close(0, "")
	waitFor(t, 3*time.Second, func() bool { return bn.m.parked(testPhoneID) })

	bn.m.Unsubscribed(testPhoneID)
	if !bn.m.parked(testPhoneID) {
		t.Error("a phone that is still subscribed lost its accounts")
	}
}

// And a page that is open is left alone whatever the notifications are doing:
// there is a socket to ring on the other end of it.
func TestLosingASubscriptionLeavesAnOpenPageAlone(t *testing.T) {
	pusher := newFakePusher(true)
	bn := newBenchWith(t, testPhoneID, 41560, func(c *Config) {
		c.Park = time.Hour
		c.Pusher = pusher
	})

	pusher.stop()
	bn.m.Unsubscribed(testPhoneID)
	if !bn.m.holds(testPhoneID) || bn.m.parked(testPhoneID) {
		t.Error("an open page lost its accounts")
	}
}

// Opening the same phone in a second tab takes it over rather than running two
// of them, because there is one set of registrations behind it.
func TestOpeningThePhoneTwiceTakesItOver(t *testing.T) {
	bn := newBench(t, testPhoneID, 41500)
	first := bn.b

	second := bn.open()
	second.say(map[string]any{"type": "accounts", "config": bn.config})
	second.account(t, "0", func(a map[string]any) bool { return a["state"] == "registered" }, 5*time.Second)

	select {
	case <-first.closed:
	case <-time.After(3 * time.Second):
		t.Fatal("the first connection was left open")
	}
	if !bn.m.holds(testPhoneID) {
		t.Error("the phone went away when its second tab opened")
	}
}

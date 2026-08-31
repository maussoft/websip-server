package phone

import (
	"testing"
	"time"
)

// The whole point. Two browsers given the same credentials share one
// registration, so the switch holds one binding rather than two racing ones,
// and neither can take the other's calls away.
func TestTwoBrowsersShareOneRegistration(t *testing.T) {
	bn := newBench(t, testPhoneID, 42100)
	second := bn.join("fedcba9876543210", "Mobile")

	waitFor(t, 3*time.Second, func() bool { return bn.m.registrations() == 1 })
	if got := bn.pbx.bindings(); got != 1 {
		t.Errorf("the switch was asked to hold %d bindings, want 1", got)
	}

	// Each browser keeps its own name for it, and both are told they are
	// sharing, because somebody who did not expect to be should be able to see
	// that they are.
	mine := bn.b.account(t, "0", func(a map[string]any) bool { return a["shared"] != nil }, 5*time.Second)
	theirs := second.account(t, "0", func(a map[string]any) bool { return a["shared"] != nil }, 5*time.Second)
	if mine["name"] != "Front desk" || theirs["name"] != "Mobile" {
		t.Errorf("the names came back as %v and %v", mine["name"], theirs["name"])
	}
	if mine["shared"] != float64(2) || theirs["shared"] != float64(2) {
		t.Errorf("shared came back as %v and %v", mine["shared"], theirs["shared"])
	}
	if mine["state"] != "registered" || theirs["state"] != "registered" {
		t.Errorf("states are %v and %v", mine["state"], theirs["state"])
	}
}

// And a call on it rings both of them, which is what the shared registration
// was for.
func TestACallRingsEveryBrowserOnTheAccount(t *testing.T) {
	bn := newBench(t, testPhoneID, 42120)
	second := bn.join("fedcba9876543210", "Mobile")
	waitFor(t, 3*time.Second, func() bool { return bn.m.registrations() == 1 })

	bn.pbx.ring("rings-everywhere", "0612345678")

	for name, b := range map[string]*fakeBrowser{"the first": bn.b, "the second": second} {
		got := b.await(t, "call", isCall("incoming"), 5*time.Second)
		if got["number"] != "0612345678" {
			t.Errorf("%s browser was told %v", name, got["number"])
		}
	}
	// Each is told the account by the name it gave it.
	first := bn.b.await(t, "call", isCall("incoming"), time.Second)
	other := second.await(t, "call", isCall("incoming"), time.Second)
	if first["label"] != "Front desk" || other["label"] != "Mobile" {
		t.Errorf("labels came back as %v and %v", first["label"], other["label"])
	}
}

// One of them answers and the other stops ringing, rather than both being left
// on a call only one of them has.
func TestTheFirstToAnswerGetsTheCall(t *testing.T) {
	bn := newBench(t, testPhoneID, 42140)
	second := bn.join("fedcba9876543210", "Mobile")
	waitFor(t, 3*time.Second, func() bool { return bn.m.registrations() == 1 })

	bn.pbx.ring("first-wins", "0612345678")
	bn.b.await(t, "call", isCall("incoming"), 5*time.Second)
	second.await(t, "call", isCall("incoming"), 5*time.Second)

	mark := second.mark()
	bn.b.say(map[string]any{"type": "answer"})
	bn.b.await(t, "call", isCall("up"), 5*time.Second)

	got := second.awaitFrom(t, mark, "call", isCall("idle"), 5*time.Second)
	if got["detail"] != "answered on another device" {
		t.Errorf("the browser that lost was told %q", got["detail"])
	}

	// And the one that lost can still be dialled from, once the call is over.
	bn.b.say(map[string]any{"type": "hangup"})
	waitFor(t, 5*time.Second, func() bool {
		return bn.m.lineFor(t).busy() == false
	})
	mark = second.mark()
	second.say(map[string]any{"type": "dial", "account": "0", "target": "0201234567"})
	second.awaitFrom(t, mark, "call", isCall("up"), 10*time.Second)
}

// A browser that is already on a call is not rung by the next one; the others
// still are, and the caller is only refused when nobody at all is free.
func TestABusyBrowserIsPassedOver(t *testing.T) {
	bn := newBench(t, testPhoneID, 42160)
	second := bn.join("fedcba9876543210", "Mobile")
	waitFor(t, 3*time.Second, func() bool { return bn.m.registrations() == 1 })

	bn.b.say(map[string]any{"type": "dial", "account": "0", "target": "0201234567"})
	bn.b.await(t, "call", isCall("up"), 10*time.Second)

	// The line is on a call, so a second one arriving is refused outright:
	// one registration carries one call, however many browsers are on it.
	mark := second.mark()
	bn.pbx.ring("second-call", "0698765432")
	awaitStatus(t, bn, 486, 5*time.Second)
	time.Sleep(200 * time.Millisecond)
	second.mu.Lock()
	defer second.mu.Unlock()
	for _, m := range second.control[mark:] {
		if m["type"] == "call" && m["state"] == "incoming" {
			t.Fatal("the free browser was rung for a call the line had refused")
		}
	}
}

// Switching an account off on one browser takes that browser out of the ring
// and leaves the registration standing for the other, which is what a logout
// on a shared line has to do.
func TestSwitchingAnAccountOffOnOneBrowser(t *testing.T) {
	bn := newBench(t, testPhoneID, 42180)
	second := bn.join("fedcba9876543210", "Mobile")
	waitFor(t, 3*time.Second, func() bool { return bn.m.registrations() == 1 })

	// A commented out line is an account switched off, which is how baresip's
	// own accounts file says it.
	bn.b.say(map[string]any{"type": "accounts", "config": "# " + bn.config})
	off := bn.b.account(t, "0", func(a map[string]any) bool { return a["enabled"] == false }, 5*time.Second)
	if off["state"] != "off" {
		t.Errorf("a switched off account reads %v", off["state"])
	}
	if off["name"] != "Front desk" {
		t.Errorf("it stopped being called anything: %v", off["name"])
	}

	// The registration is still up for the browser that kept it.
	waitFor(t, 3*time.Second, func() bool { return bn.m.registrations() == 1 })
	second.account(t, "0", func(a map[string]any) bool {
		return a["state"] == "registered" && a["shared"] == nil
	}, 5*time.Second)

	// And a call now rings only the one that is still on it.
	mark := bn.b.mark()
	bn.pbx.ring("only-the-mobile", "0612345678")
	second.await(t, "call", isCall("incoming"), 5*time.Second)
	time.Sleep(300 * time.Millisecond)
	bn.b.mu.Lock()
	for _, m := range bn.b.control[mark:] {
		if m["type"] == "call" && m["state"] == "incoming" {
			bn.b.mu.Unlock()
			t.Fatal("the browser that switched the account off was rung anyway")
		}
	}
	bn.b.mu.Unlock()
}

// Switching it off everywhere gives the registration up, which is what makes
// it a logout rather than a mute.
func TestSwitchingItOffEverywhereEndsTheRegistration(t *testing.T) {
	bn := newBench(t, testPhoneID, 42200)
	second := bn.join("fedcba9876543210", "Mobile")
	waitFor(t, 3*time.Second, func() bool { return bn.m.registrations() == 1 })

	bn.b.say(map[string]any{"type": "accounts", "config": "# " + bn.config})
	second.say(map[string]any{"type": "accounts",
		"config": "# " + accountLine(bn.pbx, "Mobile")})

	waitFor(t, 5*time.Second, func() bool { return bn.m.registrations() == 0 })
}

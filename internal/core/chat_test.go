package core

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
)

func say(to, msg, text string) map[string]any {
	return map[string]any{"type": "message", "to": to, "msg": msg, "text": text}
}

func received(to, msg string) map[string]any {
	return map[string]any{"type": "received", "to": to, "msg": msg}
}

// hint sends something that is not answered.
func (c *client) hint(m map[string]any) {
	c.t.Helper()
	b, _ := json.Marshal(m)
	c.in <- b
}

func (n *notifier) messages() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string{}, n.wrote...)
}

// waits has from write to somebody who is not there.
func (c *client) waits(to, msg string) {
	c.t.Helper()
	c.ok(say(to, msg, "hello"))
	c.expect(map[string]any{"type": "waiting", "to": to, "msg": msg})
}

func TestAMessageArrivesAndIsConfirmed(t *testing.T) {
	p := newParty(t)
	p.alice.ok(say(p.bob.number, "m1", "hello"))
	p.bob.expect(map[string]any{"type": "message", "from": p.alice.number, "name": "Alice", "msg": "m1", "text": "hello"})
	p.alice.quiet() // passing it on is not delivering it
	p.bob.ok(received(p.alice.number, "m1"))
	p.alice.expect(map[string]any{"type": "received", "from": p.bob.number, "msg": "m1"})

	p.bob.hint(map[string]any{"type": "typing", "to": p.alice.number})
	p.alice.expect(map[string]any{"type": "typing", "from": p.bob.number})
	p.bob.quiet()
	p.drop(p.bob)
	if got := p.n.messages(); len(got) != 0 {
		t.Errorf("notified %v about what was read", got)
	}
}

func TestAMessageWaitsWithTheSender(t *testing.T) {
	p := newParty(t)
	p.drop(p.bob)
	p.alice.waits(p.bob.number, "m1")
	p.alice.waits(p.bob.number, "m2")
	want := p.bob.device + ": Alice " + p.alice.number
	if got := p.n.messages(); len(got) != 1 || got[0] != want {
		t.Errorf("notified %v, want once %q", got, want)
	}

	p.back(p.bob)
	p.alice.expect(map[string]any{"type": "ready", "number": p.bob.number})
	p.bob.quiet() // the server has nothing to give them
	p.alice.ok(say(p.bob.number, "m1", "hello"))
	p.bob.expect(map[string]any{"type": "message", "msg": "m1"})
	if len(p.waiting) != 0 {
		t.Errorf("still remembers %v", p.waiting)
	}
}

func TestClosingTheChatForgetsWhatWaits(t *testing.T) {
	p := newParty(t)
	p.drop(p.bob)
	p.alice.waits(p.bob.number, "m1")
	p.alice.ok(map[string]any{"type": "forget", "to": p.bob.number})
	if len(p.waiting) != 0 {
		t.Errorf("still remembers %v", p.waiting)
	}
	p.back(p.bob)
	p.alice.quiet()
}

// A connection can be gone before anybody notices. What was sent into it was
// not read.
func TestWhatWasNotConfirmedIsWaitingAgain(t *testing.T) {
	p := newParty(t)
	p.alice.ok(say(p.bob.number, "m1", "hello"))
	p.bob.expect(map[string]any{"type": "message"})
	p.back(p.bob) // the old connection was still there
	p.alice.expect(map[string]any{"type": "ready", "number": p.bob.number})

	p.alice.ok(say(p.bob.number, "m1", "hello"))
	p.bob.expect(map[string]any{"type": "message"})
	p.drop(p.bob)
	if got := p.n.messages(); len(got) != 1 {
		t.Errorf("notified %v", got)
	}
	p.back(p.bob)
	p.alice.expect(map[string]any{"type": "ready", "number": p.bob.number})
}

func TestToSomebodyWhoIsBlockedTheOtherIsOffline(t *testing.T) {
	p := newParty(t)
	p.bob.ok(map[string]any{"type": "block", "number": p.alice.number})
	p.alice.waits(p.bob.number, "m1")
	p.alice.hint(map[string]any{"type": "typing", "to": p.bob.number})
	p.bob.quiet()
	p.drop(p.bob)
	p.back(p.bob)
	p.alice.quiet()
	if got := p.n.messages(); len(got) != 0 {
		t.Errorf("notified %v", got)
	}
	p.bob.ok(map[string]any{"type": "unblock", "number": p.alice.number})
	p.alice.expect(map[string]any{"type": "ready", "number": p.bob.number})
}

func TestWaitingMessagesStayOnTheOldDevice(t *testing.T) {
	p := newParty(t)
	p.drop(p.bob)
	p.alice.waits(p.bob.number, "m1")
	c := p.connect()
	move := login(p.alice.number, p.alice.key, "cccccccccccccccc")
	move["move"] = true
	c.ok(move)
	p.back(p.bob)
	c.quiet()
}

func TestADeletedAccountHasNothingWaiting(t *testing.T) {
	p := newParty(t)
	p.drop(p.bob)
	p.alice.waits(p.bob.number, "m1")
	p.alice.ok(map[string]any{"type": "delete", "key": p.alice.key})
	p.alice.ended()
	if len(p.waiting) != 0 {
		t.Errorf("still remembers %v", p.waiting)
	}
}

func TestMessagesThatAreRefused(t *testing.T) {
	p := newParty(t)
	to := p.bob.number
	unknown := "100000"
	for unknown == to || unknown == p.alice.number {
		unknown = "100001"
	}
	p.alice.refused("number", say(unknown, "m1", "hello"))
	for _, m := range []map[string]any{
		say("", "m1", "hello"), say(p.alice.number, "m1", "hello"), say(to, "", "hello"),
		say(to, strings.Repeat("m", 65), "hello"), say(to, "m 1", "hello"),
		say(to, "m1", ""), say(to, "m1", strings.Repeat("é", 2001)),
	} {
		p.alice.refused("invalid", m)
	}
	p.alice.ok(say(to, "m1", strings.Repeat("é", 2000)))
	p.bob.next()

	limited := false
	for i := 0; i < 70 && !limited; i++ {
		limited = p.alice.ask(say(to, "m", "hello"))["code"] == "limit"
		if !limited {
			p.bob.next()
		}
	}
	if !limited {
		t.Error("there is no end to it")
	}
}

func TestTheTextIsNotInTheLog(t *testing.T) {
	var log bytes.Buffer
	b := newBench(t, func(c *Config) {
		c.Log = slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	})
	alice, _, _ := b.newcomer(laptop)
	bob, number, _ := b.newcomer(mobile)
	alice.ok(say(number, "m1", "between us"))
	bob.next()
	alice.refused("invalid", say(number, "m1", strings.Repeat("between us", 500)))
	if strings.Contains(log.String(), "between us") || strings.Contains(log.String(), "@example.com") {
		t.Errorf("the log has\n%s", log.String())
	}
}

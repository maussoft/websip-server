package core

import (
	"errors"
	"strings"
	"testing"
	"time"
)

const mara = "mara@example.com"

func TestTheSameAddressGivesTheSameNumberWithANewKey(t *testing.T) {
	b := newBench(t, nil)
	c := b.connect()
	first := c.ok(b.coded(c, " Mara@Example.com ", laptop))
	if first["new"] != true || first["email"] != mara {
		t.Fatalf("given %v", first)
	}
	number, key := first["number"].(string), first["key"].(string)
	c.ok(map[string]any{"type": "name", "name": "Front desk"})
	c.ok(map[string]any{"type": "block", "number": "100789"})

	again := b.connect()
	got := again.ok(b.coded(again, mara, laptop))
	blocked, _ := got["blocked"].([]any)
	if got["new"] != false || got["number"] != number || got["name"] != "Front desk" || len(blocked) != 1 {
		t.Errorf("came back to %v", got)
	}
	c.ended()
	b.connect().refused("login", login(number, key, laptop))
	if back := b.connect().ok(login(number, got["key"].(string), laptop)); back["email"] != mara {
		t.Errorf("logged in to %v", back)
	}
}

func TestANumberIsOnlyTakenFromAnotherDeviceWhenAsked(t *testing.T) {
	p := newParty(t)
	p.talking()
	address := p.bob.device + "@example.com"
	const tablet = "cccccccccccccccc"
	c := p.connect()
	m := p.coded(c, address, tablet)
	if got := c.ask(m); got["code"] != "elsewhere" || got["number"] != p.bob.number {
		t.Fatalf("told %v", got)
	}
	p.bob.quiet() // nothing has changed for them

	m["move"] = true
	if got := c.ok(m); got["number"] != p.bob.number || got["call"] != nil {
		t.Errorf("moved to %v", got)
	}
	p.alice.state("ended", "moved")
	p.bob.state("ended", "moved")
	p.bob.expect(map[string]any{"type": "moved"})
	p.bob.ended()
	p.connect().refused("login", login(p.bob.number, p.bob.key, p.bob.device))
	if len(p.n.forgot) != 1 || p.n.forgot[0] != p.bob.device {
		t.Errorf("stopped notifying %v", p.n.forgot)
	}
}

func TestACodeWorksOnceAndForFiveAttempts(t *testing.T) {
	b := newBench(t, nil)
	c := b.connect()
	m := b.coded(c, mara, laptop)
	right := m["code"].(string)
	wrong := confirm(mara, "AAAAAA", laptop)
	if right == "AAAAAA" {
		wrong["code"] = "BBBBBB"
	}
	for left := 4; left >= 0; left-- {
		if got := c.ask(wrong); got["code"] != "code" || got["left"] != float64(left) {
			t.Fatalf("told %v, want %d left", got, left)
		}
	}
	c.refused("code", m)

	// Asking again starts over, and the one before that is gone.
	m = b.coded(c, mara, laptop)
	if right != m["code"] {
		c.refused("code", confirm(mara, right, laptop))
	}
	// Only where it was asked for, and in either case.
	b.connect().refused("code", confirm(mara, m["code"].(string), mobile))
	b.connect().refused("code", confirm("other@example.com", m["code"].(string), laptop))
	c.ok(confirm(mara, strings.ToLower(m["code"].(string)), laptop))
	b.connect().refused("code", m)
}

func TestACodeExpires(t *testing.T) {
	b := newBench(t, nil)
	now := time.Now()
	b.codes.now = func() time.Time { return now }
	b.codes.put(asker{mara, laptop}, "KTRWMB")
	now = now.Add(codeLasts)
	if got := b.connect().ask(confirm(mara, "KTRWMB", laptop)); got["code"] != "code" || got["left"] != float64(0) {
		t.Errorf("told %v", got)
	}
}

func TestAskingForACodeSaysNothingAboutTheAddress(t *testing.T) {
	b := newBench(t, nil)
	c := b.connect()
	c.ok(b.coded(c, mara, laptop))
	for _, address := range []string{mara, "nobody@example.com"} {
		if got := b.connect().ok(map[string]any{"type": "email", "email": address, "device": mobile}); len(got) != 2 {
			t.Errorf("%s: told %v", address, got)
		}
	}
}

func TestCodesAreLimitedPerAddressAndPerNetwork(t *testing.T) {
	b := newBench(t, func(c *Config) { c.CodesPerHour = 2; c.CodesPerNetwork = 3 })
	ask := func(email string) map[string]any {
		return map[string]any{"type": "email", "email": email, "device": laptop}
	}
	here, there := b.connect(), b.connectFrom("198.51.100.7")
	here.ok(ask(mara))
	here.ok(ask("MARA@example.com"))
	here.refused("limit", ask(mara))
	here.refused("limit", ask("other@example.com"))
	there.refused("limit", ask(mara))
	// The network that was over its limit did not use up any of the other's.
	there.ok(ask("other@example.com"))
	there.ok(ask("other@example.com"))
}

func TestAMailThatCannotBeSentIsSaid(t *testing.T) {
	b := newBench(t, nil)
	c := b.connect()
	earlier := b.coded(c, mara, laptop)
	b.post.fail(errors.New("550 no such user " + mara))
	c.refused("mail", map[string]any{"type": "email", "email": mara, "device": laptop})
	c.ok(earlier)

	none := newBench(t, func(c *Config) { c.Mailer = nil })
	none.connect().refused("mail", map[string]any{"type": "email", "email": mara, "device": laptop})
}

func TestADeletedAccountLeavesItsAddressFree(t *testing.T) {
	b := newBench(t, nil)
	c := b.connect()
	got := c.ok(b.coded(c, mara, laptop))
	c.ok(map[string]any{"type": "delete", "key": got["key"]})
	c = b.connect()
	if got := c.ok(b.coded(c, mara, laptop)); got["new"] != true {
		t.Errorf("given %v", got)
	}
}

func TestANumberCanHaveAnotherAddress(t *testing.T) {
	const next = "mara@new.example.com"
	b := newBench(t, nil)
	c, other := b.connect(), b.connect()
	number := c.ok(b.coded(c, mara, laptop))["number"]
	other.ok(b.coded(other, "jan@example.com", mobile))

	// The device is the one that is logged in, whatever a client says.
	m := b.coded(c, " Mara@New.example.com", mobile)
	right := m["code"]
	m["code"] = "??????"
	if got := c.ask(m); got["code"] != "code" || got["left"] != float64(4) {
		t.Errorf("told %v", got)
	}
	m["code"] = right
	b.broken.Store(true)
	c.refused("failed", m)
	b.broken.Store(false)
	if got := c.ok(m); got["email"] != next {
		t.Errorf("told %v", got)
	}
	c.refused("code", m)
	c.ok(map[string]any{"type": "name", "name": "still here"})

	told := func() string { b.post.mu.Lock(); defer b.post.mu.Unlock(); return b.post.told[mara] }
	for i := 0; told() == "" && i < 100; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if told() != number {
		t.Errorf("the old address was told of %q", told())
	}

	// The new address gets the number back, and the old one is free.
	c = b.connect()
	if got := c.ok(b.coded(c, next, laptop)); got["number"] != number {
		t.Errorf("came back to %v", got)
	}
	c = b.connect()
	if got := c.ok(b.coded(c, mara, "cccccccccccccccc")); got["new"] != true {
		t.Errorf("the old address gave %v", got)
	}
}

func TestAnAddressThatHasANumberIsOnlySaidToItsOwner(t *testing.T) {
	b := newBench(t, nil)
	c, other := b.connect(), b.connect()
	c.ok(b.coded(c, mara, laptop))
	other.ok(b.coded(other, "jan@example.com", mobile))
	if got := c.ok(map[string]any{"type": "email", "email": "jan@example.com"}); len(got) != 2 {
		t.Errorf("told %v", got)
	}
	c.refused("code", map[string]any{"type": "confirm", "email": "jan@example.com", "code": "??????"})
	c.refused("taken", confirm("jan@example.com", b.post.code("jan@example.com"), laptop))
	if a, ok := b.accounts.ByEmail(mara); !ok || a.Email != mara {
		t.Error("the address changed all the same")
	}
}

func TestEmailAddresses(t *testing.T) {
	for address, want := range map[string]string{
		" Mara@Example.COM ":              mara,
		"a.b+c@mail.example.com":          "a.b+c@mail.example.com",
		"":                                "",
		"mara":                            "",
		"Mara <mara@example.com>":         "",
		"<mara@example.com>":              "",
		"mara@example.com, b@example.com": "",
		"mara@example.com\r\nBcc: b@c.de": "",
		"mara@[127.0.0.1]":                "",
		strings.Repeat("a", 251) + "@b.c": "",
	} {
		if got, ok := cleanEmail(address); ok != (want != "") || ok && got != want {
			t.Errorf("%q became %q, %v", address, got, ok)
		}
	}
}

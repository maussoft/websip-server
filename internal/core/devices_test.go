package core

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

const tablet = "cccccccccccccccc"

// another logs somebody in on one more device.
func (p *party) another(w *person, device string) (*person, map[string]any) {
	p.t.Helper()
	c := p.connect()
	m := p.coded(c, w.device+"@example.com", device)
	m["label"] = "Firefox on Linux"
	got := c.ok(m)
	if got["number"] != w.number || got["new"] != false {
		p.t.Fatalf("logged in to %v", got)
	}
	return &person{c, w.number, got["key"].(string), device}, got
}

// twoBobs is a party where bob has a tablet as well.
func twoBobs(t *testing.T) (*party, *person) {
	p := newParty(t)
	p.cfg.MaxFile = 1 << 20
	second, _ := p.another(p.bob, tablet)
	p.bob.expect(map[string]any{"type": "account"})
	return p, second
}

func TestUsernames(t *testing.T) {
	for name, ok := range map[string]bool{
		"mara": true, "a1_-": true, "abc": true, strings.Repeat("a", 20): true,
		"": false, "ab": false, strings.Repeat("a", 21): false, "1abc": false, "482913": false,
		"Mara": false, "ma ra": false, "ma.ra": false, "zo\u00eb": false, "-ab": false, "tel:1": false,
	} {
		if validUsername(name) != ok {
			t.Errorf("%q allowed: %v", name, !ok)
		}
	}
	if !validNumber("100482913") || validNumber("010482913") || validNumber("482913") || validNumber("mara") {
		t.Error("numbers are not told from anything else")
	}
}

func TestAUsernameIsChosenOnceTheAddressIsConfirmed(t *testing.T) {
	b := newBench(t, nil)
	c := b.connect()
	m := b.coded(c, mara, laptop)
	delete(m, "username")
	c.refused("no-username", m)
	m["username"] = "482913"
	c.refused("invalid", m)
	m["username"] = "Mara"
	if got := c.ok(m); got["username"] != "mara" || !validNumber(got["number"].(string)) {
		t.Errorf("given %v", got)
	}

	// The same one in other capitals is the same one.
	other := b.connect()
	m = b.coded(other, "other@example.com", mobile)
	m["username"] = "MARA"
	other.refused("username-taken", m)
	m["username"] = "mara2"
	other.ok(m)
	found := other.ok(map[string]any{"type": "lookup", "who": "MaRa"})
	other.ok(map[string]any{"type": "message", "to": found["number"], "msg": "m1", "text": "hello"})
	c.expect(map[string]any{"type": "message", "username": "mara2"})
}

func TestTryingUsernamesIsLimited(t *testing.T) {
	b := newBench(t, nil)
	c := b.connect()
	c.ok(b.coded(c, mara, laptop))
	other := b.connect()
	m := b.coded(other, "other@example.com", mobile)
	m["username"] = username(mara)
	for i := 0; i < 19; i++ {
		other.refused("username-taken", m)
	}
	other.refused("limit", m)
}

func TestTwoDevicesAreLoggedInAtOnce(t *testing.T) {
	p, second := twoBobs(t)
	p.bob.ok(still())
	second.expect(map[string]any{"type": "account"})
	second.ok(still())
	p.bob.expect(map[string]any{"type": "account"})

	// Each has a key of its own.
	p.connect().refused("login", login(p.bob.number, p.bob.key, tablet))
	got := p.back(second)
	devices := got["devices"].([]any)
	if len(devices) != 2 {
		t.Fatalf("the devices are %v", devices)
	}
	d := devices[1].(map[string]any)
	if d["here"] != true || d["label"] != "Firefox on Linux" || devices[0].(map[string]any)["here"] != false {
		t.Errorf("the devices are %v", devices)
	}
	if strings.Contains(fmt.Sprint(devices), mobile) {
		t.Error("the id of a device is shown")
	}
}

func TestACallRingsEverywhereAndIsAnsweredOnce(t *testing.T) {
	p, second := twoBobs(t)
	id := p.alice.dial(p.bob.number)
	p.bob.expect(map[string]any{"type": "incoming", "call": id})
	second.expect(map[string]any{"type": "incoming", "call": id})
	if p.n.rings() != 2 {
		t.Errorf("notified %v", p.n.rung)
	}
	second.ok(on("answer", id))
	second.state("up", "")
	p.alice.state("up", "")
	p.bob.state("ended", "elsewhere")
	p.bob.refused("no-call", on("answer", id))
	p.bob.refused("no-call", on("hangup", id))

	// The sound is only for the device that answered.
	p.bob.speak <- opus(7)
	second.speak <- opus(8)
	p.alice.hears(opus(8))
	p.alice.speak <- opus(9)
	second.hears(opus(9))
	if len(p.bob.hear) != 0 {
		t.Error("the other device can listen in")
	}

	// The other one coming and going has nothing to do with it.
	p.drop2(p.bob, 1)
	if got := p.back(p.bob); got["call"] != nil {
		t.Errorf("came back to %v", got["call"])
	}
	p.bob.refused("busy", map[string]any{"type": "call", "to": p.alice.number})
	time.Sleep(300 * time.Millisecond)
	second.ok(on("hangup", id))
	second.state("ended", "hangup")
	p.alice.state("ended", "hangup")
	p.bob.quiet()
	p.noCalls()
}

// drop2 loses the connection of one device and waits until there are left.
func (p *party) drop2(w *person, left int) {
	p.t.Helper()
	w.Close("")
	until(p.t, "a device to be gone", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return len(p.sessions[w.number]) == left
	})
}

func TestDecliningOnOneDeviceIsForAll(t *testing.T) {
	p, second := twoBobs(t)
	id := p.alice.dial(p.bob.number)
	p.bob.expect(map[string]any{"type": "incoming"})
	second.expect(map[string]any{"type": "incoming"})
	p.drop2(second, 1) // it goes on ringing on the other
	p.bob.ok(on("decline", id))
	p.bob.state("ended", "declined")
	p.alice.state("ended", "declined")
	p.noCalls()
}

func TestMessagesAreOnAllDevices(t *testing.T) {
	p, second := twoBobs(t)
	p.alice.ok(say(p.bob.number, "m1", "hello"))
	p.bob.expect(map[string]any{"type": "message", "msg": "m1"})
	second.expect(map[string]any{"type": "message", "msg": "m1"})
	second.hint(received(p.alice.number, "m1"))
	p.alice.expect(map[string]any{"type": "received", "msg": "m1"})

	// What one of them says is shown by the other, and so is that it arrived.
	p.bob.ok(say(p.alice.number, "m2", "hi"))
	second.expect(map[string]any{"type": "sent", "to": p.alice.number, "msg": "m2", "text": "hi"})
	p.alice.expect(map[string]any{"type": "message", "from": p.bob.number, "msg": "m2"})
	p.alice.hint(received(p.bob.number, "m2"))
	p.bob.expect(map[string]any{"type": "received", "msg": "m2"})
	second.expect(map[string]any{"type": "received", "msg": "m2"})

	// Confirmed by one is confirmed.
	p.drop2(p.bob, 1)
	p.drop2(second, 0)
	p.alice.quiet()
	if got := p.n.messages(); len(got) != 0 {
		t.Errorf("notified %v about what was read", got)
	}
	p.alice.waits(p.bob.number, "m3")
	if got := p.n.messages(); len(got) != 2 {
		t.Errorf("notified %v", got)
	}
}

func TestWhatADyingDeviceMissedGoesToTheOther(t *testing.T) {
	p := newParty(t)
	p.alice.ok(say(p.bob.number, "m1", "hello"))
	p.bob.expect(map[string]any{"type": "message"})
	_, _ = p.another(p.bob, tablet)
	p.bob.expect(map[string]any{"type": "account"})
	p.drop2(p.bob, 1)
	p.alice.expect(map[string]any{"type": "ready", "number": p.bob.number})
	if got := p.n.messages(); len(got) != 0 {
		t.Errorf("notified %v with a device there", got)
	}
}

func TestWhatWaitsBelongsToADevice(t *testing.T) {
	p, second := twoBobs(t)
	p.drop(p.alice)
	p.bob.waits(p.alice.number, "m1")
	second.expect(map[string]any{"type": "sent", "msg": "m1"})
	second.ok(map[string]any{"type": "forget", "to": p.alice.number}) // it has nothing to forget
	p.back(p.alice)
	p.bob.expect(map[string]any{"type": "ready", "number": p.alice.number})
	second.quiet()
}

func TestPresenceWithTwoDevices(t *testing.T) {
	p, second := twoBobs(t)
	p.alice.ok(watch(p.bob.number))
	p.bob.ok(watch(p.alice.number))
	p.bob.expect(map[string]any{"type": "presence", "online": true})
	p.alice.expect(map[string]any{"type": "presence", "online": true})
	second.ok(watch(p.alice.number))
	second.expect(map[string]any{"type": "presence", "online": true})
	p.drop2(p.bob, 1)
	p.alice.quiet() // there is another one
	p.drop2(second, 0)
	p.alice.expect(map[string]any{"type": "presence", "online": false})
}

func TestAFileGoesToTheDeviceThatAccepts(t *testing.T) {
	p, second := twoBobs(t)
	p.alice.ok(offer(p.bob.number, "f1", 100))
	p.bob.expect(map[string]any{"type": "file-offer"})
	second.expect(map[string]any{"type": "file-offer"})
	second.hint(received(p.alice.number, "f1"))
	p.alice.expect(map[string]any{"type": "received", "msg": "f1"})
	second.ok(accept(p.alice.number, "f1"))
	second.expect(map[string]any{"type": "file-go"})
	p.bob.expect(map[string]any{"type": "file-cancel", "file": "f1", "reason": "elsewhere"})
	p.alice.expect(map[string]any{"type": "file-accept"})
	p.alice.expect(map[string]any{"type": "file-go"})
	// It is not up to the other one any more.
	p.bob.ok(map[string]any{"type": "file-cancel", "to": p.alice.number, "file": "f1"})
	p.alice.quiet()

	// The file is on one device, and the other being there does not help.
	p.bob.ok(offer(p.alice.number, "f2", 100))
	p.alice.expect(map[string]any{"type": "file-offer"})
	p.drop2(p.bob, 1)
	p.alice.refused("away", accept(p.bob.number, "f2"))
}

func TestLoggingADeviceOut(t *testing.T) {
	p, second := twoBobs(t)
	id := p.alice.dial(p.bob.number)
	p.bob.expect(map[string]any{"type": "incoming"})
	second.expect(map[string]any{"type": "incoming"})
	second.ok(on("answer", id))
	second.state("up", "")
	p.alice.state("up", "")
	p.bob.state("ended", "elsewhere")

	p.bob.refused("invalid", map[string]any{"type": "device-remove", "device": tablet})
	p.bob.ok(map[string]any{"type": "device-remove", "device": Device{ID: tablet}.handle()})
	second.state("ended", "hangup")
	second.ended()
	p.alice.state("ended", "hangup")
	p.connect().refused("login", login(second.number, second.key, tablet))
	if len(p.n.forgot) != 1 || p.n.forgot[0] != tablet {
		t.Errorf("notifications stopped for %v", p.n.forgot)
	}

	// The last one can go too, and the email address brings the account back.
	p.bob.ok(map[string]any{"type": "device-remove", "device": Device{ID: mobile}.handle()})
	p.bob.ended()
	if _, got := p.another(p.bob, tablet); len(got["devices"].([]any)) != 1 {
		t.Errorf("came back to %v", got)
	}
}

func TestThereIsAnEndToHowManyDevices(t *testing.T) {
	a := NewAccounts("100", 0, nil)
	mara, _, err := a.Create("mara", mara, laptop, "")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < maxDevices; i++ {
		got, _, out, err := a.AddDevice(mara.Number, fmt.Sprintf("%016x", i), "")
		if err != nil || len(got.Devices) > maxDevices {
			t.Fatalf("%d devices, %v", len(got.Devices), err)
		}
		if last := i == maxDevices-1; last != (out == laptop) || !last && out != "" {
			t.Errorf("device %d put out %q", i, out)
		}
	}
}

// The state file of a server from before there were usernames and devices.
func TestAnAccountFromBeforeIsStillThere(t *testing.T) {
	raw := `[{"number":"482913","email":"mara@example.com","key_hash":"` + hashKey("secret") + `","name":"Mara","blocked":["100789"],
		"device":"` + laptop + `","created":"2026-12-13T10:00:00Z","seen":"2026-12-13T00:00:00Z"}]`
	var saved []Account
	if err := json.Unmarshal([]byte(raw), &saved); err != nil {
		t.Fatal(err)
	}
	b := newBench(t, nil)
	if err := b.accounts.Restore(saved); err != nil {
		t.Fatal(err)
	}
	got := b.connect().ok(login("100482913", "secret", laptop))
	if got["username"] != "482913" || got["blocked"].([]any)[0].(map[string]any)["number"] != "100100789" {
		t.Errorf("came back to %v", got)
	}
	out, _ := json.Marshal(b.accounts.Snapshot())
	for _, gone := range []string{`"name"`, `"device":`, `"seen":null`} {
		if strings.Contains(string(out), gone) {
			t.Errorf("%s is still in %s", gone, out)
		}
	}
}

func TestAFileIsNoFasterThanItMayBe(t *testing.T) {
	p := filesParty(t)
	p.cfg.FileRate = 8000 // a thousand bytes in a second
	from, to := p.agreed(300)
	began := time.Now()
	for i := 0; i < 3; i++ {
		from.speak <- piece(1, 100)
		<-to.hear
	}
	if took := time.Since(began); took < 200*time.Millisecond || took > 2*time.Second {
		t.Errorf("took %v", took)
	}
}

func TestTheTelephoneBook(t *testing.T) {
	p := newParty(t)
	look := func(who string) map[string]any { return map[string]any{"type": "lookup", "who": who} }
	name := p.accounts.Username(p.bob.number)
	for _, who := range []string{name, strings.ToUpper(name), p.bob.number} {
		if got := p.alice.ok(look(who)); got["number"] != p.bob.number || got["username"] != name {
			t.Errorf("%s is %v", who, got)
		}
	}
	p.alice.refused("invalid", look("+31201234567"))
	p.connect().refused("invalid", look(name)) // who has not logged in
	for i := 0; i < 10; i++ {
		p.alice.refused("number", look("nobody"))
	}
	p.alice.refused("limit", look("nobody"))
}

func TestAUsernameCanBeChanged(t *testing.T) {
	p, second := twoBobs(t)
	rename := func(to string) map[string]any { return map[string]any{"type": "username", "username": to} }
	was := p.accounts.Username(p.bob.number)
	p.alice.ok(watch(p.bob.number))
	p.bob.ok(watch(p.alice.number))
	p.bob.expect(map[string]any{"type": "presence"})
	p.alice.expect(map[string]any{"type": "presence", "online": true, "username": was})
	carol := p.person("dddddddddddddddd")
	carol.ok(watch(p.bob.number)) // bob does not have her

	p.bob.refused("invalid", rename("482913"))
	p.bob.refused("username-taken", rename(p.accounts.Username(p.alice.number)))
	p.broken.Store(true)
	p.bob.refused("failed", rename("robert"))
	p.broken.Store(false)
	p.bob.ok(rename("Robert"))
	second.expect(map[string]any{"type": "account", "username": "robert"})
	p.alice.expect(map[string]any{"type": "username", "number": p.bob.number, "username": "robert"})
	carol.quiet()

	// The number is the same, so nothing else changes. The old name is free.
	p.alice.ok(say(p.bob.number, "m1", "hello"))
	p.bob.expect(map[string]any{"type": "message", "from": p.alice.number})
	second.expect(map[string]any{"type": "message"})
	carol.refused("number", map[string]any{"type": "lookup", "who": was})
	carol.ok(rename(was))

	for i := 0; i < 4; i++ {
		p.bob.ok(rename(fmt.Sprint("robert", i)))
		second.expect(map[string]any{"type": "account"})
		p.alice.expect(map[string]any{"type": "username"})
	}
	p.bob.refused("limit", rename("robert"))
}

func TestANumberBeginsWithTheServer(t *testing.T) {
	a, _, err := NewAccounts("217", 0, nil).Create("mara", mara, laptop, "")
	if err != nil || !validNumber(a.Number) || a.Number[:3] != "217" {
		t.Errorf("given %q, %v", a.Number, err)
	}
	for id, ok := range map[string]bool{"100": true, "999": true, "": false, "010": false, "10": false, "1000": false, "1a0": false} {
		if ValidServer(id) != ok {
			t.Errorf("%q allowed: %v", id, !ok)
		}
	}
}

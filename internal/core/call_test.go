package core

import (
	"bytes"
	"fmt"
	"sync"
	"testing"
	"time"
)

// notifier writes down who was rung.
type notifier struct {
	mu        sync.Mutex
	rung      []string
	wrote     []string
	forgot    []string
	reachable map[string]bool
}

func (n *notifier) Ring(device, _, name, number, _ string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.rung = append(n.rung, fmt.Sprintf("%s: %s %s", device, name, number))
	return 1
}
func (n *notifier) Message(device, number, _ string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.wrote = append(n.wrote, fmt.Sprintf("%s: %s", device, number))
	return 1
}
func (n *notifier) Reachable(device string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.reachable[device]
}
func (n *notifier) Forget(device string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.forgot = append(n.forgot, device)
}
func (n *notifier) rings() int { n.mu.Lock(); defer n.mu.Unlock(); return len(n.rung) }

type person struct {
	*client
	number, key, device string
}

type party struct {
	*bench
	n          *notifier
	alice, bob *person
}

// newParty is two people who are connected and know nothing of each other.
func newParty(t *testing.T) *party {
	p := &party{n: &notifier{}}
	p.bench = newBench(t, func(c *Config) {
		c.Notifier = p.n
		c.RingFor = 400 * time.Millisecond
		c.ReturnWithin = 200 * time.Millisecond
	})
	p.alice, p.bob = p.person(laptop), p.person(mobile)
	return p
}

func (p *party) person(device string) *person {
	c, number, key := p.newcomer(device)
	return &person{c, number, key, device}
}

// back is somebody connecting again on the same device.
func (p *party) back(w *person) map[string]any {
	p.t.Helper()
	w.client = p.connect()
	return w.ok(login(w.number, w.key, w.device))
}

// drop loses the connection and waits until the server knows.
func (p *party) drop(w *person) {
	p.t.Helper()
	w.Close("")
	for i := 0; p.Online(w.number); i++ {
		if i > 2000 {
			p.t.Fatal("still online")
		}
		time.Sleep(time.Millisecond)
	}
}

func (c *client) expect(want map[string]any) map[string]any {
	c.t.Helper()
	got := c.next()
	for k, v := range want {
		if got[k] != v {
			c.t.Fatalf("heard %v, want %v", got, want)
		}
	}
	return got
}

func (c *client) quiet() {
	c.t.Helper()
	select {
	case b := <-c.out:
		c.t.Errorf("heard %s", b)
	case <-time.After(50 * time.Millisecond):
	}
}

func (c *client) state(what, reason string) {
	c.t.Helper()
	want := map[string]any{"type": "call-state", "state": what}
	if reason != "" {
		want["reason"] = reason
	}
	c.expect(want)
}

// dial has from call to, and returns the call once the caller hears it ring.
func (c *client) dial(to string) string {
	c.t.Helper()
	id := c.ok(map[string]any{"type": "call", "to": to})["call"].(string)
	c.state("ringing", "")
	return id
}

func on(typ, call string) map[string]any { return map[string]any{"type": typ, "call": call} }

// talking is both of them in a call.
func (p *party) talking() string {
	p.t.Helper()
	id := p.alice.dial(p.bob.number)
	p.bob.expect(map[string]any{"type": "incoming", "call": id, "from": p.alice.number})
	p.bob.ok(on("answer", id))
	p.bob.expect(map[string]any{"state": "up", "codec": "opus"})
	p.alice.expect(map[string]any{"state": "up", "codec": "opus"})
	return id
}

func (p *party) noCalls() {
	p.t.Helper()
	if n := p.Stats().Calls; n != 0 {
		p.t.Errorf("%d calls are left", n)
	}
}

func opus(seq byte) []byte { return []byte{frameOpus, 0, 0, 0, seq, 0x78, 1, 2} }

func (c *client) hears(want []byte) {
	c.t.Helper()
	select {
	case got := <-c.hear:
		if !bytes.Equal(got, want) {
			c.t.Errorf("heard %v, want %v", got, want)
		}
	case <-time.After(5 * time.Second):
		c.t.Fatal("heard no audio")
	}
}

func TestACallFromBeginningToEnd(t *testing.T) {
	p := newParty(t)
	id := p.talking()
	p.alice.speak <- opus(1)
	p.bob.hears(opus(1))
	p.bob.speak <- opus(9)
	p.alice.hears(opus(9))

	// Nothing but Opus of a sensible size goes across.
	p.alice.speak <- []byte{2, 0, 0, 0, 2, 1, 1, 1}
	p.alice.speak <- []byte{frameOpus, 0}
	p.alice.speak <- append(opus(3), make([]byte, maxFrame)...)
	p.alice.speak <- opus(4)
	p.bob.hears(opus(4))

	p.alice.ok(on("hangup", id))
	p.alice.state("ended", "hangup")
	p.bob.state("ended", "hangup")
	p.noCalls()
	p.alice.refused("no-call", on("hangup", id))
	if p.n.rings() != 1 || p.n.rung[0] != mobile+": "+p.accounts.Username(p.alice.number)+" " {
		t.Errorf("notified %v", p.n.rung)
	}
}

func TestNoAudioBeforeTheCallIsAnswered(t *testing.T) {
	p := newParty(t)
	id := p.alice.dial(p.bob.number)
	p.bob.expect(map[string]any{"type": "incoming"})
	p.alice.speak <- opus(1)
	p.bob.speak <- opus(1)
	p.bob.ok(on("decline", id))
	p.bob.state("ended", "declined")
	p.alice.state("ended", "declined")
	if len(p.bob.hear)+len(p.alice.hear) != 0 {
		t.Error("somebody could listen in before answering")
	}
	p.noCalls()
}

func TestACallerWhoGivesUp(t *testing.T) {
	p := newParty(t)
	id := p.alice.dial(p.bob.number)
	p.bob.expect(map[string]any{"type": "incoming"})
	p.alice.refused("no-call", on("answer", id)) // not theirs to answer
	p.alice.ok(on("hangup", id))
	p.alice.state("ended", "hangup")
	p.bob.state("ended", "hangup")
	p.bob.refused("no-call", on("answer", id))
}

func TestWhoCannotBeCalled(t *testing.T) {
	p := newParty(t)
	call := func(to string) map[string]any { return map[string]any{"type": "call", "to": to} }
	p.alice.refused("invalid", call(p.alice.number))
	p.alice.refused("invalid", call("+31201234567"))
	p.alice.refused("no-line", map[string]any{"type": "call", "to": "+31201234567", "via": "line"})

	p.talking()
	p.alice.refused("busy", call(p.bob.number))
	carol := p.person("cccccccccccccccc")
	carol.ok(call(p.bob.number))
	carol.state("ended", "busy")
	p.bob.quiet()
	p.alice.speak <- opus(1) // and the call they were on is unharmed
	p.bob.hears(opus(1))
}

func TestLookingForNumbersIsLimited(t *testing.T) {
	p := newParty(t)
	got := map[any]int{}
	for i := 0; i < 20; i++ {
		n := fmt.Sprint(100000000 + i)
		if n == p.alice.number || n == p.bob.number {
			continue
		}
		got[p.alice.ask(map[string]any{"type": "call", "to": n})["code"]]++
	}
	if got["number"] > 11 || got["limit"] < 8 {
		t.Errorf("answers: %v", got)
	}
}

// Somebody who is away, and somebody who blocked the caller, look the same
// from the outside, and neither is told apart from somebody not answering.
func TestNotThereNotAnsweringAndBlockedLookTheSame(t *testing.T) {
	for name, arrange := range map[string]func(p *party){
		"not answering": func(p *party) {},
		"not there":     func(p *party) { p.drop(p.bob) },
		"blocked":       func(p *party) { p.bob.ok(map[string]any{"type": "block", "number": p.alice.number}) },
		"blocked and busy": func(p *party) {
			p.bob.ok(map[string]any{"type": "block", "number": p.alice.number})
			p.bob.dial(p.person("cccccccccccccccc").number)
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := newParty(t)
			p.t = t
			arrange(p)
			began := time.Now()
			p.alice.dial(p.bob.number)
			p.alice.state("ended", "no-answer")
			if took := time.Since(began); took < 350*time.Millisecond {
				t.Errorf("gave up after %v", took)
			}
		})
	}
}

func TestABlockedCallerReachesNothing(t *testing.T) {
	p := newParty(t)
	p.bob.ok(map[string]any{"type": "block", "number": p.alice.number})
	p.alice.dial(p.bob.number)
	p.bob.quiet()
	if p.n.rings() != 0 {
		t.Errorf("notified %v", p.n.rung)
	}
	// And bob is free to call and be called in the meantime.
	carol := p.person("cccccccccccccccc")
	carol.dial(p.bob.number)
	p.bob.expect(map[string]any{"type": "incoming", "from": carol.number})
}

func TestMeasuringTheDelay(t *testing.T) {
	p := newParty(t)
	p.alice.speak <- []byte{frameAsk, 0, 0, 0, 1} // with no call it goes nowhere
	p.talking()
	p.alice.speak <- []byte{frameAsk, 0, 0, 0, 2, 9} // not a way to move anything else
	p.alice.speak <- []byte{frameAsk, 0, 0, 0, 3}
	p.bob.hears([]byte{frameAsk, 0, 0, 0, 3})
	p.bob.speak <- []byte{frameReply, 0, 0, 0, 3}
	p.alice.hears([]byte{frameReply, 0, 0, 0, 3})
}

func TestMutingIsToldToTheOtherSide(t *testing.T) {
	p := newParty(t)
	mute := func(call string, on bool) map[string]any {
		return map[string]any{"type": "mute", "call": call, "muted": on}
	}
	ringing := p.alice.dial(p.bob.number)
	p.bob.expect(map[string]any{"type": "incoming"})
	p.alice.hint(mute(ringing, true)) // before it is answered there is nothing to mute
	p.bob.ok(on("answer", ringing))
	p.bob.expect(map[string]any{"state": "up", "muted": false})
	p.alice.expect(map[string]any{"state": "up", "muted": false})

	p.alice.hint(mute(ringing, true))
	p.bob.expect(mute(ringing, true))
	p.alice.hint(mute(ringing, true)) // twice is once
	p.alice.hint(mute("other", false))
	p.bob.quiet()

	p.drop(p.bob)
	call, _ := p.back(p.bob)["call"].(map[string]any)
	if call["muted"] != true {
		t.Errorf("came back to %v", call)
	}
	p.alice.expect(map[string]any{"state": "up", "muted": false})

	p.drop(p.alice)
	p.back(p.alice) // on a page that was reloaded, and is not muted any more
	p.bob.expect(map[string]any{"state": "up", "muted": true})
	p.alice.hint(mute(ringing, false))
	p.bob.expect(mute(ringing, false))

	for i := 0; i < 400; i++ { // over and over does not cost the other their connection
		p.alice.hint(mute(ringing, i%2 == 0))
	}
	p.alice.ok(on("hangup", ringing))
	for {
		if m := p.bob.next(); m["type"] == "call-state" {
			break
		}
	}
}

func TestBlockingSomebodyWhoIsRinging(t *testing.T) {
	p := newParty(t)
	p.alice.dial(p.bob.number)
	p.bob.expect(map[string]any{"type": "incoming"})
	p.bob.in <- []byte(fmt.Sprintf(`{"type":"block","id":99,"number":"%s"}`, p.alice.number))
	p.bob.state("ended", "declined")
	p.bob.expect(map[string]any{"type": "ok"})
	p.alice.state("ended", "no-answer") // and not declined
}

func TestAPhoneThatWakesUpStillFindsTheCall(t *testing.T) {
	p := newParty(t)
	p.drop(p.bob)
	id := p.alice.dial(p.bob.number)
	if got := p.back(p.bob); got["call"] != nil {
		t.Errorf("came back to %v", got["call"])
	}
	p.bob.expect(map[string]any{"type": "incoming", "call": id})
	p.bob.ok(on("answer", id))
	p.alice.state("up", "")
}

func TestACallSurvivesALostConnection(t *testing.T) {
	p := newParty(t)
	id := p.talking()
	for _, who := range []*person{p.alice, p.bob} {
		other := p.alice
		if who == p.alice {
			other = p.bob
		}
		p.drop(who)
		call, _ := p.back(who)["call"].(map[string]any)
		if call["call"] != id || call["state"] != "up" || call["number"] != other.number || call["incoming"] != (who == p.bob) {
			t.Errorf("came back to %v", call)
		}
		other.state("up", "") // the numbering may begin again
		who.speak <- opus(1)
		other.hears(opus(1))
	}
	time.Sleep(300 * time.Millisecond) // past when it would have been given up
	if p.Stats().Calls != 1 {
		t.Error("the call was given up after all")
	}
}

func TestALostConnectionThatStaysLostEndsTheCall(t *testing.T) {
	p := newParty(t)
	p.talking()
	p.drop(p.alice)
	p.bob.state("ended", "failed")
	p.noCalls()
}

func TestDeletingAnAccountEndsItsCall(t *testing.T) {
	p := newParty(t)
	p.talking()
	p.bob.in <- []byte(`{"type":"delete","id":50,"key":"` + p.bob.key + `"}`)
	p.alice.state("ended", "hangup")
	p.bob.expect(map[string]any{"type": "ok"})
	p.bob.state("ended", "hangup")
	p.bob.ended()
	p.noCalls()
}

func TestASlowListenerLosesAudioRatherThanGettingLate(t *testing.T) {
	s := &session{audio: newAudioQueue(3), closed: make(chan struct{})}
	s.sendAudio(1, opus(200)) // somebody else in a group call, who says one thing
	for i := byte(0); i < 10; i++ {
		s.sendAudio(0, opus(i))
	}
	for _, want := range []byte{200, 7, 8, 9} {
		if frame := s.audio.pop(); frame == nil || frame[4] != want {
			t.Errorf("got %v, want %d", frame, want)
		}
	}
	if s.audio.pop() != nil {
		t.Error("more was kept than there is room for")
	}
}

// ------------------------------------------------------------- presence ---

func watch(numbers ...string) map[string]any {
	if numbers == nil {
		numbers = []string{}
	}
	return map[string]any{"type": "watch", "numbers": numbers}
}

func TestPresenceTakesTwo(t *testing.T) {
	p := newParty(t)
	online := func(w *person, yes bool) map[string]any {
		return map[string]any{"type": "presence", "number": w.number, "online": yes}
	}
	p.alice.ok(watch(p.bob.number))
	p.alice.quiet() // bob does not know alice

	p.bob.ok(watch(p.alice.number))
	p.bob.expect(online(p.alice, true))
	p.alice.expect(online(p.bob, true))

	p.drop(p.bob)
	p.alice.expect(online(p.bob, false))
	p.back(p.bob)
	p.bob.ok(watch(p.alice.number))
	p.bob.expect(online(p.alice, true))
	p.alice.expect(online(p.bob, true))

	// The same device connecting again before the old connection is gone is
	// not something others notice.
	p.back(p.bob)
	p.bob.ok(watch(p.alice.number))
	p.bob.expect(online(p.alice, true))
	p.alice.quiet()

	p.bob.ok(map[string]any{"type": "block", "number": p.alice.number})
	p.alice.expect(online(p.bob, false))
	p.bob.quiet()
	p.bob.ok(map[string]any{"type": "unblock", "number": p.alice.number})
	p.alice.expect(online(p.bob, true))

	p.bob.ok(watch())
	p.alice.expect(online(p.bob, false))
	p.bob.quiet()
}

func TestAContactListHasToMakeSense(t *testing.T) {
	p := newParty(t)
	p.alice.refused("invalid", watch("12"))
	many := []string{}
	for i := 0; i <= maxWatched+1; i++ {
		many = append(many, fmt.Sprint(100000000+i))
	}
	p.alice.refused("limit", watch(many...))
}

// Everybody calling everybody while connections come and go. What it checks is
// that nothing is left standing, and the race detector the rest.
func TestALotAtOnce(t *testing.T) {
	p := newParty(t)
	people := []*person{p.alice, p.bob}
	for i := 0; i < 6; i++ {
		people = append(people, p.person(fmt.Sprintf("%016x", i)))
	}
	var wg sync.WaitGroup
	for i, who := range people {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for round := 0; round < 15; round++ {
				to := people[(i+round+1)%len(people)]
				c := p.connect()
				say := func(s string) {
					select {
					case c.in <- []byte(s):
					case <-c.gone:
					}
				}
				say(fmt.Sprintf(`{"type":"login","id":1,"number":"%s","key":"%s","device":"%s"}`, who.number, who.key, who.device))
				say(fmt.Sprintf(`{"type":"watch","id":2,"numbers":["%s"]}`, to.number))
				say(fmt.Sprintf(`{"type":"call","id":3,"to":"%s"}`, to.number))
				say(fmt.Sprintf(`{"type":"block","id":4,"number":"%s"}`, to.number))
				say(fmt.Sprintf(`{"type":"unblock","id":5,"number":"%s"}`, to.number))
				c.Close("")
			}
		}()
	}
	wg.Wait()
	for i := 0; p.Stats().Calls > 0; i++ {
		if i > 300 {
			t.Fatalf("still standing: %+v", p.Stats())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

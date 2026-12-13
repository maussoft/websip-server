package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// provider is a telephone network that does as it is told.
type provider struct {
	mu   sync.Mutex
	open []*fakeLine
}

type fakeLine struct {
	owner   LineOwner
	account string
	mu      sync.Mutex
	closed  bool
	calls   []*fakeCall
}

type fakeCall struct {
	to     string
	mu     sync.Mutex
	did    []string
	frames [][]byte
}

func (p *provider) Check(account, _ string) (LineInfo, error) {
	if !strings.Contains(account, "@") {
		return LineInfo{}, errors.New("the address has no host in it")
	}
	return LineInfo{Address: account, Incoming: !strings.Contains(account, "outbound")}, nil
}

func (p *provider) Open(account, _ string, owner LineOwner) (Line, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	l := &fakeLine{owner: owner, account: account}
	p.open = append(p.open, l)
	return l, nil
}

func (p *provider) line(i int) *fakeLine {
	p.mu.Lock()
	defer p.mu.Unlock()
	if i >= len(p.open) {
		return nil
	}
	return p.open[i]
}

func (l *fakeLine) Dial(to string) Outside {
	l.mu.Lock()
	defer l.mu.Unlock()
	c := &fakeCall{to: to}
	l.calls = append(l.calls, c)
	return c
}
func (l *fakeLine) Close()         { l.mu.Lock(); defer l.mu.Unlock(); l.closed = true }
func (l *fakeLine) isClosed() bool { l.mu.Lock(); defer l.mu.Unlock(); return l.closed }
func (l *fakeLine) last() *fakeCall {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.calls[len(l.calls)-1]
}

func (c *fakeCall) note(s string)        { c.mu.Lock(); defer c.mu.Unlock(); c.did = append(c.did, s) }
func (c *fakeCall) Answer()              { c.note("answer") }
func (c *fakeCall) Hangup(reason string) { c.note("hangup " + reason) }
func (c *fakeCall) Digits(d string)      { c.note("digits " + d) }
func (c *fakeCall) Restarted()           { c.note("restarted") }
func (c *fakeCall) Audio(f []byte)       { c.mu.Lock(); defer c.mu.Unlock(); c.frames = append(c.frames, f) }
func (c *fakeCall) done() string         { c.mu.Lock(); defer c.mu.Unlock(); return strings.Join(c.did, ", ") }

func until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("waited in vain for %s", what)
		}
	}
}

const sipAccount = "sip:1001@provider.example"

// withLine is a party where Alice has an outside line that works.
func withLine(t *testing.T) (*party, *provider, *fakeLine) {
	p := newParty(t)
	net := &provider{}
	p.cfg.Lines = net
	if got := p.alice.ok(map[string]any{"type": "line-set", "account": sipAccount, "password": "secret"}); got["address"] != sipAccount {
		t.Errorf("setting a line answered %v", got)
	}
	p.alice.expect(map[string]any{"type": "line", "state": "registering", "address": sipAccount})
	l := net.line(0)
	l.owner.LineState(LineRegistered, "")
	p.alice.expect(map[string]any{"type": "line", "state": "registered"})
	return p, net, l
}

func (p *party) dialOut(w *person, to string) string {
	p.t.Helper()
	call := w.ok(map[string]any{"type": "call", "to": to, "via": "line"})["call"].(string)
	w.state("ringing", "")
	return call
}

func TestACallToTheTelephoneNetwork(t *testing.T) {
	p, _, l := withLine(t)
	call := p.dialOut(p.alice, "+31201234567")
	c := l.last()
	if c.to != "+31201234567" {
		t.Errorf("dialled %q", c.to)
	}
	alaw := []byte{3, 0, 0, 0, 1, 0xd5, 0xd5}
	p.alice.speak <- alaw // before there is anybody to hear it

	l.owner.LineEarly(c, "pcma")
	p.alice.expect(map[string]any{"type": "call-state", "state": "ringing", "early": true, "codec": "pcma"})
	l.owner.LineAudio(c, alaw)
	p.alice.hears(alaw)

	l.owner.LineUp(c, "pcma")
	p.alice.expect(map[string]any{"type": "call-state", "call": call, "state": "up", "codec": "pcma"})
	p.alice.speak <- alaw
	until(t, "the audio", func() bool { c.mu.Lock(); defer c.mu.Unlock(); return len(c.frames) > 0 })

	p.alice.ok(map[string]any{"type": "digits", "call": call, "digits": "1#"})
	p.alice.refused("invalid", map[string]any{"type": "digits", "call": call, "digits": "1; DROP"})
	p.bob.ok(map[string]any{"type": "call", "to": p.alice.number})
	p.bob.state("ended", "busy")

	l.owner.LineEnded(c, "hangup", "")
	p.alice.state("ended", "hangup")
	p.alice.refused("no-call", map[string]any{"type": "digits", "call": call, "digits": "1"})
	p.noCalls()
}

func TestWhyACallToTheOutsideFailed(t *testing.T) {
	p, _, l := withLine(t)
	p.dialOut(p.alice, "0000")
	l.owner.LineEnded(l.last(), "failed", "404 Not\nFound")
	p.alice.expect(map[string]any{"type": "call-state", "state": "ended", "reason": "failed", "detail": "404 NotFound"})

	for _, to := range []string{"", "+", "sip:x@y", "1 2", "12a", strings.Repeat("1", 33)} {
		p.alice.refused("invalid", map[string]any{"type": "call", "to": to, "via": "line"})
	}
	p.bob.refused("no-line", map[string]any{"type": "call", "to": "0201234567", "via": "line"})
	l.owner.LineState(LineFailed, "403 Forbidden")
	p.alice.expect(map[string]any{"type": "line", "state": "failed", "detail": "403 Forbidden"})
	p.alice.refused("no-line", map[string]any{"type": "call", "to": "0201234567", "via": "line"})
}

func TestACallFromOutside(t *testing.T) {
	p, _, l := withLine(t)
	c := &fakeCall{}
	l.owner.LineIncoming(c, p.bob.number, "Bank\x00", "pcmu")
	in := p.alice.expect(map[string]any{"type": "incoming", "from": p.bob.number, "name": "Bank", "via": "line"})
	if p.n.rings() != 1 {
		t.Error("the device was not woken")
	}

	second := &fakeCall{}
	l.owner.LineIncoming(second, "1", "", "pcmu")
	if second.done() != "hangup busy" {
		t.Errorf("a second call: %s", second.done())
	}

	p.alice.ok(on("answer", in["call"].(string)))
	p.alice.expect(map[string]any{"type": "call-state", "state": "up", "codec": "pcmu"})
	p.alice.ok(on("hangup", in["call"].(string)))
	p.alice.state("ended", "hangup")
	if c.done() != "answer, hangup hangup" {
		t.Errorf("the line was told %s", c.done())
	}

	// Nobody answers.
	c = &fakeCall{}
	l.owner.LineIncoming(c, "", "", "opus")
	p.alice.expect(map[string]any{"type": "incoming"})
	p.alice.state("ended", "no-answer")
	until(t, "the line", func() bool { return c.done() == "hangup no-answer" })
	p.noCalls()
}

func TestAnOutsideCallSurvivesALostConnection(t *testing.T) {
	p, _, l := withLine(t)
	p.dialOut(p.alice, "0201234567")
	c := l.last()
	l.owner.LineUp(c, "pcma")
	p.alice.expect(map[string]any{"type": "call-state", "state": "up"})
	p.drop(p.alice)
	got := p.back(p.alice)["call"].(map[string]any)
	if got["number"] != "0201234567" || got["state"] != "up" || got["via"] != "line" || got["codec"] != "pcma" {
		t.Errorf("came back to %v", got)
	}
	if c.done() != "restarted" {
		t.Errorf("the line was told %s", c.done())
	}
	p.drop(p.alice)
	until(t, "the end of the call", func() bool { return strings.Contains(c.done(), "hangup failed") })
}

func TestALineLastsAsLongAsSomebodyCanBeReached(t *testing.T) {
	p, net, l := withLine(t)
	p.n.mu.Lock()
	p.n.reachable = map[string]bool{laptop: true}
	p.n.mu.Unlock()
	p.drop(p.alice)
	time.Sleep(1500 * time.Millisecond)
	if l.isClosed() {
		t.Fatal("closed while the device could be woken")
	}
	p.n.mu.Lock()
	p.n.reachable = nil
	p.n.mu.Unlock()
	p.CloseIdleLines()
	if !l.isClosed() {
		t.Fatal("still open with nobody to answer")
	}
	if got := p.back(p.alice)["line"].(map[string]any); got["state"] != "registering" || net.line(1) == nil {
		t.Errorf("the line did not come back: %v", got)
	}
}

func TestALineBelongsToTheAccount(t *testing.T) {
	p, net, l := withLine(t)

	a, _ := p.accounts.Get(p.alice.number)
	if a.Line == nil || a.Line.Password != "secret" {
		t.Fatal("the line was not stored")
	}
	tablet, answer := p.another(p.alice, "cccccccccccccccc")
	p.alice.expect(map[string]any{"type": "account"})
	got := answer["line"].(map[string]any)
	if got["state"] != "registered" || strings.Contains(strings.ToLower(fmt.Sprint(got)), "secret") {
		t.Errorf("the new device got %v", got)
	}
	if l.isClosed() || net.line(1) != nil {
		t.Error("another device touched the line")
	}

	tablet.refused("line", map[string]any{"type": "line-set", "account": "nonsense"})
	tablet.ok(map[string]any{"type": "line-set", "account": "sip:outbound@x"})
	tablet.expect(map[string]any{"type": "line", "state": "outbound"})
	p.alice.expect(map[string]any{"type": "line", "state": "outbound"})
	if !l.isClosed() {
		t.Error("the old line is still open")
	}
	l.owner.LineState(LineFailed, "late news")
	tablet.quiet()

	tablet.ok(map[string]any{"type": "line-remove"})
	if got := p.alice.next(); got["type"] != "line" || got["address"] != nil {
		t.Errorf("the other device was told %v", got)
	}
	if a, _ := p.accounts.Get(p.alice.number); a.Line != nil || !net.line(1).isClosed() {
		t.Error("the line is still there")
	}
}

func TestAfterARestartOnlyTheLinesOfWhoCanBeWokenOpen(t *testing.T) {
	p, _, _ := withLine(t)
	saved, err := json.Marshal(p.accounts.Snapshot())
	if err != nil {
		t.Fatal(err)
	}
	var loaded []Account
	after := NewAccounts("100", 0, nil)
	if err := json.Unmarshal(saved, &loaded); err != nil {
		t.Fatal(err)
	}
	if err := after.Restore(loaded); err != nil {
		t.Fatal(err)
	}
	for _, reachable := range []bool{true, false} {
		net := &provider{}
		h := NewHub(Config{Accounts: after, Lines: net, Notifier: &notifier{reachable: map[string]bool{laptop: reachable}}})
		h.OpenLines()
		if (net.line(0) != nil) != reachable {
			t.Errorf("reachable %v, line %v", reachable, net.line(0))
		}
	}
}

func TestAServerWithoutLines(t *testing.T) {
	p := newParty(t)
	p.alice.refused("no-line", map[string]any{"type": "line-set", "account": sipAccount})
	p.alice.refused("no-line", map[string]any{"type": "call", "to": "0201234567", "via": "line"})
}

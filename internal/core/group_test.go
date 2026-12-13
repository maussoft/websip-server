package core

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
)

// founder is somebody's device with the key of a group.
type founder struct {
	key   *ecdsa.PrivateKey
	owner string
	at    int64
}

func newFounder(t *testing.T, owner string) *founder {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return &founder{key: key, owner: owner}
}

// list is the next one, signed.
func (f *founder) list(name string, members ...string) *Group {
	f.at++
	pub := append([]byte{4}, f.key.X.FillBytes(make([]byte, 32))...)
	pub = append(pub, f.key.Y.FillBytes(make([]byte, 32))...)
	id := sha256.Sum256(pub)
	g := &Group{ID: base64.RawURLEncoding.EncodeToString(id[:]), Pub: base64.RawURLEncoding.EncodeToString(pub),
		Version: f.at, Owner: f.owner, Members: members, Name: name}
	return f.sign(g)
}

func (f *founder) sign(g *Group) *Group {
	hash := sha256.Sum256(g.signed())
	r, s, _ := ecdsa.Sign(rand.Reader, f.key, hash[:])
	g.Sig = base64.RawURLEncoding.EncodeToString(append(r.FillBytes(make([]byte, 32)), s.FillBytes(make([]byte, 32))...))
	return g
}

type group struct {
	*party
	carol *person
	f     *founder
	g     *Group
}

// newGroup is three people, in a group that alice started.
func newGroup(t *testing.T) *group {
	p := newParty(t)
	g := &group{party: p, carol: p.person("cccccccccccccccc"), f: newFounder(t, p.alice.number)}
	g.g = g.f.list("Friday", p.alice.number, p.bob.number, g.carol.number)
	return g
}

func (g *group) write(msg string, to ...string) map[string]any {
	return map[string]any{"type": "message", "msg": msg, "text": "hello", "numbers": to, "group": g.g}
}

func (g *group) call(to ...string) map[string]any {
	return map[string]any{"type": "call", "numbers": to, "group": g.g}
}

// room is what somebody hears of the call, as who is in it and for whom it rings.
func (w *person) room(t *testing.T, people, ringing []string) map[string]any {
	t.Helper()
	m := w.expect(map[string]any{"type": "group-call"})
	if m["over"] == true {
		t.Fatalf("the call is over: %v", m)
	}
	var in, rung []string
	for _, p := range m["people"].([]any) {
		in = append(in, p.(map[string]any)["number"].(string))
	}
	for _, n := range m["ringing"].([]any) {
		rung = append(rung, n.(string))
	}
	if !slices.Equal(in, people) || !slices.Equal(rung, ringing) {
		t.Fatalf("heard of %v and %v, want %v and %v", in, rung, people, ringing)
	}
	return m
}

func TestAMessageToAGroup(t *testing.T) {
	g := newGroup(t)
	alice, bob, carol := g.alice, g.bob, g.carol
	if got := alice.ok(g.write("m1", bob.number, carol.number)); len(got["gone"].([]any)) != 0 {
		t.Errorf("gone is %v", got["gone"])
	}
	for _, w := range []*person{bob, carol} {
		m := w.expect(map[string]any{"type": "message", "from": alice.number, "msg": "m1", "text": "hello"})
		names := m["usernames"].([]any)
		if list := m["group"].(map[string]any); list["sig"] != g.g.Sig || list["name"] != "Friday" || names[1] != g.accounts.Username(bob.number) {
			t.Errorf("got the group %v and %v", list, names)
		}
	}
	bob.in <- []byte(`{"type":"received","to":"` + alice.number + `","msg":"m1"}`)
	alice.expect(map[string]any{"type": "received", "from": bob.number, "msg": "m1"})

	// Who is not there is waited for by themselves.
	g.drop(carol)
	bob.ok(map[string]any{"type": "message", "msg": "m2", "text": "hi", "numbers": []string{alice.number, carol.number}, "group": g.g})
	bob.expect(map[string]any{"type": "waiting", "to": carol.number, "msg": "m2"})
	alice.expect(map[string]any{"type": "message", "from": bob.number})
	g.back(carol)
	// She had m1 and did not say so, so alice sends it again as well.
	alice.expect(map[string]any{"type": "ready", "number": carol.number})
	bob.expect(map[string]any{"type": "ready", "number": carol.number})
}

func TestAListThatIsNotInOrder(t *testing.T) {
	g := newGroup(t)
	alice, bob, carol := g.alice, g.bob, g.carol
	for name, spoil := range map[string]func(*Group){
		"another name":   func(l *Group) { l.Name = "Monday" },
		"another member": func(l *Group) { l.Members = append(l.Members, "100999999") },
		"another owner":  func(l *Group) { l.Owner = bob.number },
		"another id":     func(l *Group) { l.ID = newFounder(t, alice.number).list("").ID },
		"no signature":   func(l *Group) { l.Sig = "" },
		"no key":         func(l *Group) { l.Pub = "" },
		"a key that is not on the curve": func(l *Group) {
			l.Pub = base64.RawURLEncoding.EncodeToString(append([]byte{4}, make([]byte, 64)...))
		},
		"somebody twice": func(l *Group) { l.Members = append(l.Members, bob.number); g.f.sign(l) },
		"a line break":   func(l *Group) { l.Name = "a\nb"; g.f.sign(l) },
		"text that turns": func(l *Group) {
			l.Name = "a\u202eb"
			g.f.sign(l)
		},
		"a long name":   func(l *Group) { l.Name = strings.Repeat("é", maxGroupName+1); g.f.sign(l) },
		"without owner": func(l *Group) { l.Members = l.Members[1:]; g.f.sign(l) },
		"nine people": func(l *Group) {
			for i := 0; len(l.Members) < 9; i++ {
				l.Members = append(l.Members, "10011100"+string(rune('0'+i)))
			}
			g.f.sign(l)
		},
	} {
		l := *g.g
		l.Members = slices.Clone(l.Members)
		spoil(&l)
		m := g.write("m1", bob.number)
		m["group"] = &l
		if got := alice.ask(m); got["code"] != "invalid" {
			t.Errorf("%s got %v", name, got)
		}
	}
	bob.quiet()

	stranger := g.person("dddddddddddddddd")
	stranger.refused("invalid", g.write("m1", bob.number))                                                                     // is not in it
	alice.refused("invalid", g.write("m1", stranger.number))                                                                   // neither is who it is for
	alice.refused("invalid", g.write("m1", alice.number))                                                                      // to herself
	bob.refused("invalid", map[string]any{"type": "group-list", "msg": "l1", "numbers": []string{carol.number}, "group": g.g}) // is not the owner

	// Full names of 40 characters are fine, whatever is in them.
	m := g.write("m2", bob.number)
	m["group"] = g.f.list(strings.Repeat("é", maxGroupName), alice.number, bob.number)
	alice.ok(m)
}

func TestANewList(t *testing.T) {
	g := newGroup(t)
	alice, bob, carol := g.alice, g.bob, g.carol
	next := g.f.list("", alice.number, bob.number)
	// Also to her who is not on it any more, or she would not know.
	alice.ok(map[string]any{"type": "group-list", "msg": "l1", "numbers": []string{bob.number, carol.number}, "group": next})
	for _, w := range []*person{bob, carol} {
		m := w.expect(map[string]any{"type": "group-list", "from": alice.number, "msg": "l1"})
		if m["group"].(map[string]any)["version"] != float64(2) {
			t.Errorf("got %v", m)
		}
	}
}

func TestPeopleInAGroupWhoDoNotExistAreLimited(t *testing.T) {
	g := newGroup(t)
	alice, bob := g.alice, g.bob
	try := func(members ...string) map[string]any {
		return map[string]any{"type": "message", "msg": "m", "text": "x", "numbers": []string{bob.number},
			"group": g.f.list("", append([]string{alice.number, bob.number}, members...)...)}
	}
	gone := "100111111"
	m := try(gone)
	m["numbers"] = []string{bob.number, gone}
	if got := alice.ok(m)["gone"].([]any); len(got) != 1 || got[0] != gone {
		t.Errorf("gone is %v", got)
	}
	for i := 0; i < 20; i++ {
		alice.ok(m) // the same list costs nothing more
	}
	alice.ok(try("100111112", "100111113", "100111114", "100111115", "100111116", "100111117"))
	alice.refused("limit", try("100111118", "100111119", "100111120", "100111121"))
}

func TestTypingAndLeavingAGroup(t *testing.T) {
	g := newGroup(t)
	g.alice.ok(map[string]any{"type": "block", "number": g.carol.number})
	id := map[string]any{"id": g.g.ID}
	for _, typ := range []string{"typing", "group-leave"} {
		g.carol.ok(still())
		g.carol.in <- []byte(`{"type":"` + typ + `","numbers":["` + g.alice.number + `","` + g.bob.number + `"],"group":{"id":"` + g.g.ID + `"}}`)
		if m := g.bob.expect(map[string]any{"type": typ, "from": g.carol.number}); m["group"].(map[string]any)["id"] != id["id"] {
			t.Errorf("got %v", m)
		}
	}
	g.alice.quiet()
}

func TestAGroupCall(t *testing.T) {
	g := newGroup(t)
	alice, bob, carol := g.alice, g.bob, g.carol
	a, b, c := alice.number, bob.number, carol.number
	id := alice.ok(g.call(b, c))["call"].(string)
	alice.room(t, []string{a}, []string{b, c})
	m := bob.room(t, []string{a}, []string{b, c})
	if m["from"] != a || m["username"] != g.accounts.Username(a) || m["seconds"] != nil {
		t.Errorf("bob heard %v", m)
	}
	carol.room(t, []string{a}, []string{b, c})
	for i := 0; g.n.rings() < 2; i++ {
		if i > 1000 {
			t.Fatalf("rung %d, want 2", g.n.rings())
		}
		time.Sleep(time.Millisecond)
	}
	if g.Stats().Calls != 1 {
		t.Errorf("there are %d calls", g.Stats().Calls)
	}
	// Nobody gets through to who is in it or is rung for.
	stranger := g.person("dddddddddddddddd")
	stranger.ok(map[string]any{"type": "call", "to": b})
	stranger.state("ended", "busy")

	slot := bob.ok(on("join", id))["slot"].(float64)
	for _, w := range []*person{alice, bob, carol} {
		if m := w.room(t, []string{a, b}, []string{c}); m["seconds"] != float64(0) {
			t.Errorf("it has taken %v", m["seconds"])
		}
	}
	bob.refused("busy", on("join", id))
	carol.ok(on("decline", id))
	for _, w := range []*person{alice, bob, carol} {
		w.room(t, []string{a, b}, nil)
	}

	// Audio comes with who it is from, and only to those who are in it.
	bob.speak <- opus(7)
	select {
	case got := <-alice.hear:
		want := append([]byte{frameVoice, byte(slot)}, opus(7)[1:]...)
		if !bytes.Equal(got, want) {
			t.Errorf("heard %v, want %v", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("heard nothing")
	}
	carol.speak <- opus(8)
	bob.in <- []byte(`{"type":"mute","call":"` + id + `","muted":true}`)
	alice.expect(map[string]any{"type": "mute", "number": b, "muted": true})

	// She did not want to, and changes her mind.
	if got := carol.ok(on("join", id))["slot"]; got == slot || got == float64(0) {
		t.Errorf("got the slot %v of somebody else", got)
	}
	for _, w := range []*person{alice, bob, carol} {
		if m := w.room(t, []string{a, b, c}, nil); m["people"].([]any)[1].(map[string]any)["muted"] != true {
			t.Errorf("bob is not muted in %v", m)
		}
	}
	select {
	case <-alice.hear:
		t.Error("somebody was heard who was not in the call")
	default:
	}

	// Whoever started it can go, and it goes on.
	alice.ok(on("hangup", id))
	for _, w := range []*person{alice, bob, carol} {
		w.room(t, []string{b, c}, nil)
	}
	bob.ok(on("hangup", id))
	for _, w := range []*person{alice, bob, carol} {
		w.expect(map[string]any{"type": "group-call", "over": true, "reason": "hangup"})
	}
	if len(g.rooms) != 0 || len(g.joined) != 0 {
		t.Errorf("left are %v and %v", g.rooms, g.joined)
	}
}

func TestAGroupCallThatNobodyJoins(t *testing.T) {
	g := newGroup(t)
	g.alice.ok(g.call(g.bob.number, g.carol.number))
	for _, w := range []*person{g.alice, g.bob, g.carol} {
		w.expect(map[string]any{"type": "group-call", "over": nil})
		w.expect(map[string]any{"type": "group-call", "over": true, "reason": "no-answer"})
	}
	g.alice.dial(g.bob.number) // and then everybody is free again
}

func TestTheSecondWhoCallsAGroupJoinsTheFirst(t *testing.T) {
	g := newGroup(t)
	a, b, c := g.alice.number, g.bob.number, g.carol.number
	id := g.alice.ok(g.call(b, c))["call"]
	g.bob.room(t, []string{a}, []string{b, c})
	if got := g.bob.ok(g.call(a, c))["call"]; got != id {
		t.Errorf("got the call %v, want %v", got, id)
	}
	g.bob.room(t, []string{a, b}, []string{c})
	g.bob.refused("busy", g.call(a, c))
}

func TestComingBackToAGroupCall(t *testing.T) {
	g := newGroup(t)
	alice, bob, carol := g.alice, g.bob, g.carol
	a, b, c := alice.number, bob.number, carol.number
	g.drop(carol)
	id := alice.ok(g.call(b, c))["call"].(string)
	alice.room(t, []string{a}, []string{b, c})
	bob.room(t, []string{a}, []string{b, c})
	slot := bob.ok(on("join", id))["slot"]
	alice.room(t, []string{a, b}, []string{c})
	bob.room(t, []string{a, b}, []string{c})
	g.back(carol) // in time to hear it ring
	carol.room(t, []string{a, b}, []string{c})
	carol.ok(on("decline", id))
	alice.room(t, []string{a, b}, nil)

	g.drop(bob)
	if there := g.back(bob)["call"].(map[string]any); there["call"] != id || there["group"] != g.g.ID {
		t.Errorf("came back to %v", there)
	}
	m := bob.room(t, []string{a, b}, nil)
	if m["people"].([]any)[1].(map[string]any)["slot"] == slot {
		t.Error("his numbering may start again, and he has the same slot")
	}
	alice.room(t, []string{a, b}, nil)

	g.drop(bob)
	alice.expect(map[string]any{"type": "group-call", "over": true, "reason": "failed"})
}

func TestAnotherListDuringACall(t *testing.T) {
	g := newGroup(t)
	alice, bob, carol := g.alice, g.bob, g.carol
	dave := g.person("dddddddddddddddd")
	a, b, c, d := alice.number, bob.number, carol.number, dave.number
	id := alice.ok(g.call(b, c))["call"].(string)
	bob.next()
	carol.next()
	bob.ok(on("join", id))
	carol.next()
	carol.ok(on("join", id))
	dave.refused("no-call", on("join", id))
	for len(alice.out) > 0 {
		alice.next()
	}
	list := map[string]any{"type": "group-list", "msg": "l1", "numbers": []string{b, c, d}, "group": g.f.list("", a, b, d)}
	alice.in <- marshal(t, list)
	carol.next() // that she was in it
	carol.expect(map[string]any{"type": "group-call", "over": true, "reason": "removed"})
	carol.expect(map[string]any{"type": "group-list"})
	carol.refused("no-call", on("join", id))
	dave.room(t, []string{a, b}, nil)
	dave.expect(map[string]any{"type": "group-list"})
	dave.ok(on("join", id))
	dave.room(t, []string{a, b, d}, nil)
}

func TestWhoBlockedTheCallerIsNotToldOfAGroupCall(t *testing.T) {
	g := newGroup(t)
	g.carol.ok(map[string]any{"type": "block", "number": g.alice.number})
	id := g.alice.ok(g.call(g.bob.number, g.carol.number))["call"].(string)
	g.alice.room(t, []string{g.alice.number}, []string{g.bob.number, g.carol.number}) // as if it rings
	g.carol.quiet()
	g.carol.refused("no-call", on("join", id))

	// And somebody who has enough of it while it rings.
	g.bob.next()
	g.bob.in <- marshal(t, map[string]any{"type": "block", "number": g.alice.number})
	g.bob.expect(map[string]any{"type": "group-call", "over": true, "reason": "declined"})
	g.alice.refused("busy", map[string]any{"type": "call", "to": g.bob.number}) // for her it goes on
	g.alice.expect(map[string]any{"type": "group-call", "over": true, "reason": "no-answer"})
}

func TestLeavingAGroupAndDeletingAnAccountDuringACall(t *testing.T) {
	g := newGroup(t)
	alice, bob, carol := g.alice, g.bob, g.carol
	a, b, c := alice.number, bob.number, carol.number
	id := alice.ok(g.call(b, c))["call"].(string)
	alice.next()
	bob.next()
	carol.next()
	bob.ok(on("join", id))
	for _, w := range []*person{alice, bob, carol} {
		w.room(t, []string{a, b}, []string{c})
	}
	carol.in <- marshal(t, map[string]any{"type": "group-leave", "numbers": []string{a, b}, "group": map[string]any{"id": g.g.ID}})
	carol.expect(map[string]any{"type": "group-call", "over": true})
	alice.room(t, []string{a, b}, nil)
	alice.expect(map[string]any{"type": "group-leave", "from": c})
	bob.in <- marshal(t, map[string]any{"type": "delete", "key": bob.key})
	alice.expect(map[string]any{"type": "group-call", "over": true})
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.rooms) != 0 || len(g.joined) != 0 {
		t.Errorf("left are %v and %v", g.rooms, g.joined)
	}
}

func marshal(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

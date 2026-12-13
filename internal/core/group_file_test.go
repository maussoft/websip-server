package core

import (
	"bytes"
	"testing"
)

func newFileGroup(t *testing.T) *group {
	g := newGroup(t)
	g.cfg.MaxFile, g.cfg.MaxGroupFile = 1<<20, 1000
	return g
}

func (g *group) offer(file string, size int, to ...string) map[string]any {
	return map[string]any{"type": "file-offer", "file": file, "name": "menu.pdf", "size": size, "pub": somePub, "numbers": to, "group": g.g}
}

// goes is somebody hearing that a file starts, and returns their connection for it.
func (g *group) goes(w *person, with, file string) *client {
	g.t.Helper()
	return g.courier(w.expect(map[string]any{"type": "file-go", "with": with, "file": file})["token"].(string))
}

func (g *group) carries(from, to *client) {
	g.t.Helper()
	from.speak <- piece(1, 10)
	if got := <-to.hear; !bytes.Equal(got, piece(1, 10)) {
		g.t.Errorf("received %v", got)
	}
	to.in <- []byte("done")
	from.ended()
	to.ended()
}

func TestAFileForAGroupGoesToOneAtATime(t *testing.T) {
	g := newFileGroup(t)
	a, b, c := g.alice.number, g.bob.number, g.carol.number
	g.alice.ok(g.offer("f1", 10, b, c))
	for _, w := range []*person{g.bob, g.carol} {
		m := w.expect(map[string]any{"type": "file-offer", "from": a, "file": "f1", "size": float64(10)})
		if m["group"].(map[string]any)["id"] != g.g.ID || len(m["usernames"].([]any)) != 3 {
			t.Errorf("got %v", m)
		}
	}
	if got := g.carol.ok(accept(a, "f1")); got["queued"] != nil {
		t.Errorf("the first one waits: %v", got)
	}
	g.alice.expect(map[string]any{"type": "file-accept", "from": c, "queued": nil})
	from, to := g.goes(g.alice, c, "f1"), g.goes(g.carol, a, "f1")
	if got := g.bob.ok(accept(a, "f1")); got["queued"] != true {
		t.Errorf("the second one does not wait: %v", got)
	}
	g.alice.expect(map[string]any{"type": "file-accept", "from": b, "queued": true})
	g.bob.quiet()

	// Another file does not wait for it, whether that is for one person or a group.
	dave := g.person("dddddddddddddddd")
	g.alice.ok(offer(dave.number, "f2", 10))
	dave.next()
	dave.ok(accept(a, "f2"))
	dave.expect(map[string]any{"type": "file-go"})
	g.alice.expect(map[string]any{"type": "file-accept", "from": dave.number})
	g.alice.expect(map[string]any{"type": "file-go", "file": "f2"})
	g.alice.ok(g.offer("f3", 10, b, c))
	g.carol.next()
	g.bob.next()
	if got := g.bob.ok(accept(a, "f3")); got["queued"] != nil {
		t.Errorf("another file waits: %v", got)
	}
	g.bob.expect(map[string]any{"type": "file-go"})
	g.alice.expect(map[string]any{"type": "file-accept", "from": b})
	g.alice.expect(map[string]any{"type": "file-go", "file": "f3"})

	g.carries(from, to)
	g.alice.expect(map[string]any{"type": "file-accept", "from": b, "queued": nil})
	g.carries(g.goes(g.alice, b, "f1"), g.goes(g.bob, a, "f1"))
}

func TestTheQueueGoesOnWhenSomebodyStops(t *testing.T) {
	g := newFileGroup(t)
	dave := g.person("dddddddddddddddd")
	a, b, c, d := g.alice.number, g.bob.number, g.carol.number, dave.number
	g.g = g.f.list("", a, b, c, d)
	g.alice.ok(g.offer("f1", 10, b, c, d))
	for _, w := range []*person{g.bob, g.carol, dave} {
		w.next()
		w.ok(accept(a, "f1"))
	}
	g.bob.expect(map[string]any{"type": "file-go"})
	for _, typ := range []string{"file-accept", "file-go", "file-accept", "file-accept"} {
		g.alice.expect(map[string]any{"type": typ})
	}
	cancel := func(number string) map[string]any {
		return map[string]any{"type": "file-cancel", "to": number, "file": "f1"}
	}
	g.carol.ok(cancel(a)) // who was waiting
	g.alice.expect(map[string]any{"type": "file-cancel", "from": c, "reason": "cancelled"})
	dave.quiet()
	g.alice.in <- marshal(t, cancel(b)) // who was getting it
	g.bob.expect(map[string]any{"type": "file-cancel", "from": a})
	g.alice.expect(map[string]any{"type": "file-accept", "from": d})
	g.carries(g.goes(g.alice, d, "f1"), g.goes(dave, a, "f1"))
	g.noFiles()
}

func TestWhoIsAwayIsPassedOverInTheQueue(t *testing.T) {
	g := newFileGroup(t)
	dave := g.person("dddddddddddddddd")
	a, b, c, d := g.alice.number, g.bob.number, g.carol.number, dave.number
	g.g = g.f.list("", a, b, c, d)
	g.alice.ok(g.offer("f1", 10, b, c, d))
	for _, w := range []*person{g.bob, g.carol, dave} {
		w.next()
		w.ok(accept(a, "f1"))
	}
	for _, typ := range []string{"file-accept", "file-go", "file-accept", "file-accept"} {
		g.alice.expect(map[string]any{"type": typ})
	}
	g.drop(g.carol)
	g.bob.expect(map[string]any{"type": "file-go"})
	g.bob.ok(map[string]any{"type": "file-cancel", "to": a, "file": "f1"})
	g.alice.expect(map[string]any{"type": "file-cancel", "from": b})
	g.alice.expect(map[string]any{"type": "file-accept", "from": d})
	from, to := g.goes(g.alice, d, "f1"), g.goes(dave, a, "f1")
	if got := g.back(g.carol)["queued"].([]any); len(got) != 1 {
		t.Errorf("in the queue are %v", got)
	}
	g.carol.quiet()
	g.alice.expect(map[string]any{"type": "ready", "number": c})
	g.carries(from, to)
	g.alice.expect(map[string]any{"type": "file-accept", "from": c})
	g.goes(g.alice, c, "f1")
	g.goes(g.carol, a, "f1")
}

func TestWhoStaysAwayLosesTheirPlace(t *testing.T) {
	g := newFileGroup(t)
	a, b, c := g.alice.number, g.bob.number, g.carol.number
	g.alice.ok(g.offer("f1", 10, b, c))
	for _, w := range []*person{g.bob, g.carol} {
		w.next()
		w.ok(accept(a, "f1"))
	}
	for _, typ := range []string{"file-accept", "file-go", "file-accept"} {
		g.alice.expect(map[string]any{"type": typ})
	}
	g.drop(g.carol)
	g.alice.expect(map[string]any{"type": "file-cancel", "from": c, "reason": "failed"})
	if got := g.back(g.carol)["queued"].([]any); len(got) != 0 {
		t.Errorf("in the queue are %v", got)
	}
}

func TestOffersToAGroupThatAreRefused(t *testing.T) {
	g := newFileGroup(t)
	stranger := g.person("dddddddddddddddd")
	b := g.bob.number
	g.alice.refused("too-large", g.offer("f1", 1001, b))
	g.alice.refused("invalid", g.offer("f1", 10))
	g.alice.refused("invalid", g.offer("f1", 10, b, b))
	g.alice.refused("invalid", g.offer("f1", 10, g.alice.number))
	g.alice.refused("invalid", g.offer("f1", 10, stranger.number))
	stranger.refused("invalid", g.offer("f1", 10, b))
	g.noFiles()
	g.cfg.MaxFile = 5 // which is for all of them
	g.alice.refused("too-large", g.offer("f1", 10, b))
	g.bob.quiet()
}

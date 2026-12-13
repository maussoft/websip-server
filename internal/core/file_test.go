package core

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

var somePub = strings.Repeat("A", 43)

func offer(to, file string, size int) map[string]any {
	return map[string]any{"type": "file-offer", "to": to, "file": file, "name": "report.pdf", "size": size, "pub": somePub}
}

func accept(to, file string) map[string]any {
	return map[string]any{"type": "file-accept", "to": to, "file": file, "pub": somePub}
}

func filesParty(t *testing.T) *party {
	p := newParty(t)
	p.cfg.MaxFile = 1 << 20
	return p
}

// courier opens a file connection with a token.
func (p *party) courier(token string) *client {
	c := &client{
		t: p.t, in: make(chan []byte), speak: make(chan []byte), out: make(chan []byte, 100),
		hear: make(chan []byte), gone: make(chan struct{}),
	}
	go p.ServeFile(c)
	c.in <- []byte(token)
	return c
}

// agreed offers a file, accepts it, and opens both connections.
func (p *party) agreed(size int) (from, to *client) {
	p.t.Helper()
	p.alice.ok(offer(p.bob.number, "f1", size))
	p.bob.expect(map[string]any{"type": "file-offer", "from": p.alice.number, "file": "f1", "name": "report.pdf", "size": float64(size), "pub": somePub})
	p.bob.ok(accept(p.alice.number, "f1"))
	p.alice.expect(map[string]any{"type": "file-accept", "from": p.bob.number, "file": "f1", "pub": somePub})
	out := p.alice.expect(map[string]any{"type": "file-go", "with": p.bob.number, "file": "f1"})
	in := p.bob.expect(map[string]any{"type": "file-go", "with": p.alice.number, "file": "f1"})
	if out["token"] == in["token"] {
		p.t.Error("both have the same token")
	}
	return p.courier(out["token"].(string)), p.courier(in["token"].(string))
}

func (p *party) noFiles() {
	p.t.Helper()
	until(p.t, "the files to be gone", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return len(p.files) == 0 && len(p.tickets) == 0
	})
}

func piece(b byte, n int) []byte { return bytes.Repeat([]byte{b}, n+sealed) }

func TestAFileGoesAcross(t *testing.T) {
	p := filesParty(t)
	from, to := p.agreed(15)
	for _, want := range [][]byte{piece(1, 10), piece(2, 5)} {
		from.speak <- want
		if got := <-to.hear; !bytes.Equal(got, want) {
			t.Errorf("received %v", got)
		}
	}
	to.in <- []byte("done")
	from.ended()
	to.ended()
	p.noFiles()
	p.alice.quiet()
	p.bob.quiet()
}

func TestNothingIsReadBeforeTheLastPieceIsTaken(t *testing.T) {
	p := filesParty(t)
	from, to := p.agreed(100)
	from.speak <- piece(1, 10) // taken by the server, and not yet by the receiver
	select {
	case from.speak <- piece(2, 10):
		t.Error("the server is collecting pieces")
	case <-time.After(100 * time.Millisecond):
	}
	<-to.hear
	from.speak <- piece(2, 10)
}

func TestMoreThanWasOfferedIsCutOff(t *testing.T) {
	p := filesParty(t)
	from, to := p.agreed(10)
	from.speak <- piece(1, 11)
	from.ended()
	to.ended()
	for _, w := range []*person{p.alice, p.bob} {
		w.expect(map[string]any{"type": "file-cancel", "file": "f1", "reason": "failed"})
	}
	p.noFiles()
}

func TestAFileEndsWhenOneSideIsGone(t *testing.T) {
	for _, who := range []int{sending, receiving} {
		p := filesParty(t)
		from, to := p.agreed(100)
		[]*client{from, to}[who].Close("")
		from.ended()
		to.ended()
		p.alice.expect(map[string]any{"type": "file-cancel", "reason": "failed"})
		p.noFiles()
	}
}

func TestEitherSideCanCancel(t *testing.T) {
	p := filesParty(t)
	p.alice.ok(offer(p.bob.number, "f0", 5))
	p.bob.expect(map[string]any{"type": "file-offer"})
	p.bob.ok(map[string]any{"type": "file-cancel", "to": p.alice.number, "file": "f0"})
	p.alice.expect(map[string]any{"type": "file-cancel", "from": p.bob.number, "file": "f0", "reason": "cancelled"})

	from, to := p.agreed(100)
	p.alice.ok(map[string]any{"type": "file-cancel", "to": p.bob.number, "file": "f1"})
	p.bob.expect(map[string]any{"type": "file-cancel", "from": p.alice.number, "file": "f1", "reason": "cancelled"})
	from.ended()
	to.ended()
	p.noFiles()
}

func TestATokenWorksOnce(t *testing.T) {
	p := filesParty(t)
	p.agreed(100)
	p.courier("nonsense").ended()
	p.alice.refused("invalid", accept("1", "f1"))
	p.bob.refused("no-file", accept(p.alice.number, "f1")) // it is on its way
	p.bob.refused("no-file", accept(p.alice.number, "other"))
	// Nobody can accept what was offered to somebody else.
	eve := p.person("eeeeeeeeeeeeeeee")
	p.alice.ok(offer(p.bob.number, "f2", 1))
	eve.refused("no-file", accept(p.alice.number, "f2"))
}

func TestAnOfferWaitsLikeAMessage(t *testing.T) {
	p := filesParty(t)
	p.drop(p.bob)
	p.alice.ok(offer(p.bob.number, "f1", 5))
	p.alice.expect(map[string]any{"type": "waiting", "to": p.bob.number, "msg": "f1"})
	if len(p.n.messages()) != 1 {
		t.Error("bob was not told")
	}
	p.back(p.bob)
	p.alice.expect(map[string]any{"type": "ready", "number": p.bob.number})
	p.alice.ok(offer(p.bob.number, "f1", 5))
	p.bob.expect(map[string]any{"type": "file-offer", "from": p.alice.number})
	p.bob.hint(received(p.alice.number, "f1"))
	p.alice.expect(map[string]any{"type": "received", "msg": "f1"})

	// The sender is away, and with them the file.
	p.drop(p.alice)
	p.bob.refused("away", accept(p.alice.number, "f1"))
	p.back(p.alice)
	p.bob.refused("no-file", accept(p.alice.number, "f1"))
	again := offer(p.bob.number, "f1", 5)
	again["known"] = true
	p.alice.ok(again)
	p.bob.quiet()
	p.bob.ok(accept(p.alice.number, "f1"))
}

func TestABlockedSenderOffersNothing(t *testing.T) {
	p := filesParty(t)
	p.bob.ok(map[string]any{"type": "block", "number": p.alice.number})
	p.alice.ok(offer(p.bob.number, "f1", 5))
	p.alice.expect(map[string]any{"type": "waiting", "to": p.bob.number, "msg": "f1"})
	p.alice.ok(map[string]any{"type": "file-cancel", "to": p.bob.number, "file": "f1"})
	p.bob.quiet()

	p = filesParty(t)
	from, _ := p.agreed(100)
	p.bob.in <- []byte(`{"type": "block", "id": 99, "number": "` + p.alice.number + `"}`)
	p.bob.expect(map[string]any{"type": "file-cancel", "file": "f1"})
	p.bob.expect(map[string]any{"type": "ok"})
	from.ended()
}

func TestOffersThatAreRefused(t *testing.T) {
	p := filesParty(t)
	for field, bad := range map[string]any{"size": -1, "name": "\n", "pub": "short", "file": "", "to": p.alice.number} {
		m := offer(p.bob.number, "f1", 5)
		m[field] = bad
		p.alice.refused("invalid", m)
	}
	p.alice.refused("too-large", offer(p.bob.number, "f1", 1<<20+1))
	p.alice.refused("number", offer("100999999", "f1", 5))
}

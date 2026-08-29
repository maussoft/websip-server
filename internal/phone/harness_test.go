package phone

import (
	"encoding/json"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/mevdschee/websocket-audio-server/internal/ws"
)

// fakeBrowser stands in for the page: it speaks the hub's connection interface
// and records what the room sends it.
type fakeBrowser struct {
	out chan message // toward the hub

	mu      sync.Mutex
	control []map[string]any
	audio   int
	bytes   int
	kinds   map[byte]int

	closeOnce sync.Once
	closed    chan struct{}
	wake      chan struct{}
}

func newFakeBrowser() *fakeBrowser {
	return &fakeBrowser{
		out:    make(chan message, 64),
		kinds:  map[byte]int{},
		closed: make(chan struct{}),
		wake:   make(chan struct{}, 64),
	}
}

func (b *fakeBrowser) say(v any) {
	raw, _ := json.Marshal(v)
	select {
	case b.out <- message{ws.OpText, raw}:
	case <-b.closed:
	}
}

func (b *fakeBrowser) sendAudio(kind byte, seq uint32, payload []byte) {
	select {
	case b.out <- message{ws.OpBinary, audioFrame(kind, seq, payload)}:
	default:
	}
}

func (b *fakeBrowser) ReadMessage() (byte, []byte, error) {
	select {
	case m := <-b.out:
		return m.op, m.data, nil
	case <-b.closed:
		return 0, nil, io.EOF
	}
}

func (b *fakeBrowser) WriteMessage(op byte, payload []byte) error {
	b.mu.Lock()
	if op == ws.OpText {
		var m map[string]any
		if json.Unmarshal(payload, &m) == nil {
			b.control = append(b.control, m)
		}
	} else if len(payload) > 5 {
		b.audio++
		b.bytes += len(payload)
		b.kinds[payload[0]]++
	}
	b.mu.Unlock()
	select {
	case b.wake <- struct{}{}:
	default:
	}
	return nil
}

func (b *fakeBrowser) Ping() error { return nil }
func (b *fakeBrowser) Close(uint16, string) error {
	b.closeOnce.Do(func() { close(b.closed) })
	return nil
}
func (b *fakeBrowser) RemoteAddr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)} }

// mark notes how much has been said already, so a later wait can ignore it.
// Without it a test that runs two calls matches the first call's messages
// again and passes without ever looking at the second.
func (b *fakeBrowser) mark() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.control)
}

// awaitFrom is await, starting from a mark rather than from the beginning.
func (b *fakeBrowser) awaitFrom(t *testing.T, from int, typ string, want func(map[string]any) bool, d time.Duration) map[string]any {
	t.Helper()
	deadline := time.After(d)
	seen := from
	for {
		b.mu.Lock()
		msgs := b.control[seen:]
		seen = len(b.control)
		b.mu.Unlock()
		for _, m := range msgs {
			if m["type"] == typ && (want == nil || want(m)) {
				return m
			}
		}
		select {
		case <-b.wake:
		case <-time.After(50 * time.Millisecond):
		case <-deadline:
			b.mu.Lock()
			defer b.mu.Unlock()
			t.Fatalf("no %q within %v after the mark; saw %v", typ, d, b.control[from:])
		}
	}
}

// await waits for a control message of the given type that satisfies want.
func (b *fakeBrowser) await(t *testing.T, typ string, want func(map[string]any) bool, d time.Duration) map[string]any {
	t.Helper()
	deadline := time.After(d)
	seen := 0
	for {
		b.mu.Lock()
		msgs := b.control[seen:]
		seen = len(b.control)
		b.mu.Unlock()
		for _, m := range msgs {
			if m["type"] == typ && (want == nil || want(m)) {
				return m
			}
		}
		select {
		case <-b.wake:
		case <-time.After(50 * time.Millisecond):
		case <-deadline:
			b.mu.Lock()
			defer b.mu.Unlock()
			t.Fatalf("no %q within %v; saw %v", typ, d, b.control)
		}
	}
}

func (b *fakeBrowser) counts() (packets, bytes int, kinds map[byte]int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	k := map[byte]int{}
	for kind, n := range b.kinds {
		k[kind] = n
	}
	return b.audio, b.bytes, k
}

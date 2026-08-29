package phone

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"sync"

	"github.com/mevdschee/websocket-audio-server/internal/ws"
)

// leg presents a telephone call to the hub as though it were a browser on a
// WebSocket. The hub relays between two Conns and has no opinion about what is
// on the other end of either, so a call arriving over RTP can take one of the
// two seats in a room without the hub learning a single thing about SIP.
type leg struct {
	addr net.Addr

	in chan message // toward the hub

	// audio and control run the other way, from the hub to the call.
	audio   func(data []byte)
	control func(m control)
	hangup  func()

	closeOnce sync.Once
	closed    chan struct{}

	mu      sync.Mutex
	dropped uint64
}

type message struct {
	op   byte
	data []byte
}

// control is the small set of things the browser says that a call cares about.
type control struct {
	Type   string `json:"type"`
	Active bool   `json:"active"`
	Muted  bool   `json:"muted"`
}

func newLeg(addr net.Addr) *leg {
	return &leg{
		addr: addr,
		// About a second of audio. A queue deeper than that is delay nobody
		// asked for, and the far end of a telephone call cannot be paused.
		in:     make(chan message, 48),
		closed: make(chan struct{}),
	}
}

// push queues a message for the hub, dropping audio rather than blocking the
// RTP reader behind a browser that has stopped keeping up.
func (l *leg) push(op byte, data []byte) {
	select {
	case <-l.closed:
		return
	default:
	}
	select {
	case l.in <- message{op, data}:
	default:
		l.mu.Lock()
		l.dropped++
		l.mu.Unlock()
	}
}

func (l *leg) pushControl(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	// Control must not be dropped, so it waits for room rather than taking the
	// queue's word for it.
	select {
	case l.in <- message{ws.OpText, b}:
	case <-l.closed:
	}
}

// ReadMessage delivers what the call has to say to the hub.
func (l *leg) ReadMessage() (byte, []byte, error) {
	// Whatever is already queued goes out before the end of the stream. A
	// single select over both would choose between them at random, and the
	// message waiting there at the end is the goodbye: a call ends by saying
	// so and then closing, so the two are always ready together. Losing it
	// leaves the page believing it is still on a call that is over.
	select {
	case m := <-l.in:
		return m.op, m.data, nil
	default:
	}
	select {
	case m := <-l.in:
		return m.op, m.data, nil
	case <-l.closed:
		// A hung up call is an ordinary end of stream, not a fault, and the
		// hub logs it as such.
		return 0, nil, io.EOF
	}
}

// WriteMessage takes what the browser is saying and hands it to the call.
func (l *leg) WriteMessage(op byte, payload []byte) error {
	select {
	case <-l.closed:
		return io.EOF
	default:
	}
	switch op {
	case ws.OpBinary:
		if l.audio != nil {
			l.audio(payload)
		}
	case ws.OpText:
		var m control
		if err := json.Unmarshal(payload, &m); err != nil {
			return nil
		}
		if l.control != nil {
			l.control(m)
		}
	}
	return nil
}

// Ping is what keeps a WebSocket alive. A SIP dialog has its own ideas about
// that, so there is nothing to do here.
func (l *leg) Ping() error { return nil }

func (l *leg) Close(code uint16, reason string) error {
	l.closeOnce.Do(func() {
		close(l.closed)
		if l.hangup != nil {
			l.hangup()
		}
	})
	return nil
}

func (l *leg) RemoteAddr() net.Addr { return l.addr }

// audioFrame builds the binary message the hub and the browser share.
func audioFrame(kind byte, seq uint32, payload []byte) []byte {
	b := make([]byte, 5+len(payload))
	b[0] = kind
	binary.BigEndian.PutUint32(b[1:], seq)
	copy(b[5:], payload)
	return b
}

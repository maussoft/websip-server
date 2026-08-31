package phone

import (
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/mevdschee/websocket-audio-server/internal/audio"
)

// stallingConn is a transport whose control channel takes a message and never
// finishes writing it, which is what flow control on a stream looks like from
// above. Its audio channel is unaffected, which is what a datagram is.
type stallingConn struct {
	started chan struct{}
	block   chan struct{}
	audio   chan []byte
	once    sync.Once
}

func (c *stallingConn) Read() (Kind, []byte, error) {
	<-c.block
	return 0, nil, io.EOF
}

func (c *stallingConn) SendControl([]byte) error {
	c.once.Do(func() { close(c.started) })
	<-c.block
	return nil
}

func (c *stallingConn) SendAudio(payload []byte) error {
	c.audio <- payload
	return nil
}

func (c *stallingConn) Ping() error                   { return nil }
func (c *stallingConn) Close(CloseCode, string) error { return nil }
func (c *stallingConn) RemoteAddr() net.Addr          { return &net.TCPAddr{} }

// A control message that cannot get out must not take the call with it.
//
// On a WebSocket this cannot be shown, because there is one socket and one
// order to write things in, and a write that blocks blocks everything. The
// point of the two paths is that the telephone no longer depends on that being
// untrue: put it on a transport where the two are separate, and they are.
func TestAStalledControlWriteDoesNotStopTheAudio(t *testing.T) {
	conn := &stallingConn{
		started: make(chan struct{}),
		block:   make(chan struct{}),
		audio:   make(chan []byte, 8),
	}
	b := newBrowser(nil, conn)
	go b.writeControl(time.Hour)
	go b.writeAudio()

	b.send(noteMsg{Type: "note", Text: "a message the transport will not take"})
	select {
	case <-conn.started:
	case <-time.After(3 * time.Second):
		t.Fatal("the control message was never even started")
	}

	for i := 0; i < 4; i++ {
		b.sendAudio(audio.Frame(audio.TypePCMA, uint32(i), make([]byte, 160)))
	}
	for i := 0; i < 4; i++ {
		select {
		case <-conn.audio:
		case <-time.After(3 * time.Second):
			t.Fatalf("the call stopped after %d frames, behind a control message "+
				"that had not finished going out", i)
		}
	}

	close(conn.block)
	b.close(CloseDone, "")
}

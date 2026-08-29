package phone

import (
	"encoding/json"
	"io"
	"net"
	"testing"

	"github.com/mevdschee/websocket-audio-server/internal/ws"
)

// TestTheGoodbyeIsNotLostInTheClose is the ordering a call always ends in: say
// the call is over, then close. If closing can overtake the message, the page
// is told only that a party left, which it can read as a call it is still
// placing, and it never goes back on hook.
func TestTheGoodbyeIsNotLostInTheClose(t *testing.T) {
	for i := 0; i < 500; i++ {
		l := newLeg(&net.TCPAddr{})
		l.pushControl(map[string]any{"type": "bye"})
		l.Close(ws.CloseNormal, "call ended")

		op, data, err := l.ReadMessage()
		if err != nil {
			t.Fatalf("run %d: the goodbye was dropped in favour of the close", i)
		}
		if op != ws.OpText {
			t.Fatalf("run %d: expected a control message, got opcode %d", i, op)
		}
		var m map[string]any
		if err := json.Unmarshal(data, &m); err != nil || m["type"] != "bye" {
			t.Fatalf("run %d: expected a goodbye, got %s", i, data)
		}
		// And the end of the stream follows it.
		if _, _, err := l.ReadMessage(); err != io.EOF {
			t.Fatalf("run %d: expected the stream to end, got %v", i, err)
		}
	}
}

// TestAudioIsDroppedRatherThanBlocking checks the other half of the queue's
// job: a browser that has stopped keeping up must not stall the call.
func TestAudioIsDroppedRatherThanBlocking(t *testing.T) {
	l := newLeg(&net.TCPAddr{})
	for i := 0; i < 1000; i++ {
		l.push(ws.OpBinary, audioFrame(0x03, uint32(i), make([]byte, 160)))
	}
	l.mu.Lock()
	dropped := l.dropped
	l.mu.Unlock()
	if dropped == 0 {
		t.Fatal("a thousand packets into a queue of forty eight should have dropped some")
	}
	t.Logf("dropped %d of 1000 rather than blocking the call", dropped)
}

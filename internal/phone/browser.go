package phone

import (
	"encoding/json"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mevdschee/websocket-audio-server/internal/audio"
	"github.com/mevdschee/websocket-audio-server/internal/ws"
)

// Conn is the transport to the page. It is an interface so that a test can
// drive a phone without a socket, and for no other reason: there is exactly
// one implementation in the program, and it is a WebSocket.
type Conn interface {
	ReadMessage() (byte, []byte, error)
	WriteMessage(opcode byte, payload []byte) error
	Ping() error
	Close(code uint16, reason string) error
	RemoteAddr() net.Addr
}

// AudioConfig is the encoding the server asks the browser to use. There is
// nothing to negotiate: the browser is told, and a telephone call changes it
// afterwards if the far end asked for something else.
type AudioConfig struct {
	SampleRate int `json:"sampleRate"`
	Channels   int `json:"channels"`
	FrameMs    int `json:"frameMs"`
	Bitrate    int `json:"bitrate"`
}

// ------------------------------------------------------- what goes across --

// hello is the first thing the page is told.
type hello struct {
	Type        string      `json:"type"`
	Audio       AudioConfig `json:"audio"`
	MaxAccounts int         `json:"maxAccounts"`
	Push        bool        `json:"push"`
}

// AccountInfo is one account as the page shows it: a light, a name, and the
// reason when the light is red.
type AccountInfo struct {
	ID      string `json:"id"`
	Line    int    `json:"line"`
	Name    string `json:"name"`
	Address string `json:"address"`
	Server  string `json:"server"`
	// State is registering, registered, outbound, off, failed or unreadable,
	// which the page paints as yellow, green, green, grey, red and red.
	State    string   `json:"state"`
	Detail   string   `json:"detail,omitempty"`
	Config   string   `json:"config"`
	Warnings []string `json:"warnings,omitempty"`
	// Enabled is the switch on the account. Off means this browser is not on
	// the account at all: it does not ring here and cannot be dialled from
	// here, while any other browser that has it on carries on unaffected.
	Enabled bool `json:"enabled"`
	// Shared is how many browsers are on this one registration, and is left
	// out when the answer is the uninteresting one. It is worth showing:
	// somebody who did not expect to be sharing a line should be able to see
	// that they are.
	Shared int `json:"shared,omitempty"`
}

type accountsMsg struct {
	Type string        `json:"type"`
	List []AccountInfo `json:"list"`
}

// callMsg is the whole of what the dialer knows about the call it is on.
type callMsg struct {
	Type string `json:"type"`
	// State is idle, incoming, calling, ringing, early or up.
	State   string `json:"state"`
	Account string `json:"account,omitempty"`
	Label   string `json:"label,omitempty"`
	Number  string `json:"number,omitempty"`
	Name    string `json:"name,omitempty"`
	Codec   string `json:"codec,omitempty"`
	Detail  string `json:"detail,omitempty"`
}

// TraceLine is one entry in the SIP log the page shows.
type TraceLine struct {
	Seq     int64  `json:"seq"`
	At      int64  `json:"at"`
	Account string `json:"account"`
	// Dir is "tx", "rx", or "" for something that happened rather than
	// something that was sent.
	Dir  string `json:"dir"`
	Text string `json:"text"`
}

type traceMsg struct {
	Type  string      `json:"type"`
	Lines []TraceLine `json:"lines"`
}

// noteMsg is a sentence for the page to put on the screen: a dial that could
// not be placed, a config that names more accounts than are allowed.
type noteMsg struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// ------------------------------------------------------------ the browser --

type outMsg struct {
	op   byte
	data []byte
}

// browser is one page: a socket, a queue out to it, and the counters the
// stats endpoint reports.
type browser struct {
	dev  *Device
	conn Conn
	out  chan outMsg

	closeOnce sync.Once
	closed    chan struct{}

	txPackets atomic.Uint64
	txBytes   atomic.Uint64
	rxPackets atomic.Uint64
	rxBytes   atomic.Uint64
	invalid   atomic.Uint64
	dropped   atomic.Uint64
	muted     atomic.Bool
}

func newBrowser(dev *Device, conn Conn) *browser {
	return &browser{
		dev:  dev,
		conn: conn,
		// About a second of audio. A queue deeper than that is delay nobody
		// asked for, and the far end of a telephone call cannot be paused.
		out:    make(chan outMsg, 64),
		closed: make(chan struct{}),
	}
}

// sendAudio queues a packet, dropping it if the queue is full. Dropping is the
// right answer for audio: a late packet is worth less than a stalled call.
func (b *browser) sendAudio(data []byte) {
	select {
	case b.out <- outMsg{op: ws.OpBinary, data: data}:
		b.txPackets.Add(1)
		b.txBytes.Add(uint64(len(data)))
	case <-b.closed:
	default:
		b.dropped.Add(1)
	}
}

// send queues a control message. Unlike audio these must not be lost, so a
// full queue means the connection is stalled and gets torn down.
func (b *browser) send(v any) {
	data, err := json.Marshal(v)
	if err != nil {
		return
	}
	select {
	case b.out <- outMsg{op: ws.OpText, data: data}:
	case <-b.closed:
	default:
		b.close(ws.CloseInternal, "not keeping up")
	}
}

func (b *browser) close(code uint16, reason string) {
	b.closeOnce.Do(func() {
		close(b.closed)
		b.conn.Close(code, reason)
	})
}

func (b *browser) writeLoop(ping time.Duration) {
	t := time.NewTicker(ping)
	defer t.Stop()
	for {
		select {
		case m := <-b.out:
			if err := b.conn.WriteMessage(m.op, m.data); err != nil {
				b.close(ws.CloseAbnormal, "write failed")
				return
			}
		case <-t.C:
			if err := b.conn.Ping(); err != nil {
				b.close(ws.CloseAbnormal, "ping failed")
				return
			}
		case <-b.closed:
			return
		}
	}
}

// readLoop runs until the page goes away.
func (b *browser) readLoop() {
	for {
		op, data, err := b.conn.ReadMessage()
		if err != nil {
			b.close(ws.CloseNormal, "")
			return
		}
		switch op {
		case ws.OpBinary:
			b.onAudio(data)
		case ws.OpText:
			b.onControl(data)
		}
	}
}

// onAudio checks the framing and hands the bytes to the call.
func (b *browser) onAudio(data []byte) {
	pkt, err := audio.Parse(data)
	if err != nil {
		b.invalid.Add(1)
		return
	}
	b.rxPackets.Add(1)
	b.rxBytes.Add(uint64(len(data)))
	b.dev.toCall(pkt)
}

// control is everything the page can say. It is one struct because the set is
// small and every field is optional, which keeps the decode to one pass.
type control struct {
	Type string `json:"type"`
	// Config is the whole accounts text, as typed.
	Config  string `json:"config"`
	Account string `json:"account"`
	Target  string `json:"target"`
	Digits  string `json:"digits"`
	Muted   bool   `json:"muted"`
}

func (b *browser) onControl(data []byte) {
	var msg control
	if err := json.Unmarshal(data, &msg); err != nil {
		return
	}
	switch msg.Type {
	case "accounts":
		b.dev.configure(msg.Config)
	case "dial":
		b.dev.dial(msg.Account, msg.Target)
	case "answer":
		b.dev.answer()
	case "hangup":
		b.dev.hangup()
	case "digits":
		b.dev.digits(msg.Digits)
	case "mute":
		b.muted.Store(msg.Muted)
	}
}

package phone

import (
	"encoding/json"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mevdschee/websip-server/internal/audio"
)

// Conn is the transport to the page: two channels that do not wait for each
// other, and the connection they share.
//
// The split is the whole of the interface's shape. What the page says and what
// it hears are two different kinds of traffic with two different needs: a
// control message has to arrive, and audio has to arrive now or not at all. A
// WebSocket gives both of them the first promise and charges the second one
// for it, which is a bargain worth taking when there is one socket and no
// choice. There is a transport that does not make it, and this interface is
// what lets one be written without the telephone above it noticing.
type Conn interface {
	// Read returns the next thing the page said, and which of the two it was.
	Read() (Kind, []byte, error)
	// SendControl and SendAudio are separate so that neither can be made to
	// wait behind the other.
	SendControl(payload []byte) error
	SendAudio(payload []byte) error
	// Ping is whatever this transport does to keep itself open and to notice
	// a peer that has gone away.
	Ping() error
	Close(code CloseCode, reason string) error
	RemoteAddr() net.Addr
}

// Kind is what a message is.
type Kind byte

const (
	// KindControl is JSON: the accounts, the call, the trace, the notes.
	KindControl Kind = iota
	// KindAudio is a frame of the call, laid out by the audio package.
	KindAudio
)

// CloseCode is why a phone was hung up on. These are the reasons this program
// has, rather than a transport's numbering of them: each transport says them
// in its own words, and the page reads them back the same way whichever it is
// connected over.
type CloseCode int

const (
	// CloseDone is the ordinary end of a connection.
	CloseDone CloseCode = iota
	// CloseGone is the connection failing rather than ending.
	CloseGone
	// CloseTaken is this phone being opened somewhere else, which is the one
	// the page has to tell apart from a network that dropped: two tabs
	// fighting over one set of registrations is worse than one tab that stops.
	CloseTaken
	// CloseFull is a server that will not hold any more phones.
	CloseFull
	// CloseStalled is a page that has stopped reading what it is sent.
	CloseStalled
)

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

// configMsg hands the browser an account it did not have, for it to keep.
//
// It goes the opposite way to everything else about the accounts, which the
// browser owns and this server merely borrows. That is the point: a minted
// account exists nowhere until the browser writes it down, so this is the
// server saying "here, this is yours now" rather than reporting on something
// the browser already had.
type configMsg struct {
	Type string `json:"type"`
	Text string `json:"text"`
	Note string `json:"note,omitempty"`
}

// noteMsg is a sentence for the page to put on the screen: a dial that could
// not be placed, a config that names more accounts than are allowed.
type noteMsg struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// ------------------------------------------------------------ the browser --

// browser is one page: a connection, a queue out to it for each kind of
// traffic, and the counters the stats endpoint reports.
type browser struct {
	dev   *Device
	conn  Conn
	audio chan []byte
	ctrl  chan []byte

	closeOnce sync.Once
	// from is the address this browser is at. See Manager.Serve.
	from   string
	closed chan struct{}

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
		audio:  make(chan []byte, 64),
		ctrl:   make(chan []byte, 64),
		closed: make(chan struct{}),
	}
}

// sendAudio queues a packet, dropping it if the queue is full. Dropping is the
// right answer for audio: a late packet is worth less than a stalled call.
func (b *browser) sendAudio(data []byte) {
	select {
	case b.audio <- data:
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
	case b.ctrl <- data:
	case <-b.closed:
	default:
		b.close(CloseStalled, "not keeping up")
	}
}

func (b *browser) close(code CloseCode, reason string) {
	b.closeOnce.Do(func() {
		close(b.closed)
		b.conn.Close(code, reason)
	})
}

// writeControl carries what the page is told, and keeps the connection open
// while there is nothing to tell it.
//
// It is a goroutine of its own rather than one arm of a select with the audio,
// because on a transport where these are two separate things a control message
// waiting its turn must not be able to hold a frame of a telephone call
// behind it. On a WebSocket they end up in the same socket anyway; the point
// is that this layer no longer requires it.
func (b *browser) writeControl(ping time.Duration) {
	t := time.NewTicker(ping)
	defer t.Stop()
	for {
		select {
		case data := <-b.ctrl:
			if err := b.conn.SendControl(data); err != nil {
				b.close(CloseGone, "write failed")
				return
			}
		case <-t.C:
			if err := b.conn.Ping(); err != nil {
				b.close(CloseGone, "ping failed")
				return
			}
		case <-b.closed:
			return
		}
	}
}

// writeAudio carries the call.
func (b *browser) writeAudio() {
	for {
		select {
		case data := <-b.audio:
			if err := b.conn.SendAudio(data); err != nil {
				b.close(CloseGone, "write failed")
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
		kind, data, err := b.conn.Read()
		if err != nil {
			b.close(CloseDone, "")
			return
		}
		switch kind {
		case KindAudio:
			b.onAudio(data)
		case KindControl:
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
		if b.dev.configure(msg.Config) {
			// A telephone that has turned up with nothing on it. There is a
			// page on the other end of this socket waiting to be told what it
			// is, so this is the moment to get it a number.
			b.dev.mint(b.from)
		}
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

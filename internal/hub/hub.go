// Package hub routes audio between the two parties of a call.
//
// A room is created when the first browser opens its URL and destroyed when the
// last one leaves. A room holds at most two peers, so "routing" is simply
// handing each packet to the other side. The server never decodes audio; it
// checks the framing and relays the bytes untouched.
//
// One of the two parties need not be a browser. A telephone call arriving over
// SIP joins a room as an ordinary peer whose transport happens to be RTP, and
// everything above that point, the ringing, the answering, the relaying, is
// unchanged. That is the whole reason the connection is an interface.
package hub

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mevdschee/websocket-audio-server/internal/opus"
	"github.com/mevdschee/websocket-audio-server/internal/ws"
)

// Binary message layout, identical in both directions:
//
//	byte  0    message type, which is also the codec of what follows
//	bytes 1-4  sequence number, big endian uint32
//	bytes 5..  the audio payload
//
// There is only ever one other party in a room, so no sender id is needed.
//
// Opus is what two browsers speak to each other. The two G.711 types exist
// because a telephone network often speaks nothing else, and putting the codec
// in the first byte means either side can change what it sends without a
// handshake to get out of step with.
const (
	msgOpus   = 0x01
	msgPCMU   = 0x02
	msgPCMA   = 0x03
	headerLen = 5
)

// Codec names as they travel in control messages and appear in the stats.
const (
	CodecOpus = "opus"
	CodecPCMU = "pcmu"
	CodecPCMA = "pcma"
)

// AudioType returns the binary message type that carries a codec.
func AudioType(codec string) byte {
	switch codec {
	case CodecPCMU:
		return msgPCMU
	case CodecPCMA:
		return msgPCMA
	}
	return msgOpus
}

// G.711 is one byte per sample at 8 kHz, so a packet's length is its duration.
// Nothing else about it can be checked: every byte is a valid sample. These
// bounds are the range of packet durations any telephone actually sends.
const (
	g711BytesPerMs = 8
	g711MinMs      = 5
	g711MaxMs      = 120
)

// ErrRoomFull is returned when a third party joins a call.
var ErrRoomFull = errors.New("hub: room already has two parties")

// Conn is one party's transport. A browser's is a WebSocket; a telephone
// call's is the SIP leg, which presents itself the same way so that the rest
// of this package cannot tell the difference.
type Conn interface {
	ReadMessage() (byte, []byte, error)
	WriteMessage(opcode byte, payload []byte) error
	Ping() error
	Close(code uint16, reason string) error
	RemoteAddr() net.Addr
}

// Lines is the outside world a room can be plugged into: an account on a
// telephone system somewhere else, and the calls that arrive over it.
//
// The hub knows nothing about SIP. It forwards the browser's requests and is
// told, through ServeLine, when a call has turned up.
type Lines interface {
	// Configure sets up, changes or tears down the account this room's line
	// registers with. The settings are the browser's own JSON, passed through.
	Configure(room, owner string, settings []byte)
	// Dial places a call from the room's line.
	Dial(room, owner, target string)
	// Digits sends keypad tones during a call.
	Digits(room, owner, digits string)
	// Release is called once a room has no browser left in it, so the line can
	// be unregistered and anything on it ended.
	Release(room string)
}

// AudioConfig is the encoding the server asks both browsers to use, so the two
// sides always agree without negotiating.
type AudioConfig struct {
	SampleRate int `json:"sampleRate"`
	Channels   int `json:"channels"`
	FrameMs    int `json:"frameMs"`
	Bitrate    int `json:"bitrate"`
}

// Config configures a Hub.
type Config struct {
	Audio        AudioConfig
	MaxRooms     int           // 0 means unlimited
	SendQueue    int           // outbound packets buffered per peer
	PingInterval time.Duration // keepalive ping cadence
	Logger       *slog.Logger
}

// Hub owns every room. One mutex guards the whole structure: a call has two
// participants and a handful of events per second, so there is nothing to gain
// from finer locking.
type Hub struct {
	cfg    Config
	log    *slog.Logger
	lines  atomic.Pointer[Lines]
	ringer atomic.Pointer[Ringer]

	mu    sync.Mutex
	rooms map[string]*room
}

type room struct {
	id    string
	peers []*Peer // at most two
}

// New creates a Hub, filling in defaults for anything left zero.
func New(cfg Config) *Hub {
	if cfg.SendQueue <= 0 {
		// Roughly 640 ms of audio. Deeper queues do not help a call: by the
		// time a packet is that late the listener is better served by the gap
		// than by the delay carrying it would add to everything after it.
		cfg.SendQueue = 32
	}
	if cfg.PingInterval <= 0 {
		cfg.PingInterval = 15 * time.Second
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return &Hub{cfg: cfg, log: cfg.Logger, rooms: map[string]*room{}}
}

// SetLines connects the hub to whatever places and receives telephone calls.
// It is set once at startup and may be left unset, which turns the feature off
// without any other part of the server knowing about it.
func (h *Hub) SetLines(l Lines) { h.lines.Store(&l) }

// Ringer notifies the browsers that have asked to be told about a room.
//
// It is what lets a call placed from one browser reach the other party when
// their page is not open, which a relay between two live sockets cannot do on
// its own: with nobody connected there is no second seat in the room and
// nothing at all to ring.
type Ringer interface {
	// RingExcept notifies everybody subscribed to a room apart from one
	// endpoint, which is the caller's own, and reports how many it went to.
	RingExcept(room, name, number, except string) int
}

// SetRinger gives the hub somewhere to reach a party that is not connected.
func (h *Hub) SetRinger(r Ringer) { h.ringer.Store(&r) }

func (h *Hub) ringerOrNil() Ringer {
	if r := h.ringer.Load(); r != nil {
		return *r
	}
	return nil
}

func (h *Hub) linesOrNil() Lines {
	if p := h.lines.Load(); p != nil {
		return *p
	}
	return nil
}

// Audio reports the encoding both browsers were told to use.
func (h *Hub) Audio() AudioConfig { return h.cfg.Audio }

type outMsg struct {
	op   byte
	data []byte
}

// Kind distinguishes the two sorts of party a room can hold.
type Kind int

const (
	// Browser is a person with a microphone.
	Browser Kind = iota
	// Line is a telephone call arriving or placed over SIP. A room may hold
	// one, and it exists only for as long as a browser is there to talk to.
	Line
)

// Peer is one party in a call.
type Peer struct {
	id    string
	token string // stable across reconnects, so a returning party is recognised
	kind  Kind
	room  *room
	conn  Conn
	out   chan outMsg
	done  chan struct{}

	muted  atomic.Bool
	active atomic.Bool // has picked up, not merely opened the page
	first  atomic.Bool // arrived first, and so holds the line

	rxPackets atomic.Uint64 // packets received from this party
	rxBytes   atomic.Uint64
	invalid   atomic.Uint64 // packets rejected by the framing check
	dropped   atomic.Uint64 // packets discarded because the peer was too slow
	lastRing  atomic.Int64  // when this party last set the room's phones off

	mu    sync.Mutex
	last  opus.Packet // most recent well formed Opus packet, for reporting
	codec string      // what this party is sending, once it has said
	// pushEndpoint is where this browser is notified, which the hub wants for
	// one reason: to leave the caller out when it rings their own room.
	pushEndpoint string
	// info is the caller id this party last announced, kept so that somebody
	// arriving in the middle of the ringing gets it too.
	info infoMsg
}

// ID returns the peer's short identifier.
func (p *Peer) ID() string { return p.id }

// owner names the browser a line belongs to. The token survives a reconnect
// and the peer id does not, which matters because the credentials were handed
// over by a particular browser and nobody else may use them.
func (p *Peer) owner() string {
	if p.token != "" {
		return p.token
	}
	return p.id
}

// echo carries a round trip probe between the two parties. The timestamp is
// the originator's own clock, handed back untouched, so neither side needs the
// other's clock to measure the path.
type echo struct {
	Type string  `json:"type"`
	T    float64 `json:"t"`
}

// roleMsg tells a party that it now holds the line. Either party may place the
// call; the line belongs to whoever arrived first, so this changes when that
// one leaves.
type roleMsg struct {
	Type  string `json:"type"`
	First bool   `json:"first"`
}

// peerState tells one party what the other is doing.
type peerState struct {
	Type   string `json:"type"`
	Muted  bool   `json:"muted"`
	Active bool   `json:"active"`
}

// send queues a message, discarding it if the peer's queue is full. Dropping is
// the right answer for audio: a late packet is worth less than a stalled call.
func (p *Peer) send(m outMsg) bool {
	select {
	case <-p.done:
		return false
	default:
	}
	select {
	case p.out <- m:
		return true
	default:
		p.dropped.Add(1)
		return false
	}
}

// sendControl queues a control message. Unlike audio these must not be lost, so
// a full queue means the connection is stalled and gets torn down.
func (p *Peer) sendControl(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	if !p.send(outMsg{op: ws.OpText, data: b}) {
		p.conn.Close(ws.CloseInternal, "send queue stalled")
	}
}

func newPeerID() string {
	var b [3]byte
	if _, err := rand.Read(b[:]); err != nil {
		binary.BigEndian.PutUint32(append(b[:], 0), uint32(time.Now().UnixNano()))
	}
	return hex.EncodeToString(b[:])
}

// Serve runs one browser's connection until it disconnects. It blocks.
//
// The token identifies the browser rather than the connection, so a party that
// changed network can take its own slot back instead of being turned away by
// the corpse of its previous connection.
func (h *Hub) Serve(roomID, token string, conn Conn) {
	h.serve(roomID, token, Browser, conn)
}

// ServeLine runs a telephone call as the room's second party. It blocks for as
// long as the call lasts.
func (h *Hub) ServeLine(roomID string, conn Conn) {
	h.serve(roomID, "", Line, conn)
}

func (h *Hub) serve(roomID, token string, kind Kind, conn Conn) {
	p := &Peer{
		id:    newPeerID(),
		token: token,
		kind:  kind,
		conn:  conn,
		out:   make(chan outMsg, h.cfg.SendQueue),
		done:  make(chan struct{}),
	}

	other, stale, displaced, err := h.join(roomID, p)
	if stale != nil {
		// The same browser on a new connection. Drop the old one without
		// telling the other party, because nobody actually left.
		h.log.Info("reclaimed slot", "room", roomID, "peer", p.id, "replaced", stale.id)
		_ = stale.conn.Close(ws.CloseGoingAway, "replaced by a new connection")
	}
	if displaced != nil {
		// Another handset picked the call up. The reason travels in the close
		// itself, so the page that lost it can say what happened rather than
		// reporting a line that went dead for no reason.
		h.log.Info("call taken over", "room", roomID, "peer", p.id, "from", displaced.id)
		_ = displaced.conn.Close(ws.CloseGoingAway, "the call was picked up on another device")
	}
	if err != nil {
		b, _ := json.Marshal(map[string]string{
			"type":    "error",
			"code":    "room_full",
			"message": "this call already has two parties",
		})
		_ = conn.WriteMessage(ws.OpText, b)
		_ = conn.Close(ws.CloseRoomFull, "room full")
		h.log.Info("rejected", "room", roomID, "reason", "full", "addr", conn.RemoteAddr().String())
		return
	}

	go p.writeLoop(h.cfg.PingInterval)
	defer func() {
		close(p.done)
		h.leave(p)
		_ = conn.Close(ws.CloseNormal, "")
	}()

	peerID := ""
	if other != nil {
		peerID = other.id
	}
	p.sendControl(struct {
		Type  string      `json:"type"`
		Room  string      `json:"room"`
		Self  string      `json:"self"`
		Peer  string      `json:"peer,omitempty"`
		First bool        `json:"first"`
		Audio AudioConfig `json:"audio"`
	}{"hello", roomID, p.id, peerID, p.first.Load(), h.cfg.Audio})

	if other != nil {
		other.sendControl(struct {
			Type string `json:"type"`
			Peer string `json:"peer"`
		}{"peer-join", p.id})
		// The newcomer needs the state the other side already announced.
		p.sendControl(peerState{"peer-state", other.muted.Load(), other.active.Load()})
		if codec := other.currentCodec(); codec != "" {
			p.sendControl(codecMsg{"peer-codec", codec})
		}
		if info, ok := other.currentInfo(); ok {
			p.sendControl(info)
		}
	}

	h.log.Info("joined", "room", roomID, "peer", p.id, "kind", kind.String(),
		"addr", conn.RemoteAddr().String())
	h.readLoop(p)
	h.log.Info("left", "room", roomID, "peer", p.id,
		"rx_packets", p.rxPackets.Load(), "rx_bytes", p.rxBytes.Load(),
		"invalid", p.invalid.Load(), "dropped", p.dropped.Load())
}

func (k Kind) String() string {
	if k == Line {
		return "line"
	}
	return "browser"
}

// currentInfo is the caller id this party announced, if it announced one.
func (p *Peer) currentInfo() (infoMsg, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.info, p.info.Type != ""
}

func (p *Peer) currentCodec() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.codec
}

func (p *Peer) writeLoop(ping time.Duration) {
	t := time.NewTicker(ping)
	defer t.Stop()
	for {
		select {
		case <-p.done:
			return
		case m := <-p.out:
			if err := p.conn.WriteMessage(m.op, m.data); err != nil {
				// Closing unblocks the read loop, which owns the teardown.
				p.conn.Close(ws.CloseInternal, "")
				return
			}
		case <-t.C:
			if err := p.conn.Ping(); err != nil {
				p.conn.Close(ws.CloseInternal, "")
				return
			}
		}
	}
}

func (h *Hub) readLoop(p *Peer) {
	for {
		op, data, err := p.conn.ReadMessage()
		if err != nil {
			if !ws.IsClean(err) && !errors.Is(err, io.EOF) {
				h.log.Info("connection ended", "peer", p.id, "err", err)
			}
			return
		}
		switch op {
		case ws.OpBinary:
			h.relayAudio(p, data)
		case ws.OpText:
			h.handleControl(p, data)
		}
	}
}

// relayAudio checks the framing and hands the bytes to the other party.
func (h *Hub) relayAudio(p *Peer, data []byte) {
	if len(data) <= headerLen {
		p.invalid.Add(1)
		return
	}
	var pkt opus.Packet
	codec := CodecOpus
	switch data[0] {
	case msgOpus:
		var err error
		pkt, err = opus.Parse(data[headerLen:])
		if err != nil {
			p.invalid.Add(1)
			return
		}
	case msgPCMU, msgPCMA:
		// A companded sample carries no structure to check, so the length is
		// the only thing that can be wrong: it has to be a whole number of
		// milliseconds, and a plausible number of them.
		n := len(data) - headerLen
		if n%g711BytesPerMs != 0 {
			p.invalid.Add(1)
			return
		}
		if ms := n / g711BytesPerMs; ms < g711MinMs || ms > g711MaxMs {
			p.invalid.Add(1)
			return
		}
		codec = CodecPCMU
		if data[0] == msgPCMA {
			codec = CodecPCMA
		}
	default:
		p.invalid.Add(1)
		return
	}

	p.rxPackets.Add(1)
	p.rxBytes.Add(uint64(len(data)))
	p.mu.Lock()
	p.last = pkt
	p.codec = codec
	p.mu.Unlock()

	if other := h.other(p); other != nil {
		other.send(outMsg{op: ws.OpBinary, data: data})
	}
}

// codecMsg tells a party what the other one is sending, so it can send the
// same thing back. Two browsers never need it; a telephone call does, because
// the network at the far end chose the codec and not us.
type codecMsg struct {
	Type  string `json:"type"`
	Codec string `json:"codec"`
}

// infoMsg carries the caller id of a telephone call to the browser.
type infoMsg struct {
	Type   string `json:"type"`
	Number string `json:"number,omitempty"`
	Name   string `json:"name,omitempty"`
}

// handleControl accepts the small set of messages a party may send and
// forwards the ones the other side cares about.
func (h *Hub) handleControl(p *Peer, data []byte) {
	var msg struct {
		Type   string          `json:"type"`
		Muted  bool            `json:"muted"`
		Active bool            `json:"active"`
		T      float64         `json:"t"`
		Codec  string          `json:"codec"`
		Number string          `json:"number"`
		Name   string          `json:"name"`
		Target string          `json:"target"`
		Digits string          `json:"digits"`
		SIP    json.RawMessage `json:"sip"`
		// Endpoint is this browser's push subscription, so that ringing the
		// room does not ring the party doing the ringing.
		Endpoint string `json:"endpoint"`
	}
	if err := json.Unmarshal(data, &msg); err != nil {
		return
	}
	switch msg.Type {
	case "state":
		p.muted.Store(msg.Muted)
		p.active.Store(msg.Active)
		if other := h.other(p); other != nil {
			other.sendControl(peerState{"peer-state", msg.Muted, msg.Active})
		}
	case "ring":
		// The browser is calling the other party in this room, and says so
		// rather than leaving it to be worked out. Picking the handset up
		// looks the same from here whether it is a call being placed, a call
		// being answered, or a number being dialled down the telephone line,
		// and only the page knows which of the three it is.
		if p.kind == Browser {
			h.ringRoom(p)
		}
	case "push":
		// Where this browser is notified. The hub wants it for one reason: to
		// leave the caller out when it rings their own room.
		p.mu.Lock()
		p.pushEndpoint = msg.Endpoint
		p.mu.Unlock()
	case "bye":
		// Putting the handset down, which is not the same as leaving: the
		// party is still on its line and can be rung again.
		p.active.Store(false)
		if other := h.other(p); other != nil {
			other.sendControl(struct {
				Type string `json:"type"`
			}{"peer-bye"})
		}
	case "codec":
		p.mu.Lock()
		p.codec = msg.Codec
		p.mu.Unlock()
		if other := h.other(p); other != nil {
			other.sendControl(codecMsg{"peer-codec", msg.Codec})
		}
	case "info":
		// Kept, because a party that joins later needs it too: a telephone
		// ringing with no idea who is calling is half a telephone.
		p.mu.Lock()
		p.info = infoMsg{"peer-info", msg.Number, msg.Name}
		p.mu.Unlock()
		if other := h.other(p); other != nil {
			other.sendControl(infoMsg{"peer-info", msg.Number, msg.Name})
		}
	case "echo":
		if other := h.other(p); other != nil {
			other.sendControl(echo{"peer-echo", msg.T})
		}
	case "echo-reply":
		if other := h.other(p); other != nil {
			other.sendControl(echo{"peer-echo-reply", msg.T})
		}

	// The telephone line. These are requests to the server rather than
	// messages for the other party, and only a browser may make them.
	case "sip-configure":
		if l := h.linesOrNil(); l != nil && p.kind == Browser {
			l.Configure(p.roomID(), p.owner(), msg.SIP)
		}
	case "sip-dial":
		if l := h.linesOrNil(); l != nil && p.kind == Browser {
			l.Dial(p.roomID(), p.owner(), msg.Target)
		}
	case "sip-digits":
		if l := h.linesOrNil(); l != nil && p.kind == Browser {
			l.Digits(p.roomID(), p.owner(), msg.Digits)
		}
	}
}

// ringInterval is how often one party may set a room's phones off. Anybody
// holding the call URL can ask, and a URL that can make somebody's handset
// buzz on a loop is a nuisance rather than a telephone.
const ringInterval = 15 * time.Second

// ringRoom notifies the browsers subscribed to this room that somebody is
// calling. It is the browser to browser counterpart of a telephone call
// arriving on the line, and it reaches the same places.
func (h *Hub) ringRoom(p *Peer) {
	r := h.ringerOrNil()
	if r == nil {
		return
	}
	h.mu.Lock()
	room, answering := "", false
	if p.room != nil {
		room = p.room.id
		for _, q := range p.room.peers {
			if q != p && q.active.Load() {
				answering = true
			}
		}
	}
	h.mu.Unlock()
	if room == "" || answering {
		return
	}
	now := time.Now().UnixNano()
	if last := p.lastRing.Load(); last != 0 && now-last < int64(ringInterval) {
		return
	}
	p.lastRing.Store(now)

	p.mu.Lock()
	except := p.pushEndpoint
	p.mu.Unlock()

	if n := r.RingExcept(room, "", "", except); n > 0 {
		h.log.Info("rang the room", "room", room, "peer", p.id, "browsers", n)
	}
}

// roomID reports which room a peer is in, or "" once it has left.
func (p *Peer) roomID() string {
	if r := p.room; r != nil {
		return r.id
	}
	return ""
}

// Notify sends a control message to every browser in a room. It is how the
// telephone line reports what it is doing without being a party to the call.
func (h *Hub) Notify(roomID string, v any) {
	h.mu.Lock()
	r := h.rooms[roomID]
	var browsers []*Peer
	if r != nil {
		for _, p := range r.peers {
			if p.kind == Browser {
				browsers = append(browsers, p)
			}
		}
	}
	h.mu.Unlock()
	for _, p := range browsers {
		p.sendControl(v)
	}
}

// HasBrowser reports whether anybody is still there to talk to.
func (h *Hub) HasBrowser(roomID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := h.rooms[roomID]
	if r == nil {
		return false
	}
	for _, p := range r.peers {
		if p.kind == Browser {
			return true
		}
	}
	return false
}

// join adds p to a room, creating it if needed. It returns the party already
// there, and any earlier connection of p's own that it displaced.
func (h *Hub) join(roomID string, p *Peer) (other, stale, displaced *Peer, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := h.rooms[roomID]
	if r == nil {
		// A telephone call cannot conjure a room into being: there would be
		// nobody in it to ring.
		if p.kind == Line {
			return nil, nil, nil, ErrRoomFull
		}
		if h.cfg.MaxRooms > 0 && len(h.rooms) >= h.cfg.MaxRooms {
			return nil, nil, nil, ErrRoomFull
		}
		r = &room{id: roomID}
		h.rooms[roomID] = r
	}

	// A browser whose network dropped reconnects before the server has noticed
	// the old connection is dead. That is the same party returning, not a
	// third one arriving, so give it its slot back.
	if p.token != "" {
		for i, q := range r.peers {
			if q.token == p.token {
				stale = q
				stale.room = nil // its own teardown must not announce a departure
				r.peers = append(r.peers[:i:i], r.peers[i+1:]...)
				break
			}
		}
	}

	if len(r.peers) >= 2 {
		// The room is two seats, and while a telephone call is in one of them
		// the other is the only way to answer it. A browser arriving now is
		// somebody picking the call up on a second handset, having been sent
		// a notification about it, and the browser sitting there has not
		// answered. Two phones on one line work exactly this way: they both
		// ring, and whichever is picked up gets the call.
		if p.kind == Browser {
			displaced = unanswered(r)
		}
		if displaced == nil {
			return nil, nil, nil, ErrRoomFull
		}
		for i, q := range r.peers {
			if q == displaced {
				displaced.room = nil // its teardown must not announce a departure
				r.peers = append(r.peers[:i:i], r.peers[i+1:]...)
				break
			}
		}
	}
	if len(r.peers) == 1 {
		other = r.peers[0]
	}
	// Whoever finds the room empty holds the line. A party reclaiming its slot
	// keeps whatever role it had, one taking over a ringing call inherits it,
	// and a telephone call never holds it.
	switch {
	case stale != nil:
		p.first.Store(stale.first.Load())
	case displaced != nil:
		p.first.Store(displaced.first.Load())
	case p.kind == Line:
		p.first.Store(false)
	default:
		p.first.Store(len(r.peers) == 0)
	}
	r.peers = append(r.peers, p)
	p.room = r
	return other, stale, displaced, nil
}

// unanswered is the browser holding the seat beside a telephone call that is
// still ringing, which is the one case where somebody arriving may take it.
// A call that has been picked up is a call in progress, and the room is then
// as full as it looks. The caller holds h.mu.
func unanswered(r *room) *Peer {
	if len(r.peers) != 2 {
		return nil
	}
	var browser, line *Peer
	for _, q := range r.peers {
		switch q.kind {
		case Browser:
			browser = q
		case Line:
			line = q
		}
	}
	if browser == nil || line == nil {
		return nil
	}
	// The line is active from the moment it starts ringing; the browser only
	// once somebody has answered on it.
	if browser.active.Load() || !line.active.Load() {
		return nil
	}
	return browser
}

// leave removes p and tells the other party, dropping the room once empty.
func (h *Hub) leave(p *Peer) {
	h.mu.Lock()
	r := p.room
	if r == nil {
		h.mu.Unlock()
		return
	}
	var other *Peer
	kept := r.peers[:0]
	for _, q := range r.peers {
		if q == p {
			continue
		}
		other = q
		kept = append(kept, q)
	}
	r.peers = kept
	p.room = nil

	// A telephone call exists to be talked to. With the last browser gone
	// there is nobody on this end of it, so it goes too, and the account it
	// arrived on stops being this room's problem.
	var orphaned []*Peer
	browsers := 0
	for _, q := range r.peers {
		if q.kind == Browser {
			browsers++
		}
	}
	if browsers == 0 {
		orphaned = append(orphaned, r.peers...)
	}

	if len(r.peers) == 0 {
		delete(h.rooms, r.id)
	}
	// The last one standing holds the line, whenever it was that they arrived.
	promoted := len(r.peers) == 1 && other != nil && other.kind == Browser && !other.first.Load()
	if promoted {
		other.first.Store(true)
	}
	roomID := r.id
	h.mu.Unlock()

	if other != nil && len(orphaned) == 0 {
		other.sendControl(struct {
			Type string `json:"type"`
			Peer string `json:"peer"`
		}{"peer-leave", p.id})
		if promoted {
			other.sendControl(roleMsg{"role", true})
		}
	}
	for _, q := range orphaned {
		_ = q.conn.Close(ws.CloseGoingAway, "nobody left to talk to")
	}
	if p.kind == Browser && browsers == 0 {
		if l := h.linesOrNil(); l != nil {
			l.Release(roomID)
		}
	}
}

// other returns the party sharing p's room, or nil while p is alone.
func (h *Hub) other(p *Peer) *Peer {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := p.room
	if r == nil {
		return nil
	}
	for _, q := range r.peers {
		if q != p {
			return q
		}
	}
	return nil
}

// PeerStats is a point in time view of one party for the stats endpoint.
type PeerStats struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	Muted    bool   `json:"muted"`
	Active   bool   `json:"active"`
	First    bool   `json:"first"`
	Codec    string `json:"codec,omitempty"`
	Packets  uint64 `json:"packets"`
	Bytes    uint64 `json:"bytes"`
	Invalid  uint64 `json:"invalid"`
	Dropped  uint64 `json:"dropped"`
	LastPkt  string `json:"lastPacket,omitempty"`
	Channels int    `json:"channels,omitempty"`
}

// RoomStats is a point in time view of one call.
type RoomStats struct {
	ID    string      `json:"id"`
	Peers []PeerStats `json:"peers"`
}

// Snapshot reports every live call.
func (h *Hub) Snapshot() []RoomStats {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]RoomStats, 0, len(h.rooms))
	for id, r := range h.rooms {
		rs := RoomStats{ID: id, Peers: make([]PeerStats, 0, len(r.peers))}
		for _, p := range r.peers {
			p.mu.Lock()
			last := p.last
			codec := p.codec
			p.mu.Unlock()
			ps := PeerStats{
				ID:      p.id,
				Kind:    p.kind.String(),
				Muted:   p.muted.Load(),
				Active:  p.active.Load(),
				First:   p.first.Load(),
				Codec:   codec,
				Packets: p.rxPackets.Load(),
				Bytes:   p.rxBytes.Load(),
				Invalid: p.invalid.Load(),
				Dropped: p.dropped.Load(),
			}
			if last.Frames > 0 {
				ps.LastPkt = last.String()
				ps.Channels = last.Channels
			}
			rs.Peers = append(rs.Peers, ps)
		}
		out = append(out, rs)
	}
	return out
}

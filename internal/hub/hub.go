// Package hub routes audio between the two parties of a call.
//
// A room is created when the first browser opens its URL and destroyed when the
// last one leaves. A room holds at most two peers, so "routing" is simply
// handing each packet to the other side. The server never decodes audio; it
// validates the Opus framing and relays the bytes untouched.
package hub

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mevdschee/websocket-audio-server/internal/opus"
	"github.com/mevdschee/websocket-audio-server/internal/ws"
)

// Binary message layout, identical in both directions:
//
//	byte  0    message type, always msgAudio
//	bytes 1-4  sequence number, big endian uint32
//	bytes 5..  the raw Opus packet
//
// There is only ever one other party in a room, so no sender id is needed.
const (
	msgAudio  = 0x01
	headerLen = 5
)

// ErrRoomFull is returned when a third browser opens a call URL.
var ErrRoomFull = errors.New("hub: room already has two parties")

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
	cfg Config
	log *slog.Logger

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

type outMsg struct {
	op   byte
	data []byte
}

// Peer is one browser in a call.
type Peer struct {
	id    string
	token string // stable across reconnects, so a returning party is recognised
	room  *room
	conn  *ws.Conn
	out   chan outMsg
	done  chan struct{}

	muted  atomic.Bool
	active atomic.Bool // the browser has picked up, not merely opened the page
	first  atomic.Bool // arrived first, and so holds the line

	rxPackets atomic.Uint64 // packets received from this browser
	rxBytes   atomic.Uint64
	invalid   atomic.Uint64 // packets rejected by the Opus parser
	dropped   atomic.Uint64 // packets discarded because the peer was too slow

	mu   sync.Mutex
	last opus.Packet // most recent well formed packet, for reporting
}

// ID returns the peer's short identifier.
func (p *Peer) ID() string { return p.id }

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
func (h *Hub) Serve(roomID, token string, conn *ws.Conn) {
	p := &Peer{
		id:    newPeerID(),
		token: token,
		conn:  conn,
		out:   make(chan outMsg, h.cfg.SendQueue),
		done:  make(chan struct{}),
	}

	other, stale, err := h.join(roomID, p)
	if stale != nil {
		// The same browser on a new connection. Drop the old one without
		// telling the other party, because nobody actually left.
		h.log.Info("reclaimed slot", "room", roomID, "peer", p.id, "replaced", stale.id)
		_ = stale.conn.Close(ws.CloseGoingAway, "replaced by a new connection")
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
	}

	h.log.Info("joined", "room", roomID, "peer", p.id, "addr", conn.RemoteAddr().String())
	h.readLoop(p)
	h.log.Info("left", "room", roomID, "peer", p.id,
		"rx_packets", p.rxPackets.Load(), "rx_bytes", p.rxBytes.Load(),
		"invalid", p.invalid.Load(), "dropped", p.dropped.Load())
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
			if !ws.IsClean(err) {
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

// relayAudio validates the framing and hands the bytes to the other party.
func (h *Hub) relayAudio(p *Peer, data []byte) {
	if len(data) <= headerLen || data[0] != msgAudio {
		p.invalid.Add(1)
		return
	}
	pkt, err := opus.Parse(data[headerLen:])
	if err != nil {
		p.invalid.Add(1)
		return
	}
	p.rxPackets.Add(1)
	p.rxBytes.Add(uint64(len(data)))
	p.mu.Lock()
	p.last = pkt
	p.mu.Unlock()

	if other := h.other(p); other != nil {
		other.send(outMsg{op: ws.OpBinary, data: data})
	}
}

// handleControl accepts the small set of messages a browser may send and
// forwards the ones the other side cares about.
func (h *Hub) handleControl(p *Peer, data []byte) {
	var msg struct {
		Type   string  `json:"type"`
		Muted  bool    `json:"muted"`
		Active bool    `json:"active"`
		T      float64 `json:"t"`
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
	case "echo":
		if other := h.other(p); other != nil {
			other.sendControl(echo{"peer-echo", msg.T})
		}
	case "echo-reply":
		if other := h.other(p); other != nil {
			other.sendControl(echo{"peer-echo-reply", msg.T})
		}
	}
}

// join adds p to a room, creating it if needed. It returns the party already
// there, and any earlier connection of p's own that it displaced.
func (h *Hub) join(roomID string, p *Peer) (other, stale *Peer, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := h.rooms[roomID]
	if r == nil {
		if h.cfg.MaxRooms > 0 && len(h.rooms) >= h.cfg.MaxRooms {
			return nil, nil, ErrRoomFull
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
		return nil, nil, ErrRoomFull
	}
	if len(r.peers) == 1 {
		other = r.peers[0]
	}
	// Whoever finds the room empty holds the line. A party reclaiming its slot
	// keeps whatever role it had.
	if stale != nil {
		p.first.Store(stale.first.Load())
	} else {
		p.first.Store(len(r.peers) == 0)
	}
	r.peers = append(r.peers, p)
	p.room = r
	return other, stale, nil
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
	if len(r.peers) == 0 {
		delete(h.rooms, r.id)
	}
	// The last one standing holds the line, whenever it was that they arrived.
	promoted := len(r.peers) == 1 && other != nil && !other.first.Load()
	if promoted {
		other.first.Store(true)
	}
	h.mu.Unlock()

	if other != nil {
		other.sendControl(struct {
			Type string `json:"type"`
			Peer string `json:"peer"`
		}{"peer-leave", p.id})
		if promoted {
			other.sendControl(roleMsg{"role", true})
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
	Muted    bool   `json:"muted"`
	Active   bool   `json:"active"`
	First    bool   `json:"first"`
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
			p.mu.Unlock()
			ps := PeerStats{
				ID:      p.id,
				Muted:   p.muted.Load(),
				Active:  p.active.Load(),
				First:   p.first.Load(),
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

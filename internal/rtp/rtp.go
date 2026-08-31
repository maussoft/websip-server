// Package rtp carries the audio of a SIP call (RFC 3550), plus the keypad
// tones a call sometimes needs after it is answered (RFC 4733).
//
// It does not decode anything. A payload goes out the way it arrived from the
// browser and comes in the way it is handed on, which is what lets the server
// run a call without an audio codec anywhere in it.
package rtp

import (
	crand "crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"
)

// ErrShort reports a datagram too small to be an RTP packet.
var ErrShort = errors.New("rtp: packet shorter than its header")

const version = 2

// Packet is one RTP packet with its header taken apart. Contributing sources
// and header extensions are parsed only far enough to skip them: a two party
// call has neither.
type Packet struct {
	PayloadType uint8
	Marker      bool
	Sequence    uint16
	Timestamp   uint32
	SSRC        uint32
	Payload     []byte
}

// Parse reads a received datagram.
func Parse(b []byte) (Packet, error) {
	if len(b) < 12 {
		return Packet{}, ErrShort
	}
	if b[0]>>6 != version {
		return Packet{}, fmt.Errorf("rtp: version %d, want %d", b[0]>>6, version)
	}
	p := Packet{
		PayloadType: b[1] & 0x7f,
		Marker:      b[1]&0x80 != 0,
		Sequence:    binary.BigEndian.Uint16(b[2:]),
		Timestamp:   binary.BigEndian.Uint32(b[4:]),
		SSRC:        binary.BigEndian.Uint32(b[8:]),
	}

	off := 12 + int(b[0]&0x0f)*4 // contributing sources
	if off > len(b) {
		return Packet{}, ErrShort
	}
	if b[0]&0x10 != 0 { // a header extension, which we step over
		if off+4 > len(b) {
			return Packet{}, ErrShort
		}
		off += 4 + int(binary.BigEndian.Uint16(b[off+2:]))*4
		if off > len(b) {
			return Packet{}, ErrShort
		}
	}
	end := len(b)
	if b[0]&0x20 != 0 { // padding, whose last byte says how much
		pad := int(b[end-1])
		if pad == 0 || end-pad < off {
			return Packet{}, ErrShort
		}
		end -= pad
	}
	p.Payload = b[off:end]
	return p, nil
}

// AppendTo writes the packet onto dst.
func (p Packet) AppendTo(dst []byte) []byte {
	head := [12]byte{}
	head[0] = version << 6
	head[1] = p.PayloadType
	if p.Marker {
		head[1] |= 0x80
	}
	binary.BigEndian.PutUint16(head[2:], p.Sequence)
	binary.BigEndian.PutUint32(head[4:], p.Timestamp)
	binary.BigEndian.PutUint32(head[8:], p.SSRC)
	dst = append(dst, head[:]...)
	return append(dst, p.Payload...)
}

// ------------------------------------------------------------- the session --

// Session is one RTP stream pair on an even numbered port, with the odd port
// above it held for RTCP so that nothing else takes it.
//
// It sends to wherever the far end's packets came from rather than to the
// address in their SDP. That is what makes a call work through NAT, and it
// costs nothing when there is none: the two are the same address.
type Session struct {
	conn *net.UDPConn
	rtcp *net.UDPConn
	port int

	mu      sync.Mutex
	remote  *net.UDPAddr
	latched bool
	ssrc    uint32
	seq     uint16
	ts      uint32

	// Keypad tones are sent in the audio stream's own sequence, so they are
	// emitted from the send path rather than by a writer of their own.
	dtmfPT      uint8
	pending     []byte
	event       byte
	eventActive bool
	eventTS     uint32
	eventLen    uint32
	eventEnds   int

	closeOnce sync.Once
	closed    chan struct{}
}

// Listen opens a session on the first free even port in the range.
func Listen(ip net.IP, low, high int) (*Session, error) {
	if low <= 0 {
		low, high = 40000, 40100
	}
	if low%2 != 0 {
		low++
	}
	var lastErr error
	// A call needs a pair: the even port and the odd one above it. Stopping at
	// high rather than high-1 would hand out a pair whose second half is
	// outside the range the operator opened in the firewall.
	for port := low; port+1 <= high; port += 2 {
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: ip, Port: port})
		if err != nil {
			lastErr = err
			continue
		}
		// RTCP conventionally lives on the port above. Nothing here speaks it,
		// but holding the port keeps another call from being handed it and
		// keeps whatever the far end sends off an unrelated socket.
		rtcp, err := net.ListenUDP("udp4", &net.UDPAddr{IP: ip, Port: port + 1})
		if err != nil {
			conn.Close()
			lastErr = err
			continue
		}
		s := &Session{
			conn:   conn,
			rtcp:   rtcp,
			port:   port,
			ssrc:   randomUint32(),
			seq:    uint16(randomUint32()),
			ts:     randomUint32(),
			closed: make(chan struct{}),
		}
		go s.drainRTCP()
		return s, nil
	}
	if lastErr == nil {
		lastErr = errors.New("empty port range")
	}
	return nil, fmt.Errorf("rtp: no free port in %d-%d: %w", low, high, lastErr)
}

// Port is the even port the far end should send audio to.
func (s *Session) Port() int { return s.port }

// LocalIP is the address the socket ended up bound to, which is the one to put
// in an SDP when nothing better is known.
func (s *Session) LocalIP() net.IP {
	if a, ok := s.conn.LocalAddr().(*net.UDPAddr); ok {
		return a.IP
	}
	return nil
}

// SetRemote points the stream at the address from the far end's SDP. The first
// packet that actually arrives may override it.
func (s *Session) SetRemote(addr *net.UDPAddr) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.remote = addr
	s.latched = false
}

// SetDTMFPayload records the payload type negotiated for keypad tones. Zero
// disables them, which is what an SDP without telephone-event means.
func (s *Session) SetDTMFPayload(pt uint8) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dtmfPT = pt
}

// DTMF queues keypad digits. They go out in the gaps the audio would have
// filled, because a receiver reads one stream and both share its sequence.
func (s *Session) DTMF(digits string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dtmfPT == 0 {
		return
	}
	for i := 0; i < len(digits); i++ {
		if ev, ok := dtmfEvent(digits[i]); ok {
			s.pending = append(s.pending, ev)
		}
	}
}

// dtmfEvent maps a keypad character to its RFC 4733 event number.
func dtmfEvent(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c == '*':
		return 10, true
	case c == '#':
		return 11, true
	case c >= 'A' && c <= 'D':
		return 12 + (c - 'A'), true
	case c >= 'a' && c <= 'd':
		return 12 + (c - 'a'), true
	}
	return 0, false
}

// dtmfPackets is how many packets one digit lasts, and how many of those carry
// the end flag. At the usual 20 ms packet that is 160 ms of tone, comfortably
// above the 40 ms a gateway needs to recognise it, and the end is sent three
// times because it is the one packet that must not be lost.
const (
	dtmfPackets = 8
	dtmfEnds    = 3
)

// Send puts one payload on the wire, advancing the clock by the number of
// samples it represents. While a keypad tone is playing the audio is held back
// and the tone goes out in its place, which is what a telephone does.
func (s *Session) Send(pt uint8, marker bool, samples uint32, payload []byte) error {
	s.mu.Lock()
	remote := s.remote
	if remote == nil {
		s.mu.Unlock()
		return nil // nowhere to send yet; the far end has not described itself
	}

	var pkt Packet
	switch {
	case s.eventActive || len(s.pending) > 0:
		pkt = s.nextToneLocked(samples)
	default:
		s.seq++
		pkt = Packet{
			PayloadType: pt,
			Marker:      marker,
			Sequence:    s.seq,
			Timestamp:   s.ts,
			SSRC:        s.ssrc,
			Payload:     payload,
		}
		s.ts += samples
	}
	s.mu.Unlock()

	_, err := s.conn.WriteToUDP(pkt.AppendTo(make([]byte, 0, 12+len(pkt.Payload))), remote)
	return err
}

// Skip advances the stream clock past audio that never arrived.
//
// Nothing is sent, because there is nothing to send: the point is that the
// next packet carries a timestamp saying when it was spoken rather than one
// that pretends it followed on from the last. Without it a call that loses
// frames is a stream shorter than the conversation it carries, with a
// sequence number space that shows no loss at all, so the far end conceals
// nothing and hears the talker slowly running ahead of themselves.
//
// The sequence numbers stay contiguous. What did not arrive here was never on
// the wire to the far end, and numbering a hole would have them counting a
// loss on a path where nothing was lost.
//
// A keypad tone owns the clock while it plays and hands it back at the end, so
// a gap during one is left alone.
func (s *Session) Skip(samples uint32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.eventActive || len(s.pending) > 0 {
		return
	}
	s.ts += samples
}

// nextToneLocked builds the next packet of a keypad tone. Every packet of one
// event carries the timestamp the event started at; the duration field grows
// until the tone ends, and only then does the stream clock jump past it.
func (s *Session) nextToneLocked(samples uint32) Packet {
	if !s.eventActive {
		s.eventActive = true
		s.event, s.pending = s.pending[0], s.pending[1:]
		s.eventTS = s.ts
		s.eventLen = 0
		s.eventEnds = 0
	}

	end := s.eventEnds > 0
	if !end {
		s.eventLen += samples
	}
	// The first packet of an event is marked, the way the first packet of a
	// talk spurt is, so a receiver knows a new tone started rather than that
	// the old one was repeated.
	first := s.eventLen == samples && s.eventEnds == 0

	payload := []byte{s.event, 10, 0, 0} // volume 10 dBm0, the usual level
	if end {
		payload[1] |= 0x80 // the E bit: this tone is over
	}
	binary.BigEndian.PutUint16(payload[2:], uint16(s.eventLen))

	s.seq++
	pkt := Packet{
		PayloadType: s.dtmfPT,
		Marker:      first,
		Sequence:    s.seq,
		Timestamp:   s.eventTS,
		SSRC:        s.ssrc,
		Payload:     payload,
	}

	switch {
	case s.eventEnds > 0:
		s.eventEnds++
		if s.eventEnds > dtmfEnds {
			// The tone is finished: hand the clock back to the audio, moved on
			// by exactly as much time as the tone occupied.
			s.eventActive = false
			s.ts = s.eventTS + s.eventLen
		}
	case s.eventLen >= uint32(dtmfPackets)*samples:
		s.eventEnds = 1
	}
	return pkt
}

// Receive delivers packets until the session is closed. It latches the far
// end's address on the first packet, which is how symmetric RTP survives NAT.
func (s *Session) Receive(fn func(Packet)) {
	buf := make([]byte, 2048)
	for {
		n, from, err := s.conn.ReadFromUDP(buf)
		if err != nil {
			select {
			case <-s.closed:
			default:
			}
			return
		}
		s.mu.Lock()
		if !s.latched && from != nil {
			s.latched = true
			// Trust where the packets came from over where the SDP said they
			// would: behind NAT the two differ, and only one of them works.
			s.remote = from
		}
		s.mu.Unlock()

		pkt, err := Parse(buf[:n])
		if err != nil {
			continue
		}
		fn(pkt)
	}
}

// Remote is the address audio is currently being sent to.
func (s *Session) Remote() *net.UDPAddr {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.remote
}

// drainRTCP throws away whatever arrives on the companion port. A phone that
// never reports is common enough that no PBX depends on it, but a socket that
// nobody reads fills its buffer and logs errors on some systems.
func (s *Session) drainRTCP() {
	buf := make([]byte, 1500)
	for {
		if _, _, err := s.rtcp.ReadFromUDP(buf); err != nil {
			return
		}
	}
}

func (s *Session) Close() {
	s.closeOnce.Do(func() {
		close(s.closed)
		s.conn.Close()
		s.rtcp.Close()
	})
}

// randomUint32 seeds the identifiers RTP wants unpredictable.
func randomUint32() uint32 {
	var b [4]byte
	if _, err := cryptoRead(b[:]); err != nil {
		return uint32(time.Now().UnixNano())
	}
	return binary.BigEndian.Uint32(b[:])
}

// cryptoRead is a seam so the fallback above stays testable without reaching
// into crypto/rand from every call site.
var cryptoRead = crand.Read

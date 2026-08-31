package rtp

import (
	"bytes"
	"net"
	"testing"
	"time"
)

func TestParseAndBuildRoundTrip(t *testing.T) {
	in := Packet{
		PayloadType: 8, Marker: true, Sequence: 4242,
		Timestamp: 160000, SSRC: 0xdeadbeef,
		Payload: []byte{1, 2, 3, 4},
	}
	got, err := Parse(in.AppendTo(nil))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got.PayloadType != 8 || !got.Marker || got.Sequence != 4242 ||
		got.Timestamp != 160000 || got.SSRC != 0xdeadbeef {
		t.Errorf("header did not survive: %+v", got)
	}
	if !bytes.Equal(got.Payload, in.Payload) {
		t.Errorf("payload: %v", got.Payload)
	}
}

func TestParseSkipsContributingSourcesAndExtensions(t *testing.T) {
	// Version 2, one contributing source, an extension header, payload 0.
	pkt := []byte{
		0x91, 0x00, 0x00, 0x01, // V=2, X=1, CC=1
		0x00, 0x00, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x01, // SSRC
		0x00, 0x00, 0x00, 0x02, // the one contributing source
		0xbe, 0xde, 0x00, 0x01, // extension: profile, one 32 bit word
		0x11, 0x22, 0x33, 0x44,
		0xaa, 0xbb, // the payload
	}
	got, err := Parse(pkt)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !bytes.Equal(got.Payload, []byte{0xaa, 0xbb}) {
		t.Errorf("payload after the extension: %v", got.Payload)
	}
}

func TestParseRejectsRubbish(t *testing.T) {
	for _, b := range [][]byte{
		nil,
		{0x80},
		{0x40, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, // version 1
		{0x9f, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, // fifteen sources that are not there
	} {
		if _, err := Parse(b); err == nil {
			t.Errorf("expected %v to be refused", b)
		}
	}
}

// TestSendAdvancesTheClock checks the two things a receiver depends on: the
// sequence goes up by one per packet, and the timestamp by the samples sent.
func TestSendAdvancesTheClock(t *testing.T) {
	s, peer := sessionPair(t, 41500)
	defer s.Close()
	defer peer.Close()

	payload := make([]byte, 160)
	for i := 0; i < 3; i++ {
		if err := s.Send(8, i == 0, 160, payload); err != nil {
			t.Fatalf("send: %v", err)
		}
	}

	var first Packet
	for i := 0; i < 3; i++ {
		p := receive(t, peer)
		if i == 0 {
			first = p
			if !p.Marker {
				t.Error("the first packet of a stream should be marked")
			}
			continue
		}
		if p.Sequence != first.Sequence+uint16(i) {
			t.Errorf("packet %d: sequence %d, want %d", i, p.Sequence, first.Sequence+uint16(i))
		}
		if p.Timestamp != first.Timestamp+uint32(160*i) {
			t.Errorf("packet %d: timestamp %d, want %d", i, p.Timestamp, first.Timestamp+uint32(160*i))
		}
		if p.SSRC != first.SSRC {
			t.Error("the stream changed identity mid call")
		}
	}
}

// TestDTMFHoldsItsTimestampAndThenHandsTheClockBack walks one keypad tone.
func TestDTMFHoldsItsTimestampAndThenHandsTheClockBack(t *testing.T) {
	s, peer := sessionPair(t, 41520)
	defer s.Close()
	defer peer.Close()

	s.SetDTMFPayload(101)
	s.Send(8, true, 160, make([]byte, 160)) // one packet of audio first
	start := receive(t, peer)

	s.DTMF("5")
	var events []Packet
	for i := 0; i < dtmfPackets+dtmfEnds+1; i++ {
		s.Send(8, false, 160, make([]byte, 160))
		p := receive(t, peer)
		if p.PayloadType != 101 {
			// The tone is over and the audio has resumed.
			if p.Timestamp != start.Timestamp+160+uint32(len(events))*0 {
				// checked properly below
			}
			events = append(events, p)
			break
		}
		events = append(events, p)
	}

	tone := events[:len(events)-1]
	after := events[len(events)-1]
	if len(tone) < 2 {
		t.Fatalf("expected several packets of tone, got %d", len(tone))
	}

	toneTS := tone[0].Timestamp
	var duration uint32
	for i, p := range tone {
		if p.Timestamp != toneTS {
			t.Errorf("tone packet %d moved the clock to %d; every packet of one "+
				"event carries the timestamp it started at", i, p.Timestamp)
		}
		if p.Payload[0] != 5 {
			t.Errorf("tone packet %d is event %d, want 5", i, p.Payload[0])
		}
		d := uint32(p.Payload[2])<<8 | uint32(p.Payload[3])
		if d < duration {
			t.Errorf("the duration went backwards: %d after %d", d, duration)
		}
		duration = d
	}
	if !tone[0].Marker {
		t.Error("the first packet of a tone should be marked")
	}
	last := tone[len(tone)-1]
	if last.Payload[1]&0x80 == 0 {
		t.Error("the last packet of a tone must set the end bit")
	}
	// Audio picks up exactly where the tone finished, so the far end's clock
	// never jumps or stalls.
	if after.PayloadType != 8 {
		t.Fatalf("expected audio after the tone, got payload type %d", after.PayloadType)
	}
	if after.Timestamp != toneTS+duration {
		t.Errorf("audio resumed at %d, want %d (the tone started at %d and ran %d)",
			after.Timestamp, toneTS+duration, toneTS, duration)
	}
}

// TestSymmetricRTPFollowsWhereThePacketsCameFrom is what makes a call work
// through NAT: the address in the SDP is a guess, the source address is not.
func TestSymmetricRTPFollowsWhereThePacketsCameFrom(t *testing.T) {
	s, err := Listen(net.IPv4(127, 0, 0, 1), 41540, 41560)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer s.Close()

	// Point it somewhere useless, the way a description behind NAT does.
	s.SetRemote(&net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 9})

	real1, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("peer: %v", err)
	}
	defer real1.Close()

	go s.Receive(func(Packet) {})

	// The far end speaks first, from the address that actually works.
	hello := Packet{PayloadType: 8, Sequence: 1, Payload: []byte{1}}
	real1.WriteToUDP(hello.AppendTo(nil), &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: s.Port()})
	time.Sleep(150 * time.Millisecond)

	s.Send(8, false, 160, make([]byte, 160))
	real1.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 2048)
	if _, _, err := real1.ReadFromUDP(buf); err != nil {
		t.Fatalf("audio did not follow the source address: %v", err)
	}
}

func sessionPair(t *testing.T, port int) (*Session, *net.UDPConn) {
	t.Helper()
	peer, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("peer: %v", err)
	}
	s, err := Listen(net.IPv4(127, 0, 0, 1), port, port+18)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s.SetRemote(peer.LocalAddr().(*net.UDPAddr))
	return s, peer
}

func receive(t *testing.T, c *net.UDPConn) Packet {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 2048)
	n, _, err := c.ReadFromUDP(buf)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	p, err := Parse(buf[:n])
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return p
}

// Audio that never arrived is still time that passed. The stream clock has to
// step over it, or the call is shorter than the conversation it carries and
// the far end hears the talker running ahead of themselves.
func TestSkipLeavesAHoleInTheClockAndNotInTheNumbering(t *testing.T) {
	s, peer := sessionPair(t, 41540)
	defer s.Close()
	defer peer.Close()

	payload := make([]byte, 160)
	if err := s.Send(8, true, 160, payload); err != nil {
		t.Fatalf("send: %v", err)
	}
	// Two frames of the browser's went missing between these two.
	s.Skip(2 * 160)
	if err := s.Send(8, false, 160, payload); err != nil {
		t.Fatalf("send: %v", err)
	}

	first, second := receive(t, peer), receive(t, peer)
	if got := second.Timestamp - first.Timestamp; got != 3*160 {
		t.Errorf("the clock moved %d samples over a gap of two frames, want %d", got, 3*160)
	}
	// The far end lost nothing: what went missing never reached the wire, and
	// numbering a hole would have them counting a loss that never happened.
	if got := second.Sequence - first.Sequence; got != 1 {
		t.Errorf("the sequence jumped by %d, want 1", got)
	}
}

// A keypad tone owns the clock while it plays and hands it back with the tone
// measured exactly, so a gap in the audio underneath it is not the audio's to
// account for.
func TestSkipDuringAToneLeavesTheToneAlone(t *testing.T) {
	s, peer := sessionPair(t, 41560)
	defer s.Close()
	defer peer.Close()

	s.SetDTMFPayload(101)
	payload := make([]byte, 160)
	if err := s.Send(8, true, 160, payload); err != nil {
		t.Fatalf("send: %v", err)
	}
	receive(t, peer)

	s.DTMF("1")
	// One tone packet, so the event is now running.
	if err := s.Send(8, false, 160, payload); err != nil {
		t.Fatalf("send: %v", err)
	}
	tone := receive(t, peer)
	s.Skip(10 * 160)
	if err := s.Send(8, false, 160, payload); err != nil {
		t.Fatalf("send: %v", err)
	}
	if next := receive(t, peer); next.Timestamp != tone.Timestamp {
		t.Errorf("the tone's timestamp moved from %d to %d", tone.Timestamp, next.Timestamp)
	}
}

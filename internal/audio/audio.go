// Package audio is the frame layout the browser and the server agree on, and
// the only opinion this program has about the bytes inside it.
//
// Nothing here decodes anything. A frame is checked for being a well formed
// packet of the codec it says it is, and then it is forwarded untouched. That
// is the whole reason the server needs no codec library, not even for a
// telephone call: the browser encodes, the telephone network encodes, and this
// process only ever moves the result.
package audio

import (
	"encoding/binary"
	"errors"

	"github.com/mevdschee/websocket-audio-server/internal/opus"
)

// Binary message layout, identical in both directions:
//
//	byte  0    message type, which is also the codec of what follows
//	bytes 1-4  sequence number, big endian uint32
//	bytes 5..  the audio payload
//
// A browser holds one call at a time, so a packet needs no call id. The codec
// is in the message rather than agreed in advance, so either side can change
// what it sends without a handshake to get out of step with. It only ever
// changes when a call is placed or answered, where the far end chooses.
const (
	TypeOpus byte = 0x01
	TypePCMU byte = 0x02
	TypePCMA byte = 0x03

	// HeaderLen is the type byte plus the sequence number.
	HeaderLen = 5
)

// Codec names as they travel in control messages and appear in the stats.
const (
	CodecOpus = "opus"
	CodecPCMU = "pcmu"
	CodecPCMA = "pcma"
)

// Type returns the message type that carries a codec.
func Type(codec string) byte {
	switch codec {
	case CodecPCMU:
		return TypePCMU
	case CodecPCMA:
		return TypePCMA
	}
	return TypeOpus
}

// Name returns the codec a message type carries, or "" for a type this
// program does not know.
func Name(t byte) string {
	switch t {
	case TypeOpus:
		return CodecOpus
	case TypePCMU:
		return CodecPCMU
	case TypePCMA:
		return CodecPCMA
	}
	return ""
}

// G.711 is one byte per sample at 8 kHz, so a packet's length is its duration.
// Nothing else about it can be checked: every byte is a valid sample. These
// bounds are the range of packet durations any telephone actually sends.
const (
	g711BytesPerMs = 8
	g711MinMs      = 5
	g711MaxMs      = 120
)

// ErrMalformed is what every rejection here comes back as. The caller counts
// them and drops the packet; there is nothing else to be done with one.
var ErrMalformed = errors.New("audio: not a well formed frame")

// Frame builds a message out of a codec's payload.
func Frame(t byte, seq uint32, payload []byte) []byte {
	b := make([]byte, HeaderLen+len(payload))
	b[0] = t
	binary.BigEndian.PutUint32(b[1:], seq)
	copy(b[HeaderLen:], payload)
	return b
}

// Packet is one checked frame, ready to be forwarded.
type Packet struct {
	Type     byte
	Codec    string
	Sequence uint32
	Payload  []byte
	// Opus carries the framing this program did read, which is the packet's
	// duration and channel count. It is zero for G.711.
	Opus opus.Packet
}

// Parse checks a frame's framing without decoding its audio. Relaying bytes
// nobody has looked at is how a server ends up forwarding whatever anyone
// sends, so every packet goes through here on its way across.
func Parse(data []byte) (Packet, error) {
	if len(data) <= HeaderLen {
		return Packet{}, ErrMalformed
	}
	p := Packet{
		Type:     data[0],
		Codec:    Name(data[0]),
		Sequence: binary.BigEndian.Uint32(data[1:HeaderLen]),
		Payload:  data[HeaderLen:],
	}
	switch p.Type {
	case TypeOpus:
		pkt, err := opus.Parse(p.Payload)
		if err != nil {
			return Packet{}, ErrMalformed
		}
		p.Opus = pkt
	case TypePCMU, TypePCMA:
		// A companded sample carries no structure to check, so the length is
		// the only thing that can be wrong: it has to be a whole number of
		// milliseconds, and a plausible number of them.
		n := len(p.Payload)
		if n%g711BytesPerMs != 0 {
			return Packet{}, ErrMalformed
		}
		if ms := n / g711BytesPerMs; ms < g711MinMs || ms > g711MaxMs {
			return Packet{}, ErrMalformed
		}
	default:
		return Packet{}, ErrMalformed
	}
	return p, nil
}

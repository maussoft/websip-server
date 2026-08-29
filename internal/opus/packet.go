// Package opus parses the framing of Opus packets (RFC 6716 section 3) in pure
// Go. It reads the table of contents byte and the frame lengths; it does not
// decode audio, which would need libopus and therefore cgo.
//
// The server uses this to reject anything that is not a well formed Opus
// packet before relaying it, and to report what the peers are actually sending.
package opus

import (
	"errors"
	"fmt"
	"time"
)

// Mode is the coding layer selected by the packet's config number.
type Mode uint8

const (
	ModeSILK Mode = iota
	ModeHybrid
	ModeCELT
)

func (m Mode) String() string {
	switch m {
	case ModeSILK:
		return "SILK"
	case ModeHybrid:
		return "Hybrid"
	case ModeCELT:
		return "CELT"
	}
	return "unknown"
}

// Bandwidth is the audio bandwidth the packet was coded at.
type Bandwidth uint8

const (
	Narrowband Bandwidth = iota
	Mediumband
	Wideband
	SuperWideband
	Fullband
)

func (b Bandwidth) String() string {
	switch b {
	case Narrowband:
		return "NB"
	case Mediumband:
		return "MB"
	case Wideband:
		return "WB"
	case SuperWideband:
		return "SWB"
	case Fullband:
		return "FB"
	}
	return "unknown"
}

const (
	ms = time.Millisecond
	us = time.Microsecond
)

// maxPacketDuration is the ceiling RFC 6716 places on a single packet.
const maxPacketDuration = 120 * ms

// maxFrameLength is the largest a single Opus frame may be.
const maxFrameLength = 1275

// configFrameDuration maps the 5 bit config number to the duration of one
// frame. Indices 0-11 are SILK, 12-15 Hybrid, 16-31 CELT.
var configFrameDuration = [32]time.Duration{
	10 * ms, 20 * ms, 40 * ms, 60 * ms, // SILK NB
	10 * ms, 20 * ms, 40 * ms, 60 * ms, // SILK MB
	10 * ms, 20 * ms, 40 * ms, 60 * ms, // SILK WB
	10 * ms, 20 * ms, // Hybrid SWB
	10 * ms, 20 * ms, // Hybrid FB
	2500 * us, 5 * ms, 10 * ms, 20 * ms, // CELT NB
	2500 * us, 5 * ms, 10 * ms, 20 * ms, // CELT WB
	2500 * us, 5 * ms, 10 * ms, 20 * ms, // CELT SWB
	2500 * us, 5 * ms, 10 * ms, 20 * ms, // CELT FB
}

var configBandwidth = [32]Bandwidth{
	Narrowband, Narrowband, Narrowband, Narrowband,
	Mediumband, Mediumband, Mediumband, Mediumband,
	Wideband, Wideband, Wideband, Wideband,
	SuperWideband, SuperWideband,
	Fullband, Fullband,
	Narrowband, Narrowband, Narrowband, Narrowband,
	Wideband, Wideband, Wideband, Wideband,
	SuperWideband, SuperWideband, SuperWideband, SuperWideband,
	Fullband, Fullband, Fullband, Fullband,
}

// ErrInvalid reports a packet that does not obey the Opus framing rules.
var ErrInvalid = errors.New("opus: invalid packet")

// Packet describes one Opus packet without decoding its audio.
type Packet struct {
	Config        uint8         // 0-31, the TOC config number
	Mode          Mode          // coding layer implied by Config
	Bandwidth     Bandwidth     // audio bandwidth implied by Config
	Channels      int           // 1 or 2
	Frames        int           // number of audio frames in the packet
	FrameDuration time.Duration // duration of one frame
	Duration      time.Duration // Frames * FrameDuration
	VBR           bool          // frames have individually coded lengths
	Padding       int           // padding bytes carried by the packet
}

func (p Packet) String() string {
	return fmt.Sprintf("opus %s/%s %dch %d frame(s) %v",
		p.Mode, p.Bandwidth, p.Channels, p.Frames, p.Duration)
}

// frameLength reads a one or two byte frame length starting at i, returning the
// length and the offset just past it.
func frameLength(b []byte, i int) (length, next int, err error) {
	if i >= len(b) {
		return 0, 0, fmt.Errorf("%w: truncated frame length", ErrInvalid)
	}
	v := int(b[i])
	i++
	if v < 252 {
		return v, i, nil
	}
	if i >= len(b) {
		return 0, 0, fmt.Errorf("%w: truncated frame length", ErrInvalid)
	}
	// Two byte form: the second byte carries multiples of four.
	length = v + int(b[i])*4
	return length, i + 1, nil
}

// Parse reads the table of contents and frame lengths of an Opus packet and
// verifies they are self consistent.
func Parse(b []byte) (Packet, error) {
	if len(b) == 0 {
		return Packet{}, fmt.Errorf("%w: empty", ErrInvalid)
	}
	toc := b[0]
	config := toc >> 3
	p := Packet{
		Config:        config,
		Bandwidth:     configBandwidth[config],
		FrameDuration: configFrameDuration[config],
		Channels:      1 + int(toc>>2&1),
	}
	switch {
	case config < 12:
		p.Mode = ModeSILK
	case config < 16:
		p.Mode = ModeHybrid
	default:
		p.Mode = ModeCELT
	}

	switch toc & 0x3 {
	case 0: // one frame
		p.Frames = 1
		if len(b)-1 > maxFrameLength {
			return Packet{}, fmt.Errorf("%w: frame too long", ErrInvalid)
		}
	case 1: // two frames, equal length
		p.Frames = 2
		if (len(b)-1)%2 != 0 {
			return Packet{}, fmt.Errorf("%w: odd payload for two equal frames", ErrInvalid)
		}
		if (len(b)-1)/2 > maxFrameLength {
			return Packet{}, fmt.Errorf("%w: frame too long", ErrInvalid)
		}
	case 2: // two frames, first length coded
		p.Frames = 2
		p.VBR = true
		first, next, err := frameLength(b, 1)
		if err != nil {
			return Packet{}, err
		}
		second := len(b) - next - first
		if first > maxFrameLength || second < 0 || second > maxFrameLength {
			return Packet{}, fmt.Errorf("%w: frame lengths exceed payload", ErrInvalid)
		}
	case 3: // arbitrary frame count
		if len(b) < 2 {
			return Packet{}, fmt.Errorf("%w: missing frame count byte", ErrInvalid)
		}
		fc := b[1]
		p.VBR = fc&0x80 != 0
		hasPadding := fc&0x40 != 0
		p.Frames = int(fc & 0x3f)
		if p.Frames < 1 {
			return Packet{}, fmt.Errorf("%w: zero frame count", ErrInvalid)
		}
		if time.Duration(p.Frames)*p.FrameDuration > maxPacketDuration {
			return Packet{}, fmt.Errorf("%w: packet longer than 120 ms", ErrInvalid)
		}
		i := 2
		if hasPadding {
			// Padding length is a sequence of bytes; 255 means "254 more, keep
			// reading", any other value ends the sequence.
			for {
				if i >= len(b) {
					return Packet{}, fmt.Errorf("%w: truncated padding length", ErrInvalid)
				}
				v := b[i]
				i++
				if v == 255 {
					p.Padding += 254
					continue
				}
				p.Padding += int(v)
				break
			}
		}
		if p.VBR {
			// All frames but the last carry an explicit length.
			total := 0
			for k := 0; k < p.Frames-1; k++ {
				var l int
				var err error
				l, i, err = frameLength(b, i)
				if err != nil {
					return Packet{}, err
				}
				if l > maxFrameLength {
					return Packet{}, fmt.Errorf("%w: frame too long", ErrInvalid)
				}
				total += l
			}
			last := len(b) - i - p.Padding - total
			if last < 0 || last > maxFrameLength {
				return Packet{}, fmt.Errorf("%w: frame lengths exceed payload", ErrInvalid)
			}
		} else {
			remaining := len(b) - i - p.Padding
			if remaining < 0 {
				return Packet{}, fmt.Errorf("%w: padding exceeds payload", ErrInvalid)
			}
			if remaining%p.Frames != 0 {
				return Packet{}, fmt.Errorf("%w: payload not divisible by frame count", ErrInvalid)
			}
			if remaining/p.Frames > maxFrameLength {
				return Packet{}, fmt.Errorf("%w: frame too long", ErrInvalid)
			}
		}
	}

	p.Duration = time.Duration(p.Frames) * p.FrameDuration
	if p.Duration > maxPacketDuration {
		return Packet{}, fmt.Errorf("%w: packet longer than 120 ms", ErrInvalid)
	}
	return p, nil
}

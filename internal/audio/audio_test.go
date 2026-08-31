package audio

import (
	"encoding/binary"
	"testing"
)

// A valid Opus packet: TOC 0x78 is config 15, one mono 20 ms fullband hybrid
// frame, which is what the browser sends at these settings.
func opusFrame(seq uint32, extra ...byte) []byte {
	return Frame(TypeOpus, seq, append([]byte{0x78}, extra...))
}

func TestFrameAndParseAgree(t *testing.T) {
	got, err := Parse(opusFrame(7, 0x11, 0x22))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got.Sequence != 7 {
		t.Errorf("sequence = %d", got.Sequence)
	}
	if got.Codec != CodecOpus {
		t.Errorf("codec = %q", got.Codec)
	}
	if len(got.Payload) != 3 {
		t.Errorf("payload = %x", got.Payload)
	}
	// The framing was read without the audio being decoded, which is the whole
	// arrangement: the duration comes out of the packet's own header.
	if got.Opus.Duration <= 0 {
		t.Errorf("the opus packet's duration was not read: %v", got.Opus.Duration)
	}
}

func TestParseRefusesWhatItCannotForward(t *testing.T) {
	cases := map[string][]byte{
		"nothing at all":        {},
		"a header and no audio": {TypeOpus, 0, 0, 0, 1},
		// Frame count code 1 is two frames of equal size, so what follows has
		// to be an even number of bytes. Three cannot be split in two.
		"an opus packet that does not add up": {TypeOpus, 0, 0, 0, 1, 0x79, 0xaa, 0xbb, 0xcc},
		// G.711 is one byte per sample at 8 kHz, so a packet's length is its
		// duration, and these are not durations any telephone sends.
		"a g.711 packet that is not whole milliseconds":  Frame(TypePCMA, 1, make([]byte, 163)),
		"a g.711 packet too short to be a packet":        Frame(TypePCMU, 1, make([]byte, 8)),
		"a g.711 packet longer than any telephone sends": Frame(TypePCMU, 1, make([]byte, 8*200)),
		"a codec this program has never heard of":        {0x09, 0, 0, 0, 1, 0x11},
	}
	for name, data := range cases {
		if _, err := Parse(data); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestG711OfAPlausibleLengthGoesThrough(t *testing.T) {
	for _, ms := range []int{5, 20, 30, 120} {
		got, err := Parse(Frame(TypePCMA, 3, make([]byte, 8*ms)))
		if err != nil {
			t.Errorf("%d ms of a-law: %v", ms, err)
			continue
		}
		if got.Codec != CodecPCMA {
			t.Errorf("%d ms of a-law came back as %q", ms, got.Codec)
		}
	}
}

func TestTypeAndNameRoundTrip(t *testing.T) {
	for _, codec := range []string{CodecOpus, CodecPCMU, CodecPCMA} {
		if got := Name(Type(codec)); got != codec {
			t.Errorf("%q went round to %q", codec, got)
		}
	}
	// Anything else is Opus on the way out and nothing on the way back, which
	// keeps an unknown name from being forwarded as if it were a codec.
	if Type("g729") != TypeOpus {
		t.Error("an unknown codec did not fall back to opus")
	}
	if Name(0x09) != "" {
		t.Error("an unknown type was given a name")
	}
}

func TestTheHeaderIsWhereItSaysItIs(t *testing.T) {
	f := Frame(TypePCMU, 0xdeadbeef, []byte{1, 2, 3})
	if f[0] != TypePCMU {
		t.Errorf("type byte = %#x", f[0])
	}
	if binary.BigEndian.Uint32(f[1:5]) != 0xdeadbeef {
		t.Errorf("sequence = %x", f[1:5])
	}
	if len(f) != HeaderLen+3 {
		t.Errorf("frame is %d bytes", len(f))
	}
}

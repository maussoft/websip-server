package opus

import (
	"errors"
	"testing"
	"time"
)

func TestParseSingleFrame(t *testing.T) {
	// TOC 0x78: config 15, which is hybrid fullband with 20 ms frames, mono,
	// frame count code 0 meaning one frame.
	p, err := Parse([]byte{0x78, 0x01, 0x02, 0x03})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if p.Config != 15 {
		t.Errorf("config %d, want 15", p.Config)
	}
	if p.Mode != ModeHybrid {
		t.Errorf("mode %v, want Hybrid", p.Mode)
	}
	if p.Bandwidth != Fullband {
		t.Errorf("bandwidth %v, want FB", p.Bandwidth)
	}
	if p.Channels != 1 {
		t.Errorf("channels %d, want 1", p.Channels)
	}
	if p.Frames != 1 {
		t.Errorf("frames %d, want 1", p.Frames)
	}
	if p.Duration != 20*time.Millisecond {
		t.Errorf("duration %v, want 20ms", p.Duration)
	}
}

func TestParseReadsTheStereoFlag(t *testing.T) {
	p, err := Parse([]byte{0x78 | 0x04, 0xff})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if p.Channels != 2 {
		t.Errorf("channels %d, want 2", p.Channels)
	}
}

func TestParseModeAndBandwidthAcrossConfigs(t *testing.T) {
	cases := []struct {
		config    uint8
		mode      Mode
		bandwidth Bandwidth
		duration  time.Duration
	}{
		{0, ModeSILK, Narrowband, 10 * time.Millisecond},
		{3, ModeSILK, Narrowband, 60 * time.Millisecond},
		{5, ModeSILK, Mediumband, 20 * time.Millisecond},
		{10, ModeSILK, Wideband, 40 * time.Millisecond},
		{12, ModeHybrid, SuperWideband, 10 * time.Millisecond},
		{14, ModeHybrid, Fullband, 10 * time.Millisecond},
		{16, ModeCELT, Narrowband, 2500 * time.Microsecond},
		{22, ModeCELT, Wideband, 10 * time.Millisecond},
		{27, ModeCELT, SuperWideband, 20 * time.Millisecond},
		{31, ModeCELT, Fullband, 20 * time.Millisecond},
	}
	for _, c := range cases {
		p, err := Parse([]byte{c.config << 3, 0x00})
		if err != nil {
			t.Fatalf("config %d: %v", c.config, err)
		}
		if p.Mode != c.mode || p.Bandwidth != c.bandwidth || p.FrameDuration != c.duration {
			t.Errorf("config %d gave %v/%v/%v, want %v/%v/%v",
				c.config, p.Mode, p.Bandwidth, p.FrameDuration, c.mode, c.bandwidth, c.duration)
		}
	}
}

func TestParseTwoEqualFrames(t *testing.T) {
	// Code 1 splits the payload in two, so it must be even.
	if _, err := Parse([]byte{0x79, 0xaa, 0xbb}); err != nil {
		t.Fatalf("even payload rejected: %v", err)
	}
	if _, err := Parse([]byte{0x79, 0xaa, 0xbb, 0xcc}); !errors.Is(err, ErrInvalid) {
		t.Fatal("odd payload should be rejected")
	}
	p, _ := Parse([]byte{0x79, 0xaa, 0xbb})
	if p.Frames != 2 || p.Duration != 40*time.Millisecond {
		t.Errorf("got %d frames of %v, want 2 of 20ms", p.Frames, p.FrameDuration)
	}
}

func TestParseTwoFramesWithExplicitLength(t *testing.T) {
	// Code 2: one length byte, then that many bytes, then the rest.
	p, err := Parse([]byte{0x7a, 0x02, 0xaa, 0xbb, 0xcc})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if p.Frames != 2 || !p.VBR {
		t.Errorf("got %d frames vbr=%v, want 2 vbr=true", p.Frames, p.VBR)
	}
	// A first frame longer than the packet cannot be right.
	if _, err := Parse([]byte{0x7a, 0x20, 0xaa}); !errors.Is(err, ErrInvalid) {
		t.Fatal("overlong first frame should be rejected")
	}
	if _, err := Parse([]byte{0x7a}); !errors.Is(err, ErrInvalid) {
		t.Fatal("missing length byte should be rejected")
	}
}

func TestParseArbitraryFrameCount(t *testing.T) {
	// Code 3, constant bitrate, two frames over four payload bytes.
	p, err := Parse([]byte{0xfb, 0x02, 1, 2, 3, 4})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if p.Frames != 2 || p.VBR {
		t.Errorf("got %d frames vbr=%v, want 2 vbr=false", p.Frames, p.VBR)
	}
	// Five bytes cannot be split evenly in two.
	if _, err := Parse([]byte{0xfb, 0x02, 1, 2, 3, 4, 5}); !errors.Is(err, ErrInvalid) {
		t.Fatal("indivisible payload should be rejected")
	}
	if _, err := Parse([]byte{0xfb, 0x00, 1, 2}); !errors.Is(err, ErrInvalid) {
		t.Fatal("zero frame count should be rejected")
	}
}

func TestParseArbitraryFrameCountVariableBitrate(t *testing.T) {
	// VBR flag set, two frames, the first coded as three bytes.
	p, err := Parse([]byte{0xfb, 0x82, 0x03, 1, 2, 3, 4})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if p.Frames != 2 || !p.VBR {
		t.Errorf("got %d frames vbr=%v, want 2 vbr=true", p.Frames, p.VBR)
	}
	// Declaring more than the packet holds is invalid.
	if _, err := Parse([]byte{0xfb, 0x82, 0x40, 1, 2}); !errors.Is(err, ErrInvalid) {
		t.Fatal("frame length beyond the packet should be rejected")
	}
}

func TestParsePadding(t *testing.T) {
	// Padding flag set, two padding bytes declared, four bytes of audio.
	p, err := Parse([]byte{0xfb, 0x42, 0x02, 1, 2, 3, 4, 0, 0})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if p.Padding != 2 {
		t.Errorf("padding %d, want 2", p.Padding)
	}
	if _, err := Parse([]byte{0xfb, 0x42}); !errors.Is(err, ErrInvalid) {
		t.Fatal("truncated padding length should be rejected")
	}
}

func TestParseRejectsPacketsLongerThan120ms(t *testing.T) {
	// Config 3 is 60 ms per frame, so three frames exceed the limit.
	if _, err := Parse([]byte{0x1b, 0x03, 1, 2, 3}); !errors.Is(err, ErrInvalid) {
		t.Fatal("180ms packet should be rejected")
	}
	// Two of them sit exactly on the limit and are fine.
	if _, err := Parse([]byte{0x1b, 0x02, 1, 2}); err != nil {
		t.Fatalf("120ms packet rejected: %v", err)
	}
}

func TestParseRejectsEmptyPacket(t *testing.T) {
	if _, err := Parse(nil); !errors.Is(err, ErrInvalid) {
		t.Fatal("empty packet should be rejected")
	}
}

func TestParseRejectsOverlongFrame(t *testing.T) {
	// A single frame may not exceed 1275 bytes.
	if _, err := Parse(make([]byte, 1400)); !errors.Is(err, ErrInvalid) {
		t.Fatal("overlong frame should be rejected")
	}
}

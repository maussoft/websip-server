package outside

import (
	"errors"
	"fmt"
	"net"
	"sync"

	"github.com/mevdschee/websip-server/internal/audio"
	"github.com/mevdschee/websip-server/internal/baresip"
	"github.com/mevdschee/websip-server/internal/rtp"
	"github.com/mevdschee/websip-server/internal/sdp"
	"github.com/mevdschee/websip-server/internal/sip"
)

// call is one call over a line. It implements core.Outside.
type call struct {
	line     *line
	incoming bool
	answer   []byte // what an incoming call is answered with

	mu      sync.Mutex
	sip     *sip.Call
	media   *rtp.Session
	codec   codec
	known   bool // the other side has said what it speaks, and where
	flowing bool
	up      bool
	over    bool

	sent  bool
	tx    numbering // of the client, for where a frame goes in the stream
	rxSeq widening  // of the far end, for the client
}

// begin is the call existing at the SIP side.
func (c *call) begin(sc *sip.Call, media *rtp.Session) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sip, c.media = sc, media
	go media.Receive(c.heard)
}

// agree is the two ends knowing what they will speak.
func (c *call) agree(remote *net.UDPAddr, chosen codec) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.codec, c.known = chosen, true
	c.media.SetDTMFPayload(chosen.tones)
	c.media.SetRemote(remote)
}

func (c *call) agreed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.known
}

func (c *call) flow() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.flowing = !c.over
}

// finish stops the audio, and reports whether the call had been answered.
func (c *call) finish() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.over, c.flowing = true, false
	if c.media != nil {
		c.media.Close()
	}
	return c.up
}

// Answer implements core.Outside.
func (c *call) Answer() {
	c.line.do(func() {
		c.mu.Lock()
		sc, over := c.sip, c.over
		c.up = !over
		c.mu.Unlock()
		if !over {
			c.flow()
			sc.Answer(c.answer)
		}
	})
}

// Hangup implements core.Outside.
func (c *call) Hangup(reason string) {
	c.line.do(func() {
		c.mu.Lock()
		sc, over, ringing := c.sip, c.over, c.incoming && !c.up
		c.mu.Unlock()
		if over || sc == nil {
			return
		}
		c.finish()
		if !ringing {
			sc.Hangup()
			return
		}
		code := map[string]int{"busy": 486, "declined": 603}[reason]
		if code == 0 {
			code = 480
		}
		sc.Reject(code, "")
	})
}

// Digits implements core.Outside.
func (c *call) Digits(digits string) {
	c.mu.Lock()
	inBand := c.codec.tones != 0
	media := c.media
	c.mu.Unlock()
	if media == nil {
		return
	}
	if inBand {
		media.DTMF(digits)
		return
	}
	// The other side did not offer to take them with the audio.
	c.line.do(func() { c.line.ph.DTMFInfo(digits) })
}

// Restarted implements core.Outside.
func (c *call) Restarted() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tx = numbering{}
}

// Audio implements core.Outside.
func (c *call) Audio(frame []byte) {
	p, err := audio.Parse(frame)
	if err != nil {
		return
	}
	c.mu.Lock()
	// A client goes on in the previous codec for a moment when the far end has
	// chosen another, and that would be heard as a loud noise.
	if !c.flowing || p.Codec != c.codec.name {
		c.mu.Unlock()
		return
	}
	samples := uint32(len(p.Payload)) // G.711 is a byte for each, at 8 kHz
	if p.Type == audio.TypeOpus {
		samples = uint32(p.Opus.Duration.Milliseconds()) * 48
		if samples == 0 {
			samples = uint32(c.line.lines.cfg.Audio.FrameMs) * 48
		}
	}
	skip, ok := c.tx.step(p.Sequence, samples)
	media, pt, first := c.media, c.codec.pt, !c.sent
	c.sent = c.sent || ok
	c.mu.Unlock()
	if !ok {
		return
	}
	if skip > 0 {
		media.Skip(skip)
	}
	media.Send(pt, first, samples, p.Payload)
}

// heard is a packet from the far end.
func (c *call) heard(p rtp.Packet) {
	c.mu.Lock()
	ok := c.flowing && p.PayloadType == c.codec.pt && len(p.Payload) > 0
	var frame []byte
	if ok {
		frame = audio.Frame(audio.Type(c.codec.name), c.rxSeq.widen(p.Sequence), p.Payload)
	}
	c.mu.Unlock()
	if ok {
		c.line.owner.LineAudio(c, frame)
	}
}

// resync is the gap past which a jump in a numbering is a new beginning rather
// than frames that were lost.
const resync = 1000

// numbering follows what a client sends, so that time which was lost on the way
// is not lost in the stream as well.
type numbering struct {
	seen     bool
	seq, dur uint32
}

// step reports how far the clock has to move before this frame, and whether the
// frame can still be used.
func (n *numbering) step(seq, samples uint32) (skip uint32, ok bool) {
	gap := int32(seq - n.seq)
	switch {
	case !n.seen:
	case gap <= 0 && gap > -resync:
		return 0, false // twice, or after the one that follows it
	case gap > 1 && gap < resync:
		skip = uint32(gap-1) * n.dur
	}
	n.seen, n.seq, n.dur = true, seq, samples
	return skip, true
}

// widening makes the 16 bits that RTP counts with into the 32 of the client.
type widening struct {
	seen bool
	last uint32
}

func (w *widening) widen(seq uint16) uint32 {
	if !w.seen {
		w.seen, w.last = true, uint32(seq)
		return w.last
	}
	// The nearest number that ends in these 16 bits, before the last or after.
	n := uint32(int64(w.last) + int64(int16(seq-uint16(w.last))))
	if int32(n-w.last) > 0 {
		w.last = n
	}
	return n
}

// ---------------------------------------------------------------- media ----

func (n *line) openMedia() (*rtp.Session, error) {
	return rtp.Listen(n.ph.LocalIP(), n.lines.cfg.RTPLow, n.lines.cfg.RTPHigh)
}

func (n *line) describe(media *rtp.Session, formats []sdp.Format) []byte {
	host := n.lines.cfg.PublicHost
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if host == "" {
		host = n.ph.MediaHost()
	}
	return sdp.Offer{
		Address: host, Port: media.Port(), SessionID: uint64(media.Port()), Version: 1,
		Formats: formats, Ptime: n.lines.cfg.Audio.FrameMs,
	}.Build()
}

// choose reads what the other side can speak and where, and picks from it.
func (n *line) choose(description []byte) (remote *net.UDPAddr, chosen codec, err error) {
	s, err := sdp.Parse(description)
	if err != nil {
		return nil, chosen, errors.New("the other side cannot be understood")
	}
	stream, ok := s.Audio()
	if !ok || stream.Port <= 0 || stream.Port > 65535 {
		return nil, chosen, errors.New("the other side has no audio")
	}
	// An address and not a name, and one that may be reached: this server sends
	// whatever a client says to it.
	ip := net.ParseIP(s.ConnectionAddress(stream)).To4()
	if ip == nil || n.lines.permit(ip) != nil {
		return nil, chosen, errors.New("the other side has its audio at an address that cannot be used")
	}
	if chosen, ok = pick(stream, preferred(n.acct)); !ok {
		return nil, chosen, errors.New("the other side speaks no codec that we do")
	}
	return &net.UDPAddr{IP: ip, Port: stream.Port}, chosen, nil
}

// --------------------------------------------------------------- codecs ----

// codec is what a call is spoken in, by the numbers the two ends gave it.
type codec struct {
	name  string
	pt    uint8
	tones uint8 // for the keypad, or 0
}

var rtpNames = map[string]sdp.Format{
	audio.CodecOpus: {Payload: 111, Name: "opus", Rate: 48000, Channels: 2},
	audio.CodecPCMA: {Payload: 8, Name: "PCMA", Rate: 8000},
	audio.CodecPCMU: {Payload: 0, Name: "PCMU", Rate: 8000},
}

// preferred is what an account wants to speak. Opus goes first by default, as
// the client has nothing to convert then.
func preferred(a baresip.Account) []string {
	if len(a.Codecs) > 0 {
		return a.Codecs
	}
	return []string{audio.CodecOpus, audio.CodecPCMA, audio.CodecPCMU}
}

func pick(m sdp.Media, names []string) (codec, bool) {
	var c codec
	if f, ok := m.FindByName("telephone-event", 8000); ok {
		c.tones = uint8(f.Payload)
	}
	for _, name := range names {
		if f, ok := m.FindByName(rtpNames[name].Name, rtpNames[name].Rate); ok {
			c.name, c.pt = name, uint8(f.Payload)
			return c, true
		}
	}
	return c, false
}

func tones(pt int) sdp.Format {
	return sdp.Format{Payload: pt, Name: "telephone-event", Rate: 8000, FMTP: "0-16"}
}

func offerFormats(names []string, bitrate int) []sdp.Format {
	var out []sdp.Format
	for _, name := range names {
		f := rtpNames[name]
		if name == audio.CodecOpus {
			f.FMTP = "useinbandfec=1;stereo=0;sprop-stereo=0"
			if bitrate > 0 {
				f.FMTP += fmt.Sprintf(";maxaveragebitrate=%d", bitrate)
			}
		}
		out = append(out, f)
	}
	return append(out, tones(101))
}

// answerFormats is the one that was picked, under the other side's number.
func answerFormats(c codec) []sdp.Format {
	f := rtpNames[c.name]
	f.Payload = int(c.pt)
	if c.name == audio.CodecOpus {
		f.FMTP = "useinbandfec=1;stereo=0;sprop-stereo=0"
	}
	out := []sdp.Format{f}
	if c.tones != 0 {
		out = append(out, tones(int(c.tones)))
	}
	return out
}

// Package sdp reads session descriptions (RFC 4566) and rewrites them so that
// a call can only be Opus.
//
// It is deliberately a line editor rather than a model. A description that
// goes through here comes out with the lines it arrived with, in the order it
// had them, minus the formats that are not on offer any more: a proxy that
// rebuilds a body from a parse tree throws away everything it did not think to
// model, and what it throws away is usually the thing the call needed.
package sdp

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// ErrNoAudio reports a description with no audio stream in it at all.
var ErrNoAudio = errors.New("sdp: no audio stream")

// ErrNoOpus reports a description whose audio stream does not offer Opus, and
// so cannot be carried by a server that insists on it.
var ErrNoOpus = errors.New("sdp: no opus in the audio stream")

// Media is what the audio stream of a description came to, for the log and for
// deciding whether the call can happen.
type Media struct {
	Address   string // the c= that applies to this stream
	Port      int
	OpusPT    int
	DTMFPT    int // 0 when the far end offered no telephone-event
	Direction string
	Offered   []string // the format names that arrived, for a refusal that explains itself
}

// Options are the terms Opus is offered on.
//
// The pair of them is one decision, not two. Narrowband speech means a sample
// rate of 8000 and a bitrate somewhere around 6000 to 16000, and asking for
// one without the other gets neither: a narrow call at 32 kbit/s is spending
// bits it cannot use, and a 12 kbit/s call with no rate named is one the
// encoder is free to make wideband and thin instead of narrow and clean.
type Options struct {
	// PlaybackRate caps the sample rate either end may use, in hertz. 8000 is
	// narrowband, which is what a telephone call has always been.
	PlaybackRate int
	// Bitrate is maxaveragebitrate, in bits per second.
	Bitrate int
	// FEC asks for the in-band forward error correction of RFC 6716, which is
	// what makes Opus survive a lost packet without a gap.
	FEC bool
}

// FMTP is the format parameter line these options come to, in the spelling of
// RFC 7587 section 7.
//
// Both directions are named on purpose. maxplaybackrate is what this end will
// accept, and sprop-maxcapturerate is what it promises to send; a description
// carrying only the first asks the far end to narrow while leaving this end
// free to shout, and the call is then narrowband in one direction only.
func (o Options) FMTP() string {
	var parts []string
	if o.FEC {
		parts = append(parts, "useinbandfec=1")
	}
	if o.PlaybackRate > 0 {
		parts = append(parts,
			"maxplaybackrate="+strconv.Itoa(o.PlaybackRate),
			"sprop-maxcapturerate="+strconv.Itoa(o.PlaybackRate))
	}
	if o.Bitrate > 0 {
		parts = append(parts, "maxaveragebitrate="+strconv.Itoa(o.Bitrate))
	}
	// One channel each way. The rtpmap has to say two for Opus whatever the
	// truth is, so this is the only place a mono call can actually be asked
	// for.
	parts = append(parts, "stereo=0", "sprop-stereo=0")
	return strings.Join(parts, ";")
}

// Restrict rewrites a description so its audio stream offers Opus, and
// telephone-event where that was offered too, and nothing else.
//
// Doing it to the offer is what stops the two telephones settling on G.711
// between themselves; doing it to the answer as well is what stops one of them
// answering with a format the other was never shown.
func Restrict(body []byte, o Options) ([]byte, Media, error) {
	lines := splitLines(body)
	audio, err := findAudio(lines)
	if err != nil {
		return nil, Media{}, err
	}
	m := audio.media
	if m.OpusPT == 0 {
		return nil, m, fmt.Errorf("%w: it offered %s", ErrNoOpus, strings.Join(m.Offered, ", "))
	}

	keep := map[int]bool{m.OpusPT: true}
	if m.DTMFPT != 0 {
		keep[m.DTMFPT] = true
	}
	fmtpLine := "a=fmtp:" + strconv.Itoa(m.OpusPT) + " " + o.FMTP()

	out := make([]string, 0, len(lines))
	writtenFMTP := false
	for i, line := range lines {
		switch {
		case i == audio.start:
			out = append(out, mediaLine(line, m))

		case i > audio.start && i < audio.end:
			pt, kind, ok := payloadAttribute(line)
			if !ok {
				out = append(out, line)
				continue
			}
			if !keep[pt] {
				continue // a format that is not on offer any more
			}
			if pt == m.OpusPT && kind == "fmtp" {
				out = append(out, fmtpLine)
				writtenFMTP = true
				continue
			}
			out = append(out, line)
			if pt == m.OpusPT && kind == "rtpmap" && !hasFMTP(lines[audio.start:audio.end], m.OpusPT) {
				// The far end named Opus without saying anything about how it
				// wants it. The terms still have to be stated, or there is
				// nothing anywhere asking for eight kilohertz.
				out = append(out, fmtpLine)
				writtenFMTP = true
			}

		case isDeclinableMedia(lines, i, audio.start):
			// Any other stream is refused the way RFC 3264 says: the m= line
			// stays, with a port of zero, so the far end can see which of its
			// offers was turned down.
			out = append(out, zeroPort(line))

		default:
			out = append(out, line)
		}
	}
	if !writtenFMTP {
		return nil, m, fmt.Errorf("%w: opus was named but has no rtpmap", ErrNoOpus)
	}
	return []byte(strings.Join(out, "\r\n") + "\r\n"), m, nil
}

// section is where the audio stream sits in the lines, and what it says.
type section struct {
	start, end int // [start, end): the m= line and the lines under it
	media      Media
}

func findAudio(lines []string) (section, error) {
	sessionAddress, sessionDirection := "", ""
	first := -1
	for i, line := range lines {
		if strings.HasPrefix(line, "m=") {
			first = i
			break
		}
		if a, ok := connectionAddress(line); ok {
			sessionAddress = a
		}
		if d, ok := direction(line); ok {
			sessionDirection = d
		}
	}
	if first < 0 {
		return section{}, ErrNoAudio
	}
	for i := first; i < len(lines); i++ {
		if !strings.HasPrefix(lines[i], "m=") {
			continue
		}
		end := len(lines)
		for j := i + 1; j < len(lines); j++ {
			if strings.HasPrefix(lines[j], "m=") {
				end = j
				break
			}
		}
		s, ok := readMedia(lines[i], lines[i+1:end])
		if !ok {
			i = end - 1
			continue
		}
		if s.Address == "" {
			s.Address = sessionAddress
		}
		if s.Direction == "" {
			s.Direction = sessionDirection
		}
		if s.Direction == "" {
			s.Direction = "sendrecv" // what it means when nobody said
		}
		return section{start: i, end: end, media: s}, nil
	}
	return section{}, ErrNoAudio
}

// readMedia takes apart one m= line and the attributes underneath it. It
// reports false for a stream that is not audio, or one already declined.
func readMedia(head string, body []string) (Media, bool) {
	fields := strings.Fields(strings.TrimPrefix(head, "m="))
	if len(fields) < 4 || fields[0] != "audio" {
		return Media{}, false
	}
	port, err := strconv.Atoi(strings.SplitN(fields[1], "/", 2)[0])
	if err != nil || port == 0 {
		return Media{}, false
	}
	m := Media{Port: port}
	var payloads []int
	for _, f := range fields[3:] {
		if pt, err := strconv.Atoi(f); err == nil {
			payloads = append(payloads, pt)
		}
	}
	names := map[int]string{}
	for _, line := range body {
		if a, ok := connectionAddress(line); ok {
			m.Address = a
		}
		if d, ok := direction(line); ok {
			m.Direction = d
		}
		pt, kind, ok := payloadAttribute(line)
		if !ok || kind != "rtpmap" {
			continue
		}
		name, rate := rtpmap(line)
		names[pt] = name
		// Opus is always clocked at 48000 on the wire, whatever bandwidth it
		// actually uses. A description that says opus/8000 is describing
		// something else, and taking it for Opus would negotiate a call that
		// cannot be decoded.
		if strings.EqualFold(name, "opus") && rate == 48000 && m.OpusPT == 0 {
			m.OpusPT = pt
		}
		if strings.EqualFold(name, "telephone-event") && rate == 8000 && m.DTMFPT == 0 {
			m.DTMFPT = pt
		}
	}
	for _, pt := range payloads {
		if name, ok := names[pt]; ok {
			m.Offered = append(m.Offered, name)
			continue
		}
		if name, ok := staticNames[pt]; ok {
			m.Offered = append(m.Offered, name)
			continue
		}
		m.Offered = append(m.Offered, strconv.Itoa(pt))
	}
	// A payload that was in the m= line but has no rtpmap of its own is not
	// Opus: Opus has no static assignment and never can have one.
	if m.OpusPT != 0 && !contains(payloads, m.OpusPT) {
		m.OpusPT = 0
	}
	if m.DTMFPT != 0 && !contains(payloads, m.DTMFPT) {
		m.DTMFPT = 0
	}
	return m, true
}

// staticNames are the assignments RFC 3551 fixed, which a description may
// leave out of its rtpmap lines and usually does.
var staticNames = map[int]string{
	0: "PCMU", 3: "GSM", 4: "G723", 8: "PCMA", 9: "G722", 13: "CN", 18: "G729",
}

func contains(xs []int, x int) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// mediaLine rewrites the m= line to name only what survived.
func mediaLine(line string, m Media) string {
	fields := strings.Fields(strings.TrimPrefix(line, "m="))
	head := strings.Join(fields[:3], " ")
	out := "m=" + head + " " + strconv.Itoa(m.OpusPT)
	if m.DTMFPT != 0 {
		out += " " + strconv.Itoa(m.DTMFPT)
	}
	return out
}

func zeroPort(line string) string {
	fields := strings.Fields(strings.TrimPrefix(line, "m="))
	if len(fields) < 2 {
		return line
	}
	fields[1] = "0"
	return "m=" + strings.Join(fields, " ")
}

// isDeclinableMedia reports an m= line for some stream other than the audio
// one that was accepted.
func isDeclinableMedia(lines []string, i, audioStart int) bool {
	return i != audioStart && strings.HasPrefix(lines[i], "m=")
}

// payloadAttribute reads the attributes that belong to one format, which are
// the ones that have to go when the format does.
func payloadAttribute(line string) (pt int, kind string, ok bool) {
	if !strings.HasPrefix(line, "a=") {
		return 0, "", false
	}
	name, rest, found := strings.Cut(line[2:], ":")
	if !found {
		return 0, "", false
	}
	switch name {
	case "rtpmap", "fmtp", "rtcp-fb":
	default:
		return 0, "", false
	}
	ptText, _, _ := strings.Cut(rest, " ")
	pt, err := strconv.Atoi(strings.TrimSpace(ptText))
	if err != nil {
		return 0, "", false
	}
	return pt, name, true
}

func hasFMTP(lines []string, pt int) bool {
	for _, line := range lines {
		if p, kind, ok := payloadAttribute(line); ok && kind == "fmtp" && p == pt {
			return true
		}
	}
	return false
}

// rtpmap reads the name and clock rate off an "a=rtpmap:111 opus/48000/2".
func rtpmap(line string) (string, int) {
	_, rest, _ := strings.Cut(line[2:], ":")
	_, spec, ok := strings.Cut(rest, " ")
	if !ok {
		return "", 0
	}
	parts := strings.Split(strings.TrimSpace(spec), "/")
	rate := 0
	if len(parts) > 1 {
		rate, _ = strconv.Atoi(parts[1])
	}
	return parts[0], rate
}

func connectionAddress(line string) (string, bool) {
	if !strings.HasPrefix(line, "c=") {
		return "", false
	}
	fields := strings.Fields(line[2:])
	if len(fields) < 3 {
		return "", false
	}
	addr, _, _ := strings.Cut(fields[2], "/") // a multicast ttl, which no phone sends
	return addr, true
}

func direction(line string) (string, bool) {
	switch strings.TrimSpace(line) {
	case "a=sendrecv", "a=sendonly", "a=recvonly", "a=inactive":
		return line[2:], true
	}
	return "", false
}

// splitLines takes a body apart, tolerating the bare newlines that hand
// written descriptions have and dropping the empty line at the end.
func splitLines(body []byte) []string {
	raw := strings.Split(strings.ReplaceAll(string(body), "\r\n", "\n"), "\n")
	out := make([]string, 0, len(raw))
	for _, line := range raw {
		line = strings.TrimRight(line, "\r ")
		if line == "" {
			continue
		}
		out = append(out, line)
	}
	return out
}

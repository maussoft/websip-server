// Package sdp reads and writes the session descriptions a SIP call carries
// (RFC 4566), limited to what one audio stream needs: where to send the RTP,
// which payload types are on offer, and which way the audio may flow.
//
// It is a parser, not a negotiator. Choosing between the formats on offer is
// the caller's business, because only the caller knows what it can carry.
package sdp

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// ErrMalformed reports a description that does not parse.
var ErrMalformed = errors.New("sdp: malformed description")

// Format is one entry from an a=rtpmap line.
type Format struct {
	Payload  int
	Name     string // "opus", "PCMU", "telephone-event"
	Rate     int
	Channels int // 0 when the rtpmap omitted it, which means one
	FMTP     string
}

// Media is one m= line and the attributes that belong to it.
type Media struct {
	Type      string // "audio"; anything else is declined
	Port      int
	Proto     string // "RTP/AVP"
	Payloads  []int  // in the order offered, which is preference order
	Formats   map[int]Format
	Ptime     int
	Direction string // sendrecv, sendonly, recvonly or inactive
	Address   string // media level c=, empty when only the session has one
}

// Session is a whole description.
type Session struct {
	Address string // session level c=
	Media   []Media
}

// staticPayloads are the assignments RFC 3551 fixed, which a description is
// allowed to leave out of its rtpmap lines and often does.
var staticPayloads = map[int]Format{
	0:  {Payload: 0, Name: "PCMU", Rate: 8000, Channels: 1},
	3:  {Payload: 3, Name: "GSM", Rate: 8000, Channels: 1},
	8:  {Payload: 8, Name: "PCMA", Rate: 8000, Channels: 1},
	9:  {Payload: 9, Name: "G722", Rate: 8000, Channels: 1},
	13: {Payload: 13, Name: "CN", Rate: 8000, Channels: 1},
	18: {Payload: 18, Name: "G729", Rate: 8000, Channels: 1},
}

// Parse reads a session description.
func Parse(b []byte) (*Session, error) {
	s := &Session{}
	var m *Media
	// A session level direction applies to every stream that does not state
	// its own. It is recorded rather than applied as it is read, because RFC
	// 4566 puts session level attributes before the first m= line: at the
	// moment one is seen there is not yet a stream to apply it to.
	sessionDir := ""
	for _, line := range strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if len(line) < 2 || line[1] != '=' {
			continue
		}
		kind, value := line[0], line[2:]
		switch kind {
		case 'c':
			// "IN IP4 203.0.113.7"
			fields := strings.Fields(value)
			if len(fields) < 3 {
				continue
			}
			// A multicast address carries a TTL after a slash; a phone never
			// uses one, but reading past it costs nothing.
			addr, _, _ := strings.Cut(fields[2], "/")
			if m != nil {
				m.Address = addr
			} else {
				s.Address = addr
			}
		case 'm':
			s.Media = append(s.Media, Media{})
			m = &s.Media[len(s.Media)-1]
			if err := parseMedia(m, value); err != nil {
				return nil, err
			}
		case 'a':
			if m == nil {
				// Session level attributes: only the direction matters here.
				if d, ok := direction(value); ok {
					sessionDir = d
				}
				continue
			}
			parseAttribute(m, value)
		}
	}
	if len(s.Media) == 0 {
		return nil, fmt.Errorf("%w: no media", ErrMalformed)
	}
	// Fill in what the static assignments already imply.
	for i := range s.Media {
		for _, pt := range s.Media[i].Payloads {
			if _, ok := s.Media[i].Formats[pt]; ok {
				continue
			}
			if f, ok := staticPayloads[pt]; ok {
				s.Media[i].Formats[pt] = f
			}
		}
		if s.Media[i].Direction == "" {
			s.Media[i].Direction = sessionDir
		}
		if s.Media[i].Direction == "" {
			// The default when nobody said: both ways.
			s.Media[i].Direction = "sendrecv"
		}
	}
	return s, nil
}

func parseMedia(m *Media, value string) error {
	fields := strings.Fields(value)
	if len(fields) < 4 {
		return fmt.Errorf("%w: short m= line %q", ErrMalformed, value)
	}
	port, err := strconv.Atoi(strings.SplitN(fields[1], "/", 2)[0])
	if err != nil {
		return fmt.Errorf("%w: bad port %q", ErrMalformed, fields[1])
	}
	m.Type, m.Port, m.Proto = fields[0], port, fields[2]
	m.Formats = map[int]Format{}
	for _, f := range fields[3:] {
		if pt, err := strconv.Atoi(f); err == nil {
			m.Payloads = append(m.Payloads, pt)
		}
	}
	return nil
}

func direction(value string) (string, bool) {
	switch value {
	case "sendrecv", "sendonly", "recvonly", "inactive":
		return value, true
	}
	return "", false
}

func parseAttribute(m *Media, value string) {
	if d, ok := direction(value); ok {
		m.Direction = d
		return
	}
	name, rest, ok := strings.Cut(value, ":")
	if !ok {
		return
	}
	switch name {
	case "rtpmap":
		// "111 opus/48000/2"
		ptText, spec, ok := strings.Cut(rest, " ")
		if !ok {
			return
		}
		pt, err := strconv.Atoi(ptText)
		if err != nil {
			return
		}
		parts := strings.Split(spec, "/")
		f := Format{Payload: pt, Name: parts[0]}
		if len(parts) > 1 {
			f.Rate, _ = strconv.Atoi(parts[1])
		}
		if len(parts) > 2 {
			f.Channels, _ = strconv.Atoi(parts[2])
		}
		if existing, ok := m.Formats[pt]; ok {
			f.FMTP = existing.FMTP
		}
		m.Formats[pt] = f
	case "fmtp":
		ptText, params, ok := strings.Cut(rest, " ")
		if !ok {
			return
		}
		pt, err := strconv.Atoi(ptText)
		if err != nil {
			return
		}
		f := m.Formats[pt]
		f.Payload, f.FMTP = pt, params
		m.Formats[pt] = f
	case "ptime":
		m.Ptime, _ = strconv.Atoi(rest)
	}
}

// Audio returns the first audio stream, which is the only one a phone offers
// or answers.
func (s *Session) Audio() (Media, bool) {
	for _, m := range s.Media {
		if m.Type == "audio" {
			return m, true
		}
	}
	return Media{}, false
}

// ConnectionAddress is where RTP for this stream should be sent: the media
// level address when there is one, otherwise the session level one.
func (s *Session) ConnectionAddress(m Media) string {
	if m.Address != "" {
		return m.Address
	}
	return s.Address
}

// Format looks up a payload type in the stream.
func (m Media) Format(pt int) (Format, bool) {
	f, ok := m.Formats[pt]
	return f, ok
}

// FindByName returns the first offered payload type whose rtpmap name matches,
// keeping the offer's own preference order.
func (m Media) FindByName(name string, rate int) (Format, bool) {
	for _, pt := range m.Payloads {
		f, ok := m.Formats[pt]
		if !ok {
			continue
		}
		if strings.EqualFold(f.Name, name) && (rate == 0 || f.Rate == rate) {
			return f, true
		}
	}
	return Format{}, false
}

// Receives reports whether the far end is willing to listen, which is false
// while a call is on hold.
func (m Media) Receives() bool { return m.Direction == "sendrecv" || m.Direction == "recvonly" }

// Sends reports whether the far end intends to send us anything.
func (m Media) Sends() bool { return m.Direction == "sendrecv" || m.Direction == "sendonly" }

// Offer describes the audio stream we want to build.
type Offer struct {
	Address   string // where we want the RTP sent, an IPv4 literal
	Port      int
	SessionID uint64
	Version   uint64
	Formats   []Format // in preference order
	Ptime     int
	Direction string // empty means sendrecv
}

// Build writes a session description. It stays deliberately plain: one audio
// stream, no bundling, no ICE, no encryption, which is what a desk phone on a
// LAN sends and what every PBX accepts.
func (o Offer) Build() []byte {
	dir := o.Direction
	if dir == "" {
		dir = "sendrecv"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "v=0\r\n")
	fmt.Fprintf(&b, "o=- %d %d IN IP4 %s\r\n", o.SessionID, o.Version, o.Address)
	fmt.Fprintf(&b, "s=-\r\n")
	fmt.Fprintf(&b, "c=IN IP4 %s\r\n", o.Address)
	fmt.Fprintf(&b, "t=0 0\r\n")

	fmt.Fprintf(&b, "m=audio %d RTP/AVP", o.Port)
	for _, f := range o.Formats {
		fmt.Fprintf(&b, " %d", f.Payload)
	}
	b.WriteString("\r\n")

	for _, f := range o.Formats {
		channels := ""
		if f.Channels > 0 {
			channels = "/" + strconv.Itoa(f.Channels)
		}
		fmt.Fprintf(&b, "a=rtpmap:%d %s/%d%s\r\n", f.Payload, f.Name, f.Rate, channels)
		if f.FMTP != "" {
			fmt.Fprintf(&b, "a=fmtp:%d %s\r\n", f.Payload, f.FMTP)
		}
	}
	if o.Ptime > 0 {
		fmt.Fprintf(&b, "a=ptime:%d\r\n", o.Ptime)
	}
	fmt.Fprintf(&b, "a=%s\r\n", dir)
	return []byte(b.String())
}

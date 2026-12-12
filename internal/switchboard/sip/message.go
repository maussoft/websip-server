// Package sip reads and writes the messages of RFC 3261, and carries them over
// UDP and TCP. It is the vocabulary a registrar and a proxy need, and nothing
// more: there is no user agent in here, because this program never places a
// call of its own. It answers registrations and it passes other people's calls
// along.
package sip

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// ErrMalformed reports a message, URI or header that does not parse.
var ErrMalformed = errors.New("sip: malformed")

// ---------------------------------------------------------------- headers ---

// Field is one header line. A message keeps them in a slice rather than a map
// because Via, Route and Record-Route are stacks: their order is their
// meaning, and a map would lose it.
type Field struct {
	Name  string
	Value string
}

// Headers is the header section of a message.
type Headers []Field

// canonical spells a header the way the RFC does, and expands the compact
// forms of section 20, which are legal on the wire and unreadable in a log.
var canonical = map[string]string{
	"call-id": "Call-ID", "i": "Call-ID",
	"contact": "Contact", "m": "Contact",
	"content-encoding": "Content-Encoding", "e": "Content-Encoding",
	"content-length": "Content-Length", "l": "Content-Length",
	"content-type": "Content-Type", "c": "Content-Type",
	"from": "From", "f": "From",
	"subject": "Subject", "s": "Subject",
	"supported": "Supported", "k": "Supported",
	"to": "To", "t": "To",
	"via": "Via", "v": "Via",
	"cseq": "CSeq", "max-forwards": "Max-Forwards",
	"route": "Route", "record-route": "Record-Route",
	"expires": "Expires", "user-agent": "User-Agent",
	"www-authenticate": "WWW-Authenticate", "authorization": "Authorization",
	"proxy-authenticate": "Proxy-Authenticate", "proxy-authorization": "Proxy-Authorization",
	"allow": "Allow", "require": "Require", "server": "Server",
	"session-expires": "Session-Expires", "x": "Session-Expires", "min-se": "Min-SE",
	"reason": "Reason", "min-expires": "Min-Expires", "retry-after": "Retry-After",
	"refer-to": "Refer-To", "referred-by": "Referred-By", "replaces": "Replaces",
	"rack": "RAck", "rseq": "RSeq", "p-asserted-identity": "P-Asserted-Identity",
	"date": "Date", "warning": "Warning", "unsupported": "Unsupported",
	"accept": "Accept", "diversion": "Diversion",
}

// CanonicalName spells one header name.
func CanonicalName(name string) string {
	name = strings.TrimSpace(name)
	if c, ok := canonical[strings.ToLower(name)]; ok {
		return c
	}
	// An extension header keeps whatever spelling it arrived with.
	return name
}

// stacked are the headers whose comma separated form has to be split apart,
// because each entry is an element of a stack or a list in its own right.
var stacked = map[string]bool{
	"Via": true, "Route": true, "Record-Route": true, "Contact": true,
}

// Get returns the first value of a header, or "".
func (h Headers) Get(name string) string {
	name = CanonicalName(name)
	for _, f := range h {
		if f.Name == name {
			return f.Value
		}
	}
	return ""
}

// Values returns every value of a header, in the order they arrived, which for
// Via and Record-Route is the order that gives them their meaning.
func (h Headers) Values(name string) []string {
	name = CanonicalName(name)
	var out []string
	for _, f := range h {
		if f.Name == name {
			out = append(out, f.Value)
		}
	}
	return out
}

// Add appends a value, keeping any already there.
func (h *Headers) Add(name, value string) {
	*h = append(*h, Field{CanonicalName(name), value})
}

// Prepend puts a value in front of every other header, which is where a Via or
// a Route being pushed onto its stack belongs.
func (h *Headers) Prepend(name, value string) {
	*h = append(Headers{{CanonicalName(name), value}}, *h...)
}

// Set replaces every value of a header with one, in place where there already
// was one so that the header keeps its position.
func (h *Headers) Set(name, value string) {
	name = CanonicalName(name)
	out := (*h)[:0]
	done := false
	for _, f := range *h {
		if f.Name != name {
			out = append(out, f)
			continue
		}
		if !done {
			out = append(out, Field{name, value})
			done = true
		}
	}
	if !done {
		out = append(out, Field{name, value})
	}
	*h = out
}

// SetFirst replaces only the first value of a header and leaves the rest
// alone. Set would flatten a stack: rewriting the top Via to add a received
// parameter must not throw away the Vias underneath it, which are the way back
// for every response.
func (h *Headers) SetFirst(name, value string) {
	name = CanonicalName(name)
	for i, f := range *h {
		if f.Name == name {
			(*h)[i].Value = value
			return
		}
	}
	*h = append(*h, Field{name, value})
}

// Del removes every value of a header.
func (h *Headers) Del(name string) {
	name = CanonicalName(name)
	out := (*h)[:0]
	for _, f := range *h {
		if f.Name != name {
			out = append(out, f)
		}
	}
	*h = out
}

// DelFirst removes the first value of a header and reports what it was, which
// is how a proxy pops its own Via or its own Route off the top of the stack.
func (h *Headers) DelFirst(name string) (string, bool) {
	name = CanonicalName(name)
	for i, f := range *h {
		if f.Name == name {
			*h = append((*h)[:i:i], (*h)[i+1:]...)
			return f.Value, true
		}
	}
	return "", false
}

// ---------------------------------------------------------------- message ---

// Message is a request or a response.
type Message struct {
	// Request
	Method string
	URI    URI

	// Response
	Status int
	Reason string

	Header Headers
	Body   []byte
}

// IsResponse reports which of the two this is.
func (m *Message) IsResponse() bool { return m.Status != 0 }

// CSeq reads the sequence number and method out of the CSeq header.
func (m *Message) CSeq() (int, string) {
	fields := strings.Fields(m.Header.Get("CSeq"))
	if len(fields) < 2 {
		return 0, ""
	}
	n, _ := strconv.Atoi(fields[0])
	return n, strings.ToUpper(fields[1])
}

// CallID is the call this message belongs to.
func (m *Message) CallID() string { return m.Header.Get("Call-ID") }

// From and To read the two ends, parsed.
func (m *Message) From() NameAddr { n, _ := ParseNameAddr(m.Header.Get("From")); return n }
func (m *Message) To() NameAddr   { n, _ := ParseNameAddr(m.Header.Get("To")); return n }

// TopVia is the branch this message came in on.
func (m *Message) TopVia() (Via, bool) {
	vs := m.Header.Values("Via")
	if len(vs) == 0 {
		return Via{}, false
	}
	v, err := ParseVia(vs[0])
	if err != nil {
		return Via{}, false
	}
	return v, true
}

// Clone copies a message deeply enough that the copy can be rewritten without
// disturbing the original, which matters when one arriving request is
// forwarded and also logged.
func (m *Message) Clone() *Message {
	c := *m
	c.Header = make(Headers, len(m.Header))
	copy(c.Header, m.Header)
	c.URI = m.URI.clone()
	if m.Body != nil {
		c.Body = make([]byte, len(m.Body))
		copy(c.Body, m.Body)
	}
	return &c
}

// SetBody replaces the body and the two headers that describe it.
func (m *Message) SetBody(contentType string, body []byte) {
	m.Body = body
	if len(body) == 0 {
		m.Header.Del("Content-Type")
	} else {
		m.Header.Set("Content-Type", contentType)
	}
	m.Header.Set("Content-Length", strconv.Itoa(len(body)))
}

// Encode writes the message the way it goes on the wire. Content-Length is
// always recomputed: a proxy that rewrites a body and forgets the length turns
// the next message on a TCP connection into gibberish.
func (m *Message) Encode() []byte {
	var b strings.Builder
	if m.IsResponse() {
		reason := m.Reason
		if reason == "" {
			reason = ReasonPhrase(m.Status)
		}
		fmt.Fprintf(&b, "SIP/2.0 %d %s\r\n", m.Status, reason)
	} else {
		fmt.Fprintf(&b, "%s %s SIP/2.0\r\n", m.Method, m.URI.String())
	}
	for _, f := range m.Header {
		if f.Name == "Content-Length" {
			continue
		}
		b.WriteString(f.Name)
		b.WriteString(": ")
		b.WriteString(f.Value)
		b.WriteString("\r\n")
	}
	fmt.Fprintf(&b, "Content-Length: %d\r\n\r\n", len(m.Body))
	return append([]byte(b.String()), m.Body...)
}

func (m *Message) String() string {
	if m.IsResponse() {
		return fmt.Sprintf("%d %s", m.Status, m.Reason)
	}
	return m.Method + " " + m.URI.String()
}

// Parse reads a whole message: the head, and exactly the body its
// Content-Length claims.
func Parse(b []byte) (*Message, error) {
	head, body, err := splitMessage(b)
	if err != nil {
		return nil, err
	}
	m, err := parseHead(head)
	if err != nil {
		return nil, err
	}
	m.Body = body
	return m, nil
}

// splitMessage separates head from body, trusting Content-Length where there
// is one. A datagram whose length header lies is taken at the length of what
// actually arrived rather than refused: the alternative is dropping a call for
// a header nothing downstream reads.
func splitMessage(b []byte) (head string, body []byte, err error) {
	text := string(b)
	i := strings.Index(text, "\r\n\r\n")
	skip := 4
	if i < 0 {
		// Nothing well behaved sends bare newlines, but a hand written test
		// tool does, and refusing one only makes it harder to debug.
		i = strings.Index(text, "\n\n")
		skip = 2
		if i < 0 {
			return "", nil, fmt.Errorf("%w: no header terminator", ErrMalformed)
		}
	}
	head = text[:i]
	rest := b[i+skip:]
	return head, rest, nil
}

func parseHead(head string) (*Message, error) {
	lines := unfold(head)
	if len(lines) == 0 {
		return nil, fmt.Errorf("%w: empty message", ErrMalformed)
	}
	m := &Message{}
	start := lines[0]
	if strings.HasPrefix(start, "SIP/") {
		fields := strings.SplitN(start, " ", 3)
		if len(fields) < 2 {
			return nil, fmt.Errorf("%w: status line %q", ErrMalformed, start)
		}
		status, err := strconv.Atoi(fields[1])
		if err != nil || status < 100 || status > 699 {
			return nil, fmt.Errorf("%w: status code %q", ErrMalformed, fields[1])
		}
		m.Status = status
		if len(fields) == 3 {
			m.Reason = fields[2]
		}
	} else {
		fields := strings.Fields(start)
		if len(fields) != 3 || !strings.HasPrefix(fields[2], "SIP/") {
			return nil, fmt.Errorf("%w: request line %q", ErrMalformed, start)
		}
		uri, err := ParseURI(fields[1])
		if err != nil {
			return nil, fmt.Errorf("%w: request uri %q", ErrMalformed, fields[1])
		}
		m.Method, m.URI = strings.ToUpper(fields[0]), uri
	}
	for _, line := range lines[1:] {
		name, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		name = CanonicalName(name)
		value = strings.TrimSpace(value)
		if stacked[name] {
			for _, one := range SplitCommas(value) {
				m.Header.Add(name, one)
			}
			continue
		}
		m.Header.Add(name, value)
	}
	return m, nil
}

// unfold joins the continuation lines of section 7.3.1, where a header value
// carries on over a line that begins with whitespace.
func unfold(head string) []string {
	raw := strings.Split(strings.ReplaceAll(head, "\r\n", "\n"), "\n")
	var out []string
	for _, line := range raw {
		if line == "" {
			continue
		}
		if (line[0] == ' ' || line[0] == '\t') && len(out) > 0 {
			out[len(out)-1] += " " + strings.TrimSpace(line)
			continue
		}
		out = append(out, strings.TrimRight(line, " \t"))
	}
	return out
}

// SplitCommas divides a header value at the commas that separate its entries,
// leaving alone the ones inside a quoted display name or a URI's angle
// brackets. "Via: a, b" is two Vias; `From: "Smith, J" <sip:j@x>` is one
// address with a comma in its name, and telling them apart is the whole job.
func SplitCommas(v string) []string {
	var out []string
	depth, quoted, escaped, start := 0, false, false, 0
	for i := 0; i < len(v); i++ {
		switch c := v[i]; {
		case escaped:
			escaped = false
		case quoted && c == '\\':
			escaped = true
		case c == '"':
			quoted = !quoted
		case quoted:
		case c == '<':
			depth++
		case c == '>':
			if depth > 0 {
				depth--
			}
		case c == ',' && depth == 0:
			out = append(out, strings.TrimSpace(v[start:i]))
			start = i + 1
		}
	}
	if s := strings.TrimSpace(v[start:]); s != "" || len(out) == 0 {
		out = append(out, s)
	}
	return out
}

// ------------------------------------------------------------- responding ---

var reasons = map[int]string{
	100: "Trying", 180: "Ringing", 181: "Call Is Being Forwarded",
	182: "Queued", 183: "Session Progress", 200: "OK", 202: "Accepted",
	301: "Moved Permanently", 302: "Moved Temporarily",
	400: "Bad Request", 401: "Unauthorized", 403: "Forbidden",
	404: "Not Found", 405: "Method Not Allowed", 407: "Proxy Authentication Required",
	408: "Request Timeout", 415: "Unsupported Media Type", 420: "Bad Extension",
	422: "Session Interval Too Small", 423: "Interval Too Brief",
	480: "Temporarily Unavailable",
	481: "Call/Transaction Does Not Exist", 483: "Too Many Hops",
	484: "Address Incomplete", 486: "Busy Here", 487: "Request Terminated",
	488: "Not Acceptable Here", 500: "Server Internal Error",
	501: "Not Implemented", 503: "Service Unavailable", 504: "Server Time-out",
	600: "Busy Everywhere", 603: "Decline", 604: "Does Not Exist Anywhere",
}

// ReasonPhrase is the text that goes next to a status code.
func ReasonPhrase(status int) string {
	if r, ok := reasons[status]; ok {
		return r
	}
	switch {
	case status < 200:
		return "Trying"
	case status < 300:
		return "OK"
	case status < 400:
		return "Redirect"
	case status < 500:
		return "Client Error"
	case status < 600:
		return "Server Error"
	}
	return "Refused"
}

// Response builds a reply to a request, carrying over the six headers that
// identify the transaction. Section 8.2.6.2 lists them, and getting one wrong
// means the reply is not recognised as belonging to anything.
func (m *Message) Response(status int, reason string) *Message {
	res := &Message{Status: status, Reason: reason}
	for _, f := range m.Header {
		switch f.Name {
		case "Via", "From", "Call-ID", "CSeq":
			res.Header.Add(f.Name, f.Value)
		case "To":
			res.Header.Add(f.Name, f.Value)
		}
	}
	// A response other than 100 needs a tag on the To, and adding one where
	// the request had none is what makes this end of the dialog identifiable.
	if status > 100 {
		to := res.Header.Get("To")
		if to != "" && !hasParam(to, "tag") {
			res.Header.Set("To", to+";tag="+Token(8))
		}
	}
	return res
}

// Cancel is the request that gives up on this INVITE before it is answered.
//
// Section 9.1 makes it a copy of the INVITE down to the Request-URI, the
// Call-ID, the From, the To, the Route set and the sequence number, because
// that is how the far end knows which of its calls is being abandoned. What it
// does not copy is the Via stack: a CANCEL carries the top Via alone, so the
// answer to it comes back to the hop that gave up rather than walking all the
// way home. It never has a body.
func (m *Message) Cancel() *Message {
	c := &Message{Method: "CANCEL", URI: m.URI.clone()}
	if via := m.Header.Get("Via"); via != "" {
		c.Header.Add("Via", via)
	}
	for _, f := range m.Header {
		switch f.Name {
		case "Route", "Max-Forwards", "From", "To", "Call-ID":
			c.Header.Add(f.Name, f.Value)
		}
	}
	if c.Header.Get("Max-Forwards") == "" {
		c.Header.Add("Max-Forwards", "70")
	}
	n, _ := m.CSeq()
	c.Header.Add("CSeq", strconv.Itoa(n)+" CANCEL")
	c.SetBody("", nil)
	return c
}

// hasParam reports whether a header value already carries a parameter.
func hasParam(v, name string) bool {
	for _, p := range strings.Split(v, ";")[1:] {
		k, _, _ := strings.Cut(p, "=")
		if strings.EqualFold(strings.TrimSpace(k), name) {
			return true
		}
	}
	return false
}

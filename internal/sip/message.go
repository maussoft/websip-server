// Package sip implements the part of RFC 3261 a telephone needs: messages,
// digest authentication, and a user agent that registers with a registrar and
// runs one call at a time over UDP.
//
// It is deliberately not a stack. There is no proxy, no forking, no TCP and no
// TLS, and no transaction layer beyond retransmitting what UDP may have lost.
// There is one account, one line, and the handful of methods a desk phone
// actually sends and receives. Everything here is standard library.
package sip

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
)

// ErrMalformed reports a message that does not parse. Every parse error wraps
// it, because the only thing a phone does with a bad datagram is drop it.
var ErrMalformed = errors.New("sip: malformed message")

// ---------------------------------------------------------------- params ---

// Param is one ";name=value" hanging off a URI, an address or a Via.
type Param struct {
	Name  string
	Value string // empty for a valueless parameter such as ";lr"
}

// Params keeps parameters in the order they arrived. A map would be less code
// and would reorder every header the phone touches, which turns a packet
// capture into a puzzle for no gain.
type Params []Param

func (ps Params) Get(name string) string {
	for _, p := range ps {
		if strings.EqualFold(p.Name, name) {
			return p.Value
		}
	}
	return ""
}

func (ps Params) Has(name string) bool {
	for _, p := range ps {
		if strings.EqualFold(p.Name, name) {
			return true
		}
	}
	return false
}

// Set replaces a parameter in place, or appends it if it is new.
func (ps *Params) Set(name, value string) {
	for i := range *ps {
		if strings.EqualFold((*ps)[i].Name, name) {
			(*ps)[i].Value = value
			return
		}
	}
	*ps = append(*ps, Param{name, value})
}

func (ps *Params) Del(name string) {
	out := (*ps)[:0]
	for _, p := range *ps {
		if !strings.EqualFold(p.Name, name) {
			out = append(out, p)
		}
	}
	*ps = out
}

func (ps Params) String() string {
	var b strings.Builder
	for _, p := range ps {
		b.WriteByte(';')
		b.WriteString(p.Name)
		if p.Value != "" {
			b.WriteByte('=')
			b.WriteString(p.Value)
		}
	}
	return b.String()
}

// parseParams reads a ";a=b;c" tail.
func parseParams(s string) Params {
	var ps Params
	for _, part := range strings.Split(s, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, value, _ := strings.Cut(part, "=")
		ps = append(ps, Param{strings.TrimSpace(name), strings.TrimSpace(value)})
	}
	return ps
}

// ------------------------------------------------------------------- uri ---

// URI is a sip:, sips: or tel: URI. The header part after "?" is parsed off
// and discarded: nothing a phone does needs it, and carrying it would mean
// carrying its escaping rules too.
type URI struct {
	Scheme string
	User   string
	Host   string
	Port   int
	Params Params
}

// ParseURI reads "sip:user@host:port;params".
func ParseURI(s string) (URI, error) {
	s = strings.TrimSpace(s)
	scheme, rest, ok := strings.Cut(s, ":")
	if !ok {
		return URI{}, fmt.Errorf("%w: uri without a scheme: %q", ErrMalformed, s)
	}
	u := URI{Scheme: strings.ToLower(scheme)}
	switch u.Scheme {
	case "sip", "sips", "tel":
	default:
		return URI{}, fmt.Errorf("%w: unsupported uri scheme %q", ErrMalformed, scheme)
	}

	if i := strings.IndexAny(rest, ";?"); i >= 0 {
		if rest[i] == ';' {
			tail := rest[i+1:]
			if j := strings.IndexByte(tail, '?'); j >= 0 {
				tail = tail[:j]
			}
			u.Params = parseParams(tail)
		}
		rest = rest[:i]
	}
	if i := strings.LastIndexByte(rest, '@'); i >= 0 {
		u.User, rest = rest[:i], rest[i+1:]
	}
	// A tel: URI has no host at all; the number sits where the user would.
	if u.Scheme == "tel" {
		u.User, u.Host = rest, ""
		return u, nil
	}

	host, port, err := splitHostPort(rest)
	if err != nil {
		return URI{}, err
	}
	u.Host, u.Port = host, port
	if u.Host == "" {
		return URI{}, fmt.Errorf("%w: uri without a host: %q", ErrMalformed, s)
	}
	return u, nil
}

// splitHostPort handles the bracketed form an IPv6 literal needs.
func splitHostPort(s string) (host string, port int, err error) {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "[") {
		end := strings.IndexByte(s, ']')
		if end < 0 {
			return "", 0, fmt.Errorf("%w: unterminated ipv6 literal %q", ErrMalformed, s)
		}
		host, s = s[:end+1], s[end+1:]
		if s == "" {
			return host, 0, nil
		}
		if s[0] != ':' {
			return "", 0, fmt.Errorf("%w: junk after ipv6 literal %q", ErrMalformed, s)
		}
		port, err = strconv.Atoi(s[1:])
		if err != nil {
			return "", 0, fmt.Errorf("%w: bad port %q", ErrMalformed, s[1:])
		}
		return host, port, nil
	}
	host, p, ok := strings.Cut(s, ":")
	if !ok {
		return host, 0, nil
	}
	port, err = strconv.Atoi(p)
	if err != nil {
		return "", 0, fmt.Errorf("%w: bad port %q", ErrMalformed, p)
	}
	return host, port, nil
}

func (u URI) String() string {
	var b strings.Builder
	b.WriteString(u.Scheme)
	b.WriteByte(':')
	if u.User != "" {
		b.WriteString(u.User)
		if u.Host != "" {
			b.WriteByte('@')
		}
	}
	b.WriteString(u.Host)
	if u.Port != 0 {
		b.WriteByte(':')
		b.WriteString(strconv.Itoa(u.Port))
	}
	b.WriteString(u.Params.String())
	return b.String()
}

// HostPort is the URI's address in the form the net package wants, filling in
// the default port for the scheme.
func (u URI) HostPort() string {
	port := u.Port
	if port == 0 {
		port = 5060
		if u.Scheme == "sips" {
			port = 5061
		}
	}
	return net.JoinHostPort(u.Host, strconv.Itoa(port))
}

// ------------------------------------------------------------------ addr ---

// Addr is a name-addr: the display name, the URI and the header parameters
// that follow it, such as the dialog tag.
type Addr struct {
	Display string
	URI     URI
	Params  Params
}

// ParseAddr reads `"Bob" <sip:bob@host>;tag=1`, `<sip:bob@host>;tag=1` and the
// bare `sip:bob@host;tag=1`. In the bare form everything after the first
// semicolon is a header parameter, which is why the angle brackets exist.
func ParseAddr(s string) (Addr, error) {
	s = strings.TrimSpace(s)
	var a Addr
	if open := strings.IndexByte(s, '<'); open >= 0 {
		close := strings.IndexByte(s[open:], '>')
		if close < 0 {
			return Addr{}, fmt.Errorf("%w: unterminated name-addr %q", ErrMalformed, s)
		}
		close += open
		a.Display = strings.Trim(strings.TrimSpace(s[:open]), `"`)
		uri, err := ParseURI(s[open+1 : close])
		if err != nil {
			return Addr{}, err
		}
		a.URI = uri
		if tail := strings.TrimSpace(s[close+1:]); strings.HasPrefix(tail, ";") {
			a.Params = parseParams(tail[1:])
		}
		return a, nil
	}
	head, tail, ok := strings.Cut(s, ";")
	uri, err := ParseURI(head)
	if err != nil {
		return Addr{}, err
	}
	a.URI = uri
	if ok {
		a.Params = parseParams(tail)
	}
	return a, nil
}

func (a Addr) String() string {
	var b strings.Builder
	if a.Display != "" {
		b.WriteByte('"')
		b.WriteString(strings.ReplaceAll(a.Display, `"`, ""))
		b.WriteString(`" `)
	}
	b.WriteByte('<')
	b.WriteString(a.URI.String())
	b.WriteByte('>')
	b.WriteString(a.Params.String())
	return b.String()
}

// Tag returns the dialog tag, which is what pairs a response with the request
// that provoked it once a dialog exists.
func (a Addr) Tag() string { return a.Params.Get("tag") }

// ------------------------------------------------------------------- via ---

// Via records a hop the request took. Only the top one matters to a phone: it
// is where the response comes back to, and the registrar writes the address it
// actually saw into it, which is how a phone behind NAT learns its own public
// address.
type Via struct {
	Transport string
	Host      string
	Port      int
	Params    Params
}

func ParseVia(s string) (Via, error) {
	s = strings.TrimSpace(s)
	proto, rest, ok := strings.Cut(s, " ")
	if !ok {
		return Via{}, fmt.Errorf("%w: via without a sent-by: %q", ErrMalformed, s)
	}
	parts := strings.Split(proto, "/")
	v := Via{Transport: "UDP"}
	if len(parts) == 3 {
		v.Transport = strings.ToUpper(parts[2])
	}
	rest = strings.TrimSpace(rest)
	sentBy := rest
	if i := strings.IndexByte(rest, ';'); i >= 0 {
		sentBy = rest[:i]
		v.Params = parseParams(rest[i+1:])
	}
	host, port, err := splitHostPort(sentBy)
	if err != nil {
		return Via{}, err
	}
	v.Host, v.Port = host, port
	return v, nil
}

func (v Via) String() string {
	var b strings.Builder
	b.WriteString("SIP/2.0/")
	b.WriteString(v.Transport)
	b.WriteByte(' ')
	b.WriteString(v.Host)
	if v.Port != 0 {
		b.WriteByte(':')
		b.WriteString(strconv.Itoa(v.Port))
	}
	b.WriteString(v.Params.String())
	return b.String()
}

// Branch identifies the transaction. RFC 3261 requires the magic cookie.
func (v Via) Branch() string { return v.Params.Get("branch") }

// --------------------------------------------------------------- headers ---

// Field is one header line. Headers are kept as an ordered slice rather than a
// map because Via and Record-Route are stacks: their order is their meaning.
type Field struct {
	Name  string
	Value string
}

type Header []Field

func (h Header) Get(name string) string {
	for _, f := range h {
		if strings.EqualFold(f.Name, name) {
			return f.Value
		}
	}
	return ""
}

func (h Header) Values(name string) []string {
	var out []string
	for _, f := range h {
		if strings.EqualFold(f.Name, name) {
			out = append(out, f.Value)
		}
	}
	return out
}

// Set replaces the first occurrence in place and drops any others, so a header
// keeps the position it had.
func (h *Header) Set(name, value string) {
	seen := false
	out := (*h)[:0]
	for _, f := range *h {
		if strings.EqualFold(f.Name, name) {
			if seen {
				continue
			}
			seen = true
			out = append(out, Field{canonical(name), value})
			continue
		}
		out = append(out, f)
	}
	*h = out
	if !seen {
		*h = append(*h, Field{canonical(name), value})
	}
}

func (h *Header) Add(name, value string) {
	*h = append(*h, Field{canonical(name), value})
}

// Prepend puts a header at the front, which is where a new Via goes.
func (h *Header) Prepend(name, value string) {
	*h = append(Header{{canonical(name), value}}, *h...)
}

func (h *Header) Del(name string) {
	out := (*h)[:0]
	for _, f := range *h {
		if !strings.EqualFold(f.Name, name) {
			out = append(out, f)
		}
	}
	*h = out
}

// compactForms are the single letter header names RFC 3261 allows, which small
// devices and some proxies use to keep a datagram inside one packet.
var compactForms = map[string]string{
	"i": "Call-ID",
	"m": "Contact",
	"e": "Content-Encoding",
	"l": "Content-Length",
	"c": "Content-Type",
	"f": "From",
	"s": "Subject",
	"k": "Supported",
	"t": "To",
	"v": "Via",
	"o": "Event",
	"u": "Allow-Events",
	"r": "Refer-To",
	"b": "Referred-By",
	"x": "Session-Expires",
}

// oddSpellings are the header names whose usual capitalisation is not simply
// each word capitalised.
var oddSpellings = map[string]string{
	"call-id":             "Call-ID",
	"cseq":                "CSeq",
	"www-authenticate":    "WWW-Authenticate",
	"mime-version":        "MIME-Version",
	"min-se":              "Min-SE",
	"rack":                "RAck",
	"rseq":                "RSeq",
	"sip-etag":            "SIP-ETag",
	"sip-if-match":        "SIP-If-Match",
	"p-asserted-identity": "P-Asserted-Identity",
}

// canonical normalises a header name so lookups are simple comparisons. SIP
// header names are case insensitive, so this is cosmetic on the wire and load
// bearing only in the code.
func canonical(name string) string {
	name = strings.TrimSpace(name)
	lower := strings.ToLower(name)
	if len(lower) == 1 {
		if long, ok := compactForms[lower]; ok {
			return long
		}
	}
	if s, ok := oddSpellings[lower]; ok {
		return s
	}
	parts := strings.Split(lower, "-")
	for i, p := range parts {
		if p == "" {
			continue
		}
		parts[i] = strings.ToUpper(p[:1]) + p[1:]
	}
	return strings.Join(parts, "-")
}

// splitCommas breaks a header value that carries a comma separated list,
// ignoring commas inside quotes or angle brackets. A digest challenge is full
// of quoted commas and a Contact is full of bracketed ones.
func splitCommas(s string) []string {
	var out []string
	depth, quoted, start := 0, false, 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '"':
			// A quote preceded by a backslash is a literal quote.
			if i == 0 || s[i-1] != '\\' {
				quoted = !quoted
			}
		case '<':
			if !quoted {
				depth++
			}
		case '>':
			if !quoted && depth > 0 {
				depth--
			}
		case ',':
			if !quoted && depth == 0 {
				out = append(out, strings.TrimSpace(s[start:i]))
				start = i + 1
			}
		}
	}
	out = append(out, strings.TrimSpace(s[start:]))
	return out
}

// --------------------------------------------------------------- message ---

// Message is a request or a response. A request has a Method and a URI; a
// response has a Status and a Reason.
type Message struct {
	Method string
	URI    URI
	Status int
	Reason string

	Header Header
	Body   []byte
}

func (m *Message) IsResponse() bool { return m.Status != 0 }

func (m *Message) CallID() string { return m.Header.Get("Call-ID") }

// CSeq returns the sequence number and the method it counts.
func (m *Message) CSeq() (int, string) {
	num, method, _ := strings.Cut(strings.TrimSpace(m.Header.Get("CSeq")), " ")
	n, err := strconv.Atoi(strings.TrimSpace(num))
	if err != nil {
		return 0, ""
	}
	return n, strings.ToUpper(strings.TrimSpace(method))
}

func (m *Message) From() Addr { a, _ := ParseAddr(m.Header.Get("From")); return a }
func (m *Message) To() Addr   { a, _ := ParseAddr(m.Header.Get("To")); return a }

// Contact is where the far end wants the next request in this dialog sent.
func (m *Message) Contact() (Addr, bool) {
	v := m.Header.Get("Contact")
	if v == "" || v == "*" {
		return Addr{}, false
	}
	a, err := ParseAddr(splitCommas(v)[0])
	return a, err == nil
}

// TopVia returns the first Via, which is the one a phone reads and writes.
func (m *Message) TopVia() (Via, bool) {
	for _, f := range m.Header {
		if strings.EqualFold(f.Name, "Via") {
			v, err := ParseVia(splitCommas(f.Value)[0])
			return v, err == nil
		}
	}
	return Via{}, false
}

// Branch is the transaction identifier from the top Via.
func (m *Message) Branch() string {
	v, ok := m.TopVia()
	if !ok {
		return ""
	}
	return v.Branch()
}

// ParseMessage reads one datagram. UDP delivers a whole message or nothing, so
// there is no framing to do beyond honouring Content-Length.
func ParseMessage(b []byte) (*Message, error) {
	head, body := b, []byte(nil)
	if i := bytes.Index(b, []byte("\r\n\r\n")); i >= 0 {
		head, body = b[:i], b[i+4:]
	} else if i := bytes.Index(b, []byte("\n\n")); i >= 0 {
		head, body = b[:i], b[i+2:]
	}

	lines := unfold(string(head))
	if len(lines) == 0 {
		return nil, fmt.Errorf("%w: empty", ErrMalformed)
	}

	m := &Message{}
	parts := strings.SplitN(lines[0], " ", 3)
	// A response may carry an empty reason phrase, which RFC 3261 permits and
	// some stacks send. Trailing whitespace has already been trimmed off by
	// then, so it arrives as two fields rather than three, and insisting on
	// three throws away a perfectly good final response.
	if len(parts) == 2 && strings.HasPrefix(strings.ToUpper(parts[0]), "SIP/") {
		parts = append(parts, "")
	}
	if len(parts) < 3 {
		return nil, fmt.Errorf("%w: bad start line %q", ErrMalformed, lines[0])
	}
	if strings.HasPrefix(strings.ToUpper(parts[0]), "SIP/") {
		code, err := strconv.Atoi(parts[1])
		if err != nil || code < 100 || code > 699 {
			return nil, fmt.Errorf("%w: bad status %q", ErrMalformed, parts[1])
		}
		m.Status, m.Reason = code, parts[2]
	} else {
		if !strings.HasPrefix(strings.ToUpper(parts[2]), "SIP/2.0") {
			return nil, fmt.Errorf("%w: unsupported version %q", ErrMalformed, parts[2])
		}
		uri, err := ParseURI(parts[1])
		if err != nil {
			return nil, err
		}
		m.Method, m.URI = strings.ToUpper(parts[0]), uri
	}

	for _, line := range lines[1:] {
		name, value, ok := strings.Cut(line, ":")
		if !ok {
			return nil, fmt.Errorf("%w: header without a colon %q", ErrMalformed, line)
		}
		m.Header = append(m.Header, Field{canonical(name), strings.TrimSpace(value)})
	}

	// Trust Content-Length over the datagram length: a stack is allowed to pad
	// and a stray trailing CRLF is common.
	if v := m.Header.Get("Content-Length"); v != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= 0 && n <= len(body) {
			body = body[:n]
		}
	}
	m.Body = body
	return m, nil
}

// unfold splits a header block into lines, joining the continuations that RFC
// 3261 allows a long header to be wrapped onto.
func unfold(s string) []string {
	raw := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	out := make([]string, 0, len(raw))
	for _, line := range raw {
		if strings.TrimSpace(line) == "" {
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

// Bytes serialises the message. Content-Length is always written from the body
// that is actually there, so it can never disagree with it.
func (m *Message) Bytes() []byte {
	var b bytes.Buffer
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
		if strings.EqualFold(f.Name, "Content-Length") {
			continue
		}
		fmt.Fprintf(&b, "%s: %s\r\n", f.Name, f.Value)
	}
	fmt.Fprintf(&b, "Content-Length: %d\r\n\r\n", len(m.Body))
	b.Write(m.Body)
	return b.Bytes()
}

func (m *Message) String() string {
	if m.IsResponse() {
		_, method := m.CSeq()
		return fmt.Sprintf("%d %s (%s)", m.Status, ReasonPhrase(m.Status), method)
	}
	return m.Method + " " + m.URI.String()
}

// reasonPhrases covers the statuses this phone sends or reports. Anything else
// is echoed back with whatever phrase the far end chose.
var reasonPhrases = map[int]string{
	100: "Trying",
	180: "Ringing",
	183: "Session Progress",
	200: "OK",
	202: "Accepted",
	400: "Bad Request",
	401: "Unauthorized",
	403: "Forbidden",
	404: "Not Found",
	405: "Method Not Allowed",
	407: "Proxy Authentication Required",
	408: "Request Timeout",
	415: "Unsupported Media Type",
	420: "Bad Extension",
	480: "Temporarily Unavailable",
	481: "Call/Transaction Does Not Exist",
	486: "Busy Here",
	487: "Request Terminated",
	488: "Not Acceptable Here",
	491: "Request Pending",
	500: "Server Internal Error",
	501: "Not Implemented",
	503: "Service Unavailable",
	504: "Server Time-out",
	600: "Busy Everywhere",
	603: "Decline",
	604: "Does Not Exist Anywhere",
}

// ReasonPhrase returns the customary text for a status code.
func ReasonPhrase(code int) string {
	if s, ok := reasonPhrases[code]; ok {
		return s
	}
	switch {
	case code < 200:
		return "Trying"
	case code < 300:
		return "OK"
	case code < 400:
		return "Redirect"
	case code < 500:
		return "Client Error"
	case code < 600:
		return "Server Error"
	}
	return "Global Failure"
}

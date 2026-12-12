package sip

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"strconv"
	"strings"
)

// Param is one name=value after a semicolon. Some have no value at all, `lr`
// being the one that matters here, so the value is allowed to be empty and the
// difference is kept.
type Param struct {
	Name    string
	Value   string
	NoValue bool
}

type params []Param

func (p params) get(name string) string {
	for _, one := range p {
		if strings.EqualFold(one.Name, name) {
			return one.Value
		}
	}
	return ""
}

func (p params) has(name string) bool {
	for _, one := range p {
		if strings.EqualFold(one.Name, name) {
			return true
		}
	}
	return false
}

func (p *params) set(name, value string) {
	for i := range *p {
		if strings.EqualFold((*p)[i].Name, name) {
			(*p)[i].Value, (*p)[i].NoValue = value, false
			return
		}
	}
	*p = append(*p, Param{Name: name, Value: value})
}

func (p *params) setFlag(name string) {
	for i := range *p {
		if strings.EqualFold((*p)[i].Name, name) {
			(*p)[i].Value, (*p)[i].NoValue = "", true
			return
		}
	}
	*p = append(*p, Param{Name: name, NoValue: true})
}

func (p *params) del(name string) {
	out := (*p)[:0]
	for _, one := range *p {
		if !strings.EqualFold(one.Name, name) {
			out = append(out, one)
		}
	}
	*p = out
}

func (p params) String() string {
	var b strings.Builder
	for _, one := range p {
		b.WriteByte(';')
		b.WriteString(one.Name)
		if !one.NoValue && one.Value != "" {
			b.WriteByte('=')
			b.WriteString(one.Value)
		}
	}
	return b.String()
}

func (p params) clone() params {
	if p == nil {
		return nil
	}
	out := make(params, len(p))
	copy(out, p)
	return out
}

// parseParams reads the semicolon separated tail of a URI or a header value.
func parseParams(s string) params {
	var out params
	for _, part := range strings.Split(s, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, value, ok := strings.Cut(part, "=")
		if !ok {
			out = append(out, Param{Name: strings.TrimSpace(name), NoValue: true})
			continue
		}
		out = append(out, Param{
			Name:  strings.TrimSpace(name),
			Value: strings.Trim(strings.TrimSpace(value), `"`),
		})
	}
	return out
}

// -------------------------------------------------------------------- uri ---

// URI is a sip: or sips: address.
type URI struct {
	Scheme   string
	User     string
	Password string
	Host     string
	Port     int
	Params   params
	Headers  string // whatever followed a '?', kept whole and never read
}

// ParseURI reads one URI. It does not accept a name-addr: the angle brackets
// and the display name in front of them belong to the header, not here.
func ParseURI(s string) (URI, error) {
	u := URI{}
	s = strings.TrimSpace(s)
	scheme, rest, ok := strings.Cut(s, ":")
	if !ok {
		return u, fmt.Errorf("%w: uri without a scheme: %q", ErrMalformed, s)
	}
	u.Scheme = strings.ToLower(scheme)
	if u.Scheme != "sip" && u.Scheme != "sips" {
		return u, fmt.Errorf("%w: unsupported scheme %q", ErrMalformed, scheme)
	}
	if h, tail, ok := strings.Cut(rest, "?"); ok {
		rest, u.Headers = h, tail
	}
	hostport := rest
	// The @ that divides the credentials from the host is the last one: a
	// password is allowed to contain one and the host is not.
	if at := strings.LastIndex(rest, "@"); at >= 0 {
		userinfo := rest[:at]
		hostport = rest[at+1:]
		u.User, u.Password, _ = strings.Cut(userinfo, ":")
	}
	if semi := strings.IndexByte(hostport, ';'); semi >= 0 {
		u.Params = parseParams(hostport[semi+1:])
		hostport = hostport[:semi]
	}
	if hostport == "" {
		return u, fmt.Errorf("%w: uri without a host: %q", ErrMalformed, s)
	}
	host, port, err := splitHostPort(hostport)
	if err != nil {
		return u, fmt.Errorf("%w: uri host %q", ErrMalformed, hostport)
	}
	u.Host, u.Port = host, port
	return u, nil
}

// splitHostPort handles the bracketed form an IPv6 literal needs as well as
// the plain one.
func splitHostPort(s string) (string, int, error) {
	if strings.HasPrefix(s, "[") {
		end := strings.IndexByte(s, ']')
		if end < 0 {
			return "", 0, fmt.Errorf("unterminated address literal")
		}
		host := s[1:end]
		rest := s[end+1:]
		if rest == "" {
			return host, 0, nil
		}
		if !strings.HasPrefix(rest, ":") {
			return "", 0, fmt.Errorf("junk after address literal")
		}
		port, err := strconv.Atoi(rest[1:])
		return host, port, err
	}
	host, portText, ok := strings.Cut(s, ":")
	if !ok {
		return s, 0, nil
	}
	port, err := strconv.Atoi(portText)
	return host, port, err
}

func (u URI) String() string {
	var b strings.Builder
	b.WriteString(u.Scheme)
	b.WriteByte(':')
	if u.User != "" {
		b.WriteString(u.User)
		if u.Password != "" {
			b.WriteByte(':')
			b.WriteString(u.Password)
		}
		b.WriteByte('@')
	}
	b.WriteString(hostText(u.Host))
	if u.Port != 0 {
		b.WriteByte(':')
		b.WriteString(strconv.Itoa(u.Port))
	}
	b.WriteString(u.Params.String())
	if u.Headers != "" {
		b.WriteByte('?')
		b.WriteString(u.Headers)
	}
	return b.String()
}

// hostText puts the brackets back round an IPv6 literal.
func hostText(host string) string {
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		return "[" + host + "]"
	}
	return host
}

func (u URI) clone() URI {
	u.Params = u.Params.clone()
	return u
}

// Param reads a URI parameter.
func (u URI) Param(name string) string { return u.Params.get(name) }

// SetParam writes one.
func (u *URI) SetParam(name, value string) { u.Params.set(name, value) }

// SetFlag writes a parameter that has no value, such as `lr`.
func (u *URI) SetFlag(name string) { u.Params.setFlag(name) }

// HasParam reports whether one is present, valued or not.
func (u URI) HasParam(name string) bool { return u.Params.has(name) }

// Transport is the protocol this URI asks for, upper case, defaulting to UDP
// the way RFC 3263 does for a sip: address with nothing else to go on.
func (u URI) Transport() string {
	if t := u.Param("transport"); t != "" {
		return strings.ToUpper(t)
	}
	return "UDP"
}

// HostPort is where packets for this URI go, with 5060 filled in.
func (u URI) HostPort() string {
	port := u.Port
	if port == 0 {
		port = 5060
	}
	return net.JoinHostPort(u.Host, strconv.Itoa(port))
}

// Zero reports a URI that names nowhere, which is what an unset one is.
func (u URI) Zero() bool { return u.Host == "" }

// --------------------------------------------------------------- name-addr ---

// NameAddr is a header that names an address: a display name, a URI, and the
// parameters that belong to the header rather than to the URI.
type NameAddr struct {
	Display string
	URI     URI
	Params  params
}

// ParseNameAddr reads one From, To, Contact, Route or Record-Route entry.
//
// The hard part is which parameters belong to whom. Inside angle brackets they
// are the URI's; after the closing bracket they are the header's. Without
// brackets at all the URI may carry no parameters, so the first semicolon ends
// it, and that is why a Contact with a transport in it has to be bracketed.
func ParseNameAddr(v string) (NameAddr, error) {
	n := NameAddr{}
	v = strings.TrimSpace(v)
	if v == "" {
		return n, fmt.Errorf("%w: empty address", ErrMalformed)
	}
	if v == "*" {
		// A Contact of "*" is the wildcard of section 10.2.2, which is how a
		// phone clears every binding it has.
		return NameAddr{URI: URI{Host: "*"}}, nil
	}
	if open := strings.IndexByte(v, '<'); open >= 0 {
		display := strings.TrimSpace(v[:open])
		n.Display = strings.Trim(display, `"`)
		close := strings.IndexByte(v[open:], '>')
		if close < 0 {
			return n, fmt.Errorf("%w: unterminated address: %q", ErrMalformed, v)
		}
		close += open
		uri, err := ParseURI(v[open+1 : close])
		if err != nil {
			return n, err
		}
		n.URI = uri
		if tail := strings.TrimSpace(v[close+1:]); strings.HasPrefix(tail, ";") {
			n.Params = parseParams(tail[1:])
		}
		return n, nil
	}
	// The bare form: everything up to the first semicolon is the URI.
	uriText, tail, ok := strings.Cut(v, ";")
	uri, err := ParseURI(uriText)
	if err != nil {
		return n, err
	}
	n.URI = uri
	if ok {
		n.Params = parseParams(tail)
	}
	return n, nil
}

func (n NameAddr) String() string {
	var b strings.Builder
	if n.Display != "" {
		b.WriteByte('"')
		b.WriteString(strings.ReplaceAll(n.Display, `"`, `\"`))
		b.WriteString(`" `)
	}
	b.WriteByte('<')
	b.WriteString(n.URI.String())
	b.WriteByte('>')
	b.WriteString(n.Params.String())
	return b.String()
}

// Param reads a header parameter, `tag` and `expires` being the two that mean
// something here.
func (n NameAddr) Param(name string) string { return n.Params.get(name) }

// HasParam reports whether a header parameter is present.
func (n NameAddr) HasParam(name string) bool { return n.Params.has(name) }

// Tag is the dialog identifier on a From or a To.
func (n NameAddr) Tag() string { return n.Param("tag") }

// SetTag writes the dialog identifier onto a From or a To, over anything
// already there. A To can arrive carrying the tag off a refusal, which is not
// the tag of the dialog that was eventually set up.
func (n *NameAddr) SetTag(tag string) { n.Params.set("tag", tag) }

// -------------------------------------------------------------------- via ---

// Via is one hop a request has taken, and the road a response has to walk
// back down.
type Via struct {
	Proto  string // "UDP" or "TCP"
	Host   string
	Port   int
	Params params
}

// ParseVia reads one Via entry.
func ParseVia(v string) (Via, error) {
	via := Via{}
	head, tail, hasParams := strings.Cut(strings.TrimSpace(v), ";")
	fields := strings.Fields(head)
	if len(fields) < 2 {
		return via, fmt.Errorf("%w: via %q", ErrMalformed, v)
	}
	// "SIP/2.0/UDP"
	parts := strings.Split(fields[0], "/")
	if len(parts) != 3 {
		return via, fmt.Errorf("%w: via protocol %q", ErrMalformed, fields[0])
	}
	via.Proto = strings.ToUpper(parts[2])
	host, port, err := splitHostPort(fields[1])
	if err != nil {
		return via, fmt.Errorf("%w: via host %q", ErrMalformed, fields[1])
	}
	via.Host, via.Port = host, port
	if hasParams {
		via.Params = parseParams(tail)
	}
	return via, nil
}

func (v Via) String() string {
	var b strings.Builder
	b.WriteString("SIP/2.0/")
	b.WriteString(v.Proto)
	b.WriteByte(' ')
	b.WriteString(hostText(v.Host))
	if v.Port != 0 {
		b.WriteByte(':')
		b.WriteString(strconv.Itoa(v.Port))
	}
	b.WriteString(v.Params.String())
	return b.String()
}

// Branch identifies the transaction this hop belongs to.
func (v Via) Branch() string { return v.Params.get("branch") }

// Param reads a Via parameter.
func (v Via) Param(name string) string { return v.Params.get(name) }

// HasParam reports whether one is present at all, which for a bare `rport` is
// the only question: it arrives with no value precisely to ask for one.
func (v Via) HasParam(name string) bool { return v.Params.has(name) }

// SetParam writes one.
func (v *Via) SetParam(name, value string) { v.Params.set(name, value) }

// SetFlag writes a valueless one, which is what a bare `rport` is.
func (v *Via) SetFlag(name string) { v.Params.setFlag(name) }

// SendTo is where a response travelling back down this Via has to go.
//
// It prefers what the previous hop was actually seen to come from over what it
// said about itself: `received` and `rport` are written by whoever forwarded
// the request precisely because the sender's own idea of its address is the
// one thing it cannot check.
func (v Via) SendTo() string {
	host := v.Host
	if r := v.Param("received"); r != "" {
		host = r
	}
	port := v.Port
	if rp := v.Param("rport"); rp != "" {
		if n, err := strconv.Atoi(rp); err == nil && n > 0 {
			port = n
		}
	}
	if port == 0 {
		port = 5060
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}

// ------------------------------------------------------------------ token ---

// Token is n random bytes in hex, for the tags, branches and call
// identifiers that only have to be unlike every other one.
func Token(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("sip: out of randomness: " + err.Error())
	}
	return hex.EncodeToString(b)
}

// BranchMagic is the cookie of section 8.1.1.7 that says a branch was made by
// something that has read the RFC.
const BranchMagic = "z9hG4bK"

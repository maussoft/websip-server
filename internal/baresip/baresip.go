// Package baresip reads the account lines a baresip configuration is made of.
//
// An account is one line, and the line is a SIP address:
//
//	"Front desk" <sip:1001:secret@pbx.example.com;transport=tcp>;regint=300
//
// The display name in front of it is what names the connection: it is what
// baresip sends as the caller id on an outgoing call, and it is what this
// program puts in front of a caller id on an incoming one. Without one an
// account is known by its address instead.
//
// The dialect is baresip's, because it is the one dialect of this that people
// already have written down. Not every parameter baresip understands has
// anything to answer to here, and the ones that do not are reported as
// warnings on the account rather than refused: a line copied over from a
// working softphone should come up, and say what it had to ignore.
package baresip

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// Account is one line, read.
type Account struct {
	// Name is the display name, which names the connection.
	Name string

	User     string
	Password string
	// Domain is the SIP domain out of the address: what goes in From and To,
	// and what is registered against.
	Domain string

	// Host and Port are where the packets actually go. They are the domain
	// unless outbound= named a proxy to send through instead.
	Host string
	Port int

	Transport string // "udp" or "tcp"
	AuthUser  string

	// RegInterval is how often to register, in seconds. Zero is baresip's way
	// of saying an outbound only line: it can place calls and cannot receive
	// them, because nothing knows where it is.
	RegInterval int

	// Codecs is audio_codecs, in the order it asked for, lowercased and with
	// the rate and channel count taken off. Empty means everything on offer.
	Codecs []string

	// Warnings are the parameters that were understood well enough to be
	// known as not doing anything here. They belong on the screen, because a
	// line that quietly ignores mediaenc=srtp is a line that quietly does not
	// encrypt anything.
	Warnings []string
}

// Address is the account's AOR, which is what it is called when it has no
// name of its own.
func (a Account) Address() string {
	return "sip:" + a.User + "@" + a.Domain
}

// Label is what to call this account on screen and in front of a caller id.
func (a Account) Label() string {
	if a.Name != "" {
		return a.Name
	}
	return a.Address()
}

// Registers reports whether this account expects calls to arrive.
func (a Account) Registers() bool { return a.RegInterval > 0 }

// Identity is what makes two configurations the same account: the credentials
// and where they are used, and nothing about how a particular telephone
// chooses to label them.
//
// It is what lets one registration stand for several devices. Two people, or
// one person with a laptop and a handset, can put the same account on both and
// name it whatever suits each; the server registers it once and rings both.
// Without that, the second device to register takes the binding from the first
// and the first goes quietly stale, which is the failure this exists to
// prevent.
//
// The display name is left out because it is only a label. The codec
// preference is in, because it changes what a call on the account actually
// does: two configurations that would negotiate differently are not the same
// account, and editing one has to take effect rather than being quietly
// ignored in favour of whichever browser got there first.
func (a Account) Identity() string {
	return strings.Join(append([]string{
		a.User, a.Password, a.AuthUser, a.Domain,
		a.Host, strconv.Itoa(a.Port), a.Transport, strconv.Itoa(a.RegInterval),
	}, a.Codecs...), "\x00")
}

// ParseAll reads a whole configuration: one account per line, with blank lines
// and # comments allowed, the way baresip's own accounts file is written.
//
// Every line is returned, in order, whether it read or not: an account that
// did not parse still has to appear on the screen with the reason, or the line
// somebody typed simply vanishes.
func ParseAll(text string) []Result {
	var out []Result
	for i, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		enabled := true
		if rest, ok := commented(line); ok {
			// A comment that reads as an account is an account switched off.
			// A comment that reads as anything else is a comment, and stays
			// out of the list where somebody put it.
			if _, err := Parse(rest); err != nil {
				continue
			}
			line, enabled = rest, false
		}
		acct, err := Parse(line)
		out = append(out, Result{
			Line: i + 1, Config: line, Account: acct, Err: err, Enabled: enabled,
		})
	}
	return out
}

// commented strips a leading # and reports whether there was one.
func commented(line string) (string, bool) {
	if !strings.HasPrefix(line, "#") {
		return line, false
	}
	return strings.TrimSpace(strings.TrimLeft(line, "#")), true
}

// Result is one line of a configuration and what became of it.
type Result struct {
	Line    int // which line of the text it was, counting from one
	Config  string
	Account Account
	Err     error
	// Enabled is false for an account that was commented out. Switching a
	// line off by putting a # in front of it is how it is done in baresip's
	// own accounts file, and it means the configuration is still the one
	// thing that says what this telephone has on it.
	Enabled bool
}

// Parse reads one account line.
func Parse(line string) (Account, error) {
	line = strings.TrimSpace(line)
	if line == "" {
		return Account{}, errors.New("there is nothing here")
	}

	name, rest, err := splitDisplayName(line)
	if err != nil {
		return Account{}, err
	}
	uri, params, err := splitURI(rest)
	if err != nil {
		return Account{}, err
	}

	a := Account{Name: name, Transport: "udp", RegInterval: 300}
	if err := a.readURI(uri); err != nil {
		return Account{}, err
	}
	if err := a.readParams(params); err != nil {
		return Account{}, err
	}
	if a.Host == "" {
		a.Host = a.Domain
	}
	if a.Port == 0 {
		a.Port = 5060
	}
	if a.User == "" {
		return Account{}, errors.New("the address has no user in it, so there is nobody to be")
	}
	if a.Domain == "" {
		return Account{}, errors.New("the address has no host in it, so there is nowhere to go")
	}
	return a, nil
}

// splitDisplayName takes the name off the front, quoted or bare. A line with
// no angle brackets is all address and has no name.
func splitDisplayName(line string) (name, rest string, err error) {
	if strings.HasPrefix(line, `"`) {
		end := strings.IndexByte(line[1:], '"')
		if end < 0 {
			return "", "", errors.New("the display name is missing its closing quote")
		}
		return line[1 : 1+end], strings.TrimSpace(line[end+2:]), nil
	}
	open := strings.IndexByte(line, '<')
	if open <= 0 {
		return "", line, nil
	}
	return strings.TrimSpace(line[:open]), line[open:], nil
}

// splitURI separates the address from the parameters that follow it.
//
// Written strictly, the parameters inside the angle brackets belong to the URI
// and the ones after it to the address, and the two sets have nothing in
// common. They are read into one bag here because no name appears in both, and
// because a line with the brackets left off is what people actually type.
func splitURI(s string) (uri string, params []param, err error) {
	if strings.HasPrefix(s, "<") {
		end := strings.IndexByte(s, '>')
		if end < 0 {
			return "", nil, errors.New("the address is missing its closing angle bracket")
		}
		inner := s[1:end]
		tail := strings.TrimSpace(s[end+1:])
		if tail != "" && !strings.HasPrefix(tail, ";") {
			return "", nil, fmt.Errorf("there is something after the address that is not a parameter: %q", tail)
		}
		uri, inParams := cutParams(inner)
		return uri, append(inParams, splitParams(tail)...), nil
	}
	uri, ps := cutParams(s)
	return uri, ps, nil
}

type param struct{ name, value string }

// cutParams splits a URI from the ;name=value list glued to the end of it.
func cutParams(s string) (string, []param) {
	i := strings.IndexByte(s, ';')
	if i < 0 {
		return strings.TrimSpace(s), nil
	}
	return strings.TrimSpace(s[:i]), splitParams(s[i:])
}

// splitParams reads a ;name=value;name=value list, respecting quotes so that
// an outbound proxy with parameters of its own survives.
func splitParams(s string) []param {
	var out []param
	quoted := false
	start := 0
	flush := func(end int) {
		text := strings.TrimSpace(s[start:end])
		if text == "" {
			return
		}
		name, value, _ := strings.Cut(text, "=")
		out = append(out, param{
			name:  strings.ToLower(strings.TrimSpace(name)),
			value: unquote(strings.TrimSpace(value)),
		})
	}
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '"':
			quoted = !quoted
		case ';':
			if !quoted {
				flush(i)
				start = i + 1
			}
		}
	}
	flush(len(s))
	return out
}

func unquote(s string) string {
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		return s[1 : len(s)-1]
	}
	return s
}

// readURI reads sip:user[:password]@host[:port].
func (a *Account) readURI(uri string) error {
	scheme, rest, ok := strings.Cut(uri, ":")
	if !ok {
		return fmt.Errorf("%q is not a sip address", uri)
	}
	switch strings.ToLower(scheme) {
	case "sip":
	case "sips":
		return errors.New("sips: asks for TLS signalling, which this server does not have")
	default:
		return fmt.Errorf("%q is not a sip address", uri)
	}
	userinfo, hostport := "", rest
	if at := strings.LastIndexByte(rest, '@'); at >= 0 {
		userinfo, hostport = rest[:at], rest[at+1:]
	}
	a.User, a.Password, _ = strings.Cut(userinfo, ":")
	host, port, err := splitHostPort(hostport)
	if err != nil {
		return err
	}
	a.Domain, a.Port = host, port
	return nil
}

// splitHostPort reads host[:port], leaving an IPv6 literal's colons alone.
func splitHostPort(s string) (host string, port int, err error) {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "[") {
		end := strings.IndexByte(s, ']')
		if end < 0 {
			return "", 0, errors.New("the address literal is missing its closing bracket")
		}
		host = s[:end+1]
		s = s[end+1:]
		if s == "" {
			return host, 0, nil
		}
		if !strings.HasPrefix(s, ":") {
			return "", 0, fmt.Errorf("there is something after the address literal: %q", s)
		}
		port, err = readPort(s[1:])
		return host, port, err
	}
	host, portText, ok := strings.Cut(s, ":")
	if !ok {
		return host, 0, nil
	}
	port, err = readPort(portText)
	return host, port, err
}

func readPort(s string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n < 1 || n > 65535 {
		return 0, fmt.Errorf("%q is not a port", s)
	}
	return n, nil
}

// readParams applies the parameters this program has something to do with,
// and notes the ones it does not.
func (a *Account) readParams(params []param) error {
	ignored := map[string]bool{}
	for _, p := range params {
		switch p.name {
		case "transport":
			switch strings.ToLower(p.value) {
			case "udp", "tcp":
				a.Transport = strings.ToLower(p.value)
			case "tls":
				return errors.New("transport=tls asks for encrypted signalling, which this server does not have")
			default:
				return fmt.Errorf("transport=%s is not a transport this server speaks", p.value)
			}
		case "auth_user", "auth_username":
			a.AuthUser = p.value
		case "auth_pass", "auth_password":
			a.Password = p.value
		case "regint":
			n, err := strconv.Atoi(p.value)
			if err != nil || n < 0 {
				return fmt.Errorf("regint=%s is not a number of seconds", p.value)
			}
			a.RegInterval = n
		case "audio_codecs":
			a.Codecs = readCodecs(p.value)
			if len(a.Codecs) == 0 {
				return errors.New("audio_codecs names nothing this server can carry: it has opus, pcma and pcmu")
			}
		case "outbound", "outbound1":
			if err := a.readOutbound(p.value); err != nil {
				return err
			}
		case "mediaenc":
			return fmt.Errorf("mediaenc=%s asks for encrypted media, which this server does not have", p.value)
		case "answermode":
			if strings.ToLower(p.value) != "manual" {
				ignored[p.name+"="+p.value] = true
			}
		case "":
			// A bare ;flag with no value. Nothing here has one.
			ignored[p.name] = true
		default:
			ignored[p.name] = true
		}
	}
	for k := range ignored {
		a.Warnings = append(a.Warnings, k)
	}
	sort.Strings(a.Warnings)
	return nil
}

// readOutbound points the account at a proxy. Everything else about the
// account, the domain it registers in and the user it is, stays as it was:
// that is the whole point of an outbound proxy.
func (a *Account) readOutbound(value string) error {
	uri, params := cutParams(strings.TrimSpace(value))
	uri = strings.TrimPrefix(strings.TrimSuffix(uri, ">"), "<")
	scheme, rest, ok := strings.Cut(uri, ":")
	if !ok || !strings.EqualFold(scheme, "sip") {
		return fmt.Errorf("outbound=%q is not a sip address", value)
	}
	if at := strings.LastIndexByte(rest, '@'); at >= 0 {
		rest = rest[at+1:]
	}
	host, port, err := splitHostPort(rest)
	if err != nil {
		return err
	}
	if host == "" {
		return fmt.Errorf("outbound=%q names no host", value)
	}
	a.Host, a.Port = host, port
	for _, p := range params {
		if p.name == "transport" {
			switch strings.ToLower(p.value) {
			case "udp", "tcp":
				a.Transport = strings.ToLower(p.value)
			default:
				return fmt.Errorf("the outbound proxy asks for transport=%s, which this server does not speak", p.value)
			}
		}
	}
	return nil
}

// readCodecs keeps the names this server can carry, in the order they were
// asked for. baresip writes them as name/rate/channels; only the name says
// anything here, because the rate of each of these is fixed.
func readCodecs(value string) []string {
	var out []string
	for _, item := range strings.Split(value, ",") {
		name, _, _ := strings.Cut(strings.TrimSpace(item), "/")
		switch strings.ToLower(name) {
		case "opus":
			out = append(out, "opus")
		case "pcma", "alaw", "g711a":
			out = append(out, "pcma")
		case "pcmu", "ulaw", "g711u":
			out = append(out, "pcmu")
		}
	}
	return out
}

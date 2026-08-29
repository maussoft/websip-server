package sip

import (
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"strings"
)

// Challenge is a WWW-Authenticate or Proxy-Authenticate header taken apart.
// SIP reuses HTTP digest authentication (RFC 7616) unchanged, and every PBX
// worth the name challenges REGISTER and INVITE with it.
type Challenge struct {
	Realm     string
	Nonce     string
	Opaque    string
	Algorithm string // MD5, MD5-sess, SHA-256 or SHA-256-sess
	QOP       string // the one qop we picked from those offered, or ""
	Stale     bool   // the nonce merely expired, so the password is still good
	Proxy     bool   // arrived in a 407 rather than a 401
}

// ParseChallenge reads one challenge header value.
func ParseChallenge(v string, proxy bool) (Challenge, error) {
	scheme, rest, ok := strings.Cut(strings.TrimSpace(v), " ")
	if !ok || !strings.EqualFold(scheme, "Digest") {
		return Challenge{}, fmt.Errorf("%w: unsupported auth scheme %q", ErrMalformed, scheme)
	}
	c := Challenge{Algorithm: "MD5", Proxy: proxy}
	var offered []string
	for _, part := range splitCommas(rest) {
		name, value, _ := strings.Cut(part, "=")
		name = strings.ToLower(strings.TrimSpace(name))
		value = strings.Trim(strings.TrimSpace(value), `"`)
		switch name {
		case "realm":
			c.Realm = value
		case "nonce":
			c.Nonce = value
		case "opaque":
			c.Opaque = value
		case "algorithm":
			c.Algorithm = value
		case "stale":
			c.Stale = strings.EqualFold(value, "true")
		case "qop":
			for _, q := range strings.Split(value, ",") {
				offered = append(offered, strings.TrimSpace(q))
			}
		}
	}
	if c.Nonce == "" {
		return Challenge{}, fmt.Errorf("%w: challenge without a nonce", ErrMalformed)
	}
	// auth-int hashes the body as well, which nothing in telephony asks for.
	// Take plain auth when it is offered and fall back to the RFC 2069 form.
	for _, q := range offered {
		if strings.EqualFold(q, "auth") {
			c.QOP = "auth"
		}
	}
	return c, nil
}

// newHash returns the digest function the challenge asked for, and whether the
// session variant is in play. An unknown algorithm falls back to MD5, which is
// what every SIP implementation actually uses.
func (c Challenge) newHash() (func() hash.Hash, bool) {
	name := strings.ToUpper(c.Algorithm)
	sess := strings.HasSuffix(name, "-SESS")
	name = strings.TrimSuffix(name, "-SESS")
	if name == "SHA-256" || name == "SHA256" {
		return sha256.New, sess
	}
	return md5.New, sess
}

func sum(h func() hash.Hash, parts ...string) string {
	d := h()
	for i, p := range parts {
		if i > 0 {
			d.Write([]byte{':'})
		}
		d.Write([]byte(p))
	}
	return hex.EncodeToString(d.Sum(nil))
}

// nonceCounter is the client side count of how many times we have used one
// nonce. The server rejects a repeat, which is what stops a replay.
type nonceCounter struct {
	nonce string
	n     int
}

func (nc *nonceCounter) next(nonce string) int {
	if nc.nonce != nonce {
		nc.nonce, nc.n = nonce, 0
	}
	nc.n++
	return nc.n
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		// A cnonce only has to be unrepeated, and a machine with no entropy
		// has larger problems than this.
		return "00000000"
	}
	return hex.EncodeToString(b)
}

// Authorize builds the credentials that answer this challenge, returning the
// header to put them in and its value.
func (c Challenge) Authorize(username, password, method, uri string, nc int) (string, string) {
	h, sess := c.newHash()
	cnonce := randomHex(8)

	ha1 := sum(h, username, c.Realm, password)
	if sess {
		ha1 = sum(h, ha1, c.Nonce, cnonce)
	}
	ha2 := sum(h, method, uri)

	var response string
	ncValue := fmt.Sprintf("%08x", nc)
	if c.QOP == "auth" {
		response = sum(h, ha1, c.Nonce, ncValue, cnonce, c.QOP, ha2)
	} else {
		response = sum(h, ha1, c.Nonce, ha2)
	}

	var b strings.Builder
	fmt.Fprintf(&b, `Digest username="%s", realm="%s", nonce="%s", uri="%s", response="%s"`,
		username, c.Realm, c.Nonce, uri, response)
	if c.Algorithm != "" {
		// Unquoted: algorithm, qop and nc are tokens, and a server that checks
		// will reject them in quotes.
		fmt.Fprintf(&b, ", algorithm=%s", c.Algorithm)
	}
	if c.QOP != "" {
		fmt.Fprintf(&b, ", qop=%s, nc=%s, cnonce=\"%s\"", c.QOP, ncValue, cnonce)
	}
	if c.Opaque != "" {
		fmt.Fprintf(&b, `, opaque="%s"`, c.Opaque)
	}

	name := "Authorization"
	if c.Proxy {
		name = "Proxy-Authorization"
	}
	return name, b.String()
}

// challengeIn pulls the challenge out of a 401 or 407.
func challengeIn(m *Message) (Challenge, bool) {
	for _, v := range m.Header.Values("WWW-Authenticate") {
		if c, err := ParseChallenge(v, false); err == nil {
			return c, true
		}
	}
	for _, v := range m.Header.Values("Proxy-Authenticate") {
		if c, err := ParseChallenge(v, true); err == nil {
			return c, true
		}
	}
	return Challenge{}, false
}

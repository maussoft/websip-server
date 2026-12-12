package sip

import (
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"hash"
	"strings"
	"time"
)

// Authenticator issues digest challenges and checks the answers. SIP reuses
// HTTP digest authentication unchanged, which is the one thing every telephone
// ever made agrees about.
//
// The nonces are not written down anywhere. Each one is a timestamp with a
// keyed hash of that timestamp beside it, so a nonce can be checked for having
// been issued here and for still being young without a table to look it up in,
// and there is nothing to grow, expire or share between restarts.
type Authenticator struct {
	realm  string
	secret []byte
	life   time.Duration
}

// NewAuthenticator makes one. The realm is what the telephone shows the user
// when it asks for a password, and it is mixed into the stored hash, so
// changing it invalidates every password on the system.
func NewAuthenticator(realm string, life time.Duration) *Authenticator {
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		panic("sip: out of randomness: " + err.Error())
	}
	if life <= 0 {
		life = 5 * time.Minute
	}
	return &Authenticator{realm: realm, secret: secret, life: life}
}

// Realm is the realm this challenges in.
func (a *Authenticator) Realm() string { return a.realm }

// Challenge builds the value of a WWW-Authenticate or Proxy-Authenticate
// header. Stale says the password was right and only the nonce had aged out,
// which tells the telephone to try again by itself instead of asking the user
// for a password that was never wrong.
func (a *Authenticator) Challenge(stale bool) string {
	v := `Digest realm="` + a.realm + `", nonce="` + a.nonce() + `", algorithm=MD5, qop="auth"`
	if stale {
		v += ", stale=true"
	}
	return v
}

func (a *Authenticator) nonce() string {
	b := make([]byte, 8, 24)
	binary.BigEndian.PutUint64(b, uint64(time.Now().UnixNano()))
	mac := hmac.New(sha256.New, a.secret)
	mac.Write(b)
	b = mac.Sum(b)[:24]
	return base64.RawURLEncoding.EncodeToString(b)
}

// checkNonce reports whether a nonce was issued here, and whether it is still
// young enough to accept.
func (a *Authenticator) checkNonce(nonce string) (ours, fresh bool) {
	b, err := base64.RawURLEncoding.DecodeString(nonce)
	if err != nil || len(b) != 24 {
		return false, false
	}
	mac := hmac.New(sha256.New, a.secret)
	mac.Write(b[:8])
	want := mac.Sum(nil)[:16]
	if subtle.ConstantTimeCompare(want, b[8:]) != 1 {
		return false, false
	}
	issued := time.Unix(0, int64(binary.BigEndian.Uint64(b[:8])))
	return true, time.Since(issued) < a.life
}

// Credentials is an Authorization or Proxy-Authorization header taken apart.
type Credentials struct {
	Username  string
	Realm     string
	Nonce     string
	URI       string
	Response  string
	Algorithm string
	QOP       string
	NC        string
	CNonce    string
}

// ParseCredentials reads one.
func ParseCredentials(v string) (Credentials, bool) {
	scheme, rest, ok := strings.Cut(strings.TrimSpace(v), " ")
	if !ok || !strings.EqualFold(scheme, "Digest") {
		return Credentials{}, false
	}
	c := Credentials{Algorithm: "MD5"}
	for _, part := range SplitCommas(rest) {
		name, value, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		value = strings.Trim(strings.TrimSpace(value), `"`)
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "username":
			c.Username = value
		case "realm":
			c.Realm = value
		case "nonce":
			c.Nonce = value
		case "uri":
			c.URI = value
		case "response":
			c.Response = value
		case "algorithm":
			c.Algorithm = value
		case "qop":
			c.QOP = value
		case "nc":
			c.NC = value
		case "cnonce":
			c.CNonce = value
		}
	}
	return c, c.Username != "" && c.Nonce != "" && c.Response != ""
}

// Verdict is what checking a set of credentials came to.
type Verdict int

const (
	// Rejected means there were no credentials, or they were for the wrong
	// realm, or the digest did not come out right. All three are one answer on
	// purpose: telling a caller which of them it was tells them whether a
	// username exists.
	Rejected Verdict = iota
	// Stale means the password was right and the nonce had merely aged out.
	Stale
	// Accepted means the password was right.
	Accepted
)

// Check recomputes the digest the way the telephone should have.
//
// Password is looked up by the username the credentials claim, and a username
// nobody has is refused with exactly the same answer as a wrong password.
func (a *Authenticator) Check(creds Credentials, method string, password func(user string) (string, bool)) Verdict {
	if creds.Realm != "" && creds.Realm != a.realm {
		return Rejected
	}
	ours, fresh := a.checkNonce(creds.Nonce)
	if !ours {
		return Rejected
	}
	pass, known := password(creds.Username)
	if !known {
		// Spend the same work on an unknown user as on a known one, so that
		// how long this takes says nothing about who exists.
		pass = ""
	}
	newHash, sess := hashFor(creds.Algorithm)
	ha1 := sum(newHash, creds.Username, a.realm, pass)
	if sess {
		ha1 = sum(newHash, ha1, creds.Nonce, creds.CNonce)
	}
	ha2 := sum(newHash, strings.ToUpper(method), creds.URI)
	var want string
	if creds.QOP != "" {
		want = sum(newHash, ha1, creds.Nonce, creds.NC, creds.CNonce, creds.QOP, ha2)
	} else {
		// The RFC 2069 form, for a telephone that ignored the qop on offer.
		want = sum(newHash, ha1, creds.Nonce, ha2)
	}
	if subtle.ConstantTimeCompare([]byte(want), []byte(creds.Response)) != 1 || !known {
		return Rejected
	}
	if !fresh {
		return Stale
	}
	return Accepted
}

// hashFor returns the digest a set of credentials was computed with. An
// algorithm nobody named is MD5, which is what SIP means when it says digest.
func hashFor(algorithm string) (func() hash.Hash, bool) {
	name := strings.ToUpper(strings.TrimSpace(algorithm))
	sess := strings.HasSuffix(name, "-SESS")
	name = strings.TrimSuffix(name, "-SESS")
	if name == "SHA-256" || name == "SHA256" {
		return sha256.New, sess
	}
	return md5.New, sess
}

func sum(newHash func() hash.Hash, parts ...string) string {
	h := newHash()
	for i, p := range parts {
		if i > 0 {
			h.Write([]byte{':'})
		}
		h.Write([]byte(p))
	}
	return hex.EncodeToString(h.Sum(nil))
}

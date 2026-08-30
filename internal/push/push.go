// Package push delivers a Web Push notification straight to a browser.
//
// There is no service to sign up for and no account anywhere. A browser hands
// over an endpoint on its own vendor's push service together with the two keys
// that encrypt a message to it, and this posts an encrypted payload there,
// signed with a keypair the server generated for itself. Chrome's endpoint
// happens to live at Google, Safari's at Apple and Firefox's at Mozilla, but
// none of them is configured here, none of them is signed up with, and none of
// them can read a word of what goes through.
//
// It is four small RFCs: 8030 for the protocol, 8188 for the aes128gcm content
// encoding, 8291 for the key agreement that feeds it, and 8292 for the
// signature that says who sent it. Everything they need is in the standard
// library, so this package adds no dependency to a program that has none.
package push

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// b64 is the encoding every part of Web Push uses: base64url with the padding
// left off.
var b64 = base64.RawURLEncoding

// ErrGone reports a subscription the push service will not accept any more,
// because the browser dropped it or cleared its storage. There is no point
// retrying one: the only cure is for that browser to subscribe again.
var ErrGone = errors.New("the subscription is gone")

// ErrTooBig reports a payload that will not fit in one record. A push service
// takes 4096 bytes of body, and the header and the tag eat 103 of them.
var ErrTooBig = errors.New("the payload is too large for one push message")

// maxPayload is what is left of a 4096 byte body once the aes128gcm header
// (21 bytes plus the 65 byte sender key), the padding delimiter and the GCM
// tag have taken their share.
const maxPayload = 4096 - 21 - 65 - 1 - 16

// recordSize goes in the header and tells the browser how to split the body.
// One record is all that is ever sent, so this only has to be large enough to
// hold it.
const recordSize = 4096

// ---------------------------------------------------------------- the key --

// Key is the server's own identity: one P-256 keypair, generated once and kept
// for good. Every subscription a browser makes is bound to the public half, so
// replacing it silently stops every notification that was already arranged.
type Key struct {
	priv *ecdsa.PrivateKey
	pub  []byte // uncompressed point, 65 bytes
}

// NewKey mints a keypair.
func NewKey() (*Key, error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	return fromECDSA(priv)
}

func fromECDSA(priv *ecdsa.PrivateKey) (*Key, error) {
	pub, err := priv.PublicKey.ECDH()
	if err != nil {
		return nil, err
	}
	return &Key{priv: priv, pub: pub.Bytes()}, nil
}

// Public is the application server key a browser passes to PushManager.
// subscribe, base64url encoded.
func (k *Key) Public() string { return b64.EncodeToString(k.pub) }

// LoadKey reads the keypair at path, generating and writing one if the file is
// not there yet. It reports whether it had to make a new one, because that is
// worth a line in the log: every browser that had subscribed to the old one
// has to subscribe again.
func LoadKey(path string) (key *Key, created bool, err error) {
	b, err := os.ReadFile(path)
	if err == nil {
		key, err = parseKey(b)
		if err != nil {
			return nil, false, fmt.Errorf("%s: %w", path, err)
		}
		return key, false, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, false, err
	}
	key, err = NewKey()
	if err != nil {
		return nil, false, err
	}
	if err := writeKey(path, key); err != nil {
		return nil, false, err
	}
	return key, true, nil
}

// parseKey takes the PEM this package writes, and also the bare base64url
// scalar that every other Web Push tool calls a private key, so a key made
// elsewhere can be brought over rather than losing every subscription made
// against it.
func parseKey(b []byte) (*Key, error) {
	if block, _ := pem.Decode(b); block != nil {
		priv, err := x509.ParseECPrivateKey(block.Bytes)
		if err != nil {
			return nil, err
		}
		if priv.Curve != elliptic.P256() {
			return nil, errors.New("the key is not on P-256")
		}
		return fromECDSA(priv)
	}
	text := ""
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		text = line
		break
	}
	scalar, err := decodeB64(text)
	if err != nil || len(scalar) != 32 {
		return nil, errors.New("not a PEM key and not a base64url P-256 scalar")
	}
	return fromScalar(scalar)
}

// fromScalar rebuilds a signing key from the 32 bytes other tools store. The
// public point comes back through crypto/ecdh, which validates the scalar on
// the way and saves reaching for the deprecated corners of crypto/elliptic.
func fromScalar(scalar []byte) (*Key, error) {
	ek, err := ecdh.P256().NewPrivateKey(scalar)
	if err != nil {
		return nil, err
	}
	pub := ek.PublicKey().Bytes()
	priv := &ecdsa.PrivateKey{
		D: new(big.Int).SetBytes(scalar),
		PublicKey: ecdsa.PublicKey{
			Curve: elliptic.P256(),
			X:     new(big.Int).SetBytes(pub[1:33]),
			Y:     new(big.Int).SetBytes(pub[33:65]),
		},
	}
	return &Key{priv: priv, pub: pub}, nil
}

func writeKey(path string, k *Key) error {
	der, err := x509.MarshalECPrivateKey(k.priv)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "# VAPID key for websocket-audio-server.\n")
	fmt.Fprintf(&buf, "#\n")
	fmt.Fprintf(&buf, "# Every push subscription a browser makes is bound to the public half of\n")
	fmt.Fprintf(&buf, "# this key. Keep the file: losing it does not leak anything, but it does\n")
	fmt.Fprintf(&buf, "# mean every browser has to subscribe again before it can be rung.\n")
	fmt.Fprintf(&buf, "#\n")
	fmt.Fprintf(&buf, "# public key: %s\n", k.Public())
	if err := pem.Encode(&buf, &pem.Block{Type: "EC PRIVATE KEY", Bytes: der}); err != nil {
		return err
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	return os.WriteFile(path, buf.Bytes(), 0o600)
}

// --------------------------------------------------------- a subscription --

// Subscription is what PushManager.subscribe() handed the page, forwarded here
// verbatim. The endpoint is a URL on the browser vendor's push service; the
// two keys are the browser's, and only the browser can undo what they encrypt.
type Subscription struct {
	Endpoint string `json:"endpoint"`
	Keys     struct {
		P256dh string `json:"p256dh"`
		Auth   string `json:"auth"`
	} `json:"keys"`

	// Origin is the site the browser was on when it subscribed. It stands in
	// for the contact address VAPID asks a sender to publish, so an operator
	// who sets nothing still identifies themselves as something a push service
	// can look up, rather than as a placeholder.
	Origin string `json:"-"`
}

// Valid checks the shape of a subscription before it is worth storing. It says
// nothing about whether the browser is still there.
func (s Subscription) Valid() error {
	u, err := url.Parse(s.Endpoint)
	if err != nil {
		return errors.New("the endpoint is not a url")
	}
	if u.Scheme != "https" {
		return errors.New("the endpoint is not https")
	}
	if u.Host == "" {
		return errors.New("the endpoint has no host")
	}
	if len(s.Endpoint) > 1024 {
		return errors.New("the endpoint is absurdly long")
	}
	key, err := decodeB64(s.Keys.P256dh)
	if err != nil || len(key) != 65 || key[0] != 4 {
		return errors.New("p256dh is not an uncompressed P-256 point")
	}
	if _, err := ecdh.P256().NewPublicKey(key); err != nil {
		return errors.New("p256dh is not on the curve")
	}
	auth, err := decodeB64(s.Keys.Auth)
	if err != nil || len(auth) != 16 {
		return errors.New("auth is not sixteen bytes")
	}
	return nil
}

// decodeB64 accepts every spelling of base64 a browser or a library has been
// seen to send: url or standard alphabet, padded or not.
func decodeB64(s string) ([]byte, error) {
	s = strings.TrimRight(strings.TrimSpace(s), "=")
	if b, err := base64.RawURLEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.RawStdEncoding.DecodeString(s)
}

// ------------------------------------------------------------ the sender --

// Options are the per message knobs RFC 8030 defines.
type Options struct {
	// TTL is how long the push service should hold the message for a browser
	// that is offline. A ringing telephone is worth nothing in a minute's
	// time, so this is short.
	TTL time.Duration
	// Urgency asks the push service not to sit on it: "very-low", "low",
	// "normal" or "high".
	Urgency string
	// Topic replaces an undelivered message with the same topic, so a phone
	// that was off does not come back to a queue of stale rings.
	Topic string
}

// Sender posts encrypted messages to push services.
type Sender struct {
	key     *Key
	subject string
	client  *http.Client
}

// NewSender builds a sender. The subject is the contact address VAPID puts in
// its token, a mailto: or https: URL a push service can use to reach whoever
// runs this server; empty means take it from the site the browser subscribed
// on. The client should be one that refuses to dial anywhere private, because
// the endpoint it posts to arrived from a browser.
func NewSender(key *Key, subject string, client *http.Client) *Sender {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return &Sender{key: key, subject: subject, client: client}
}

// Key is the keypair this sender signs with.
func (s *Sender) Key() *Key { return s.key }

// Send delivers one payload to one browser.
func (s *Sender) Send(ctx context.Context, sub Subscription, payload []byte, opt Options) error {
	if len(payload) > maxPayload {
		return ErrTooBig
	}
	body, err := encrypt(sub, payload)
	if err != nil {
		return err
	}
	auth, err := s.authorization(sub)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sub.Endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", auth)
	req.Header.Set("Content-Encoding", "aes128gcm")
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Content-Length", strconv.Itoa(len(body)))
	ttl := int(opt.TTL.Seconds())
	if ttl < 0 {
		ttl = 0
	}
	req.Header.Set("TTL", strconv.Itoa(ttl))
	if opt.Urgency != "" {
		req.Header.Set("Urgency", opt.Urgency)
	}
	if opt.Topic != "" {
		req.Header.Set("Topic", opt.Topic)
	}

	res, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	// Read a little of it: push services explain themselves in the body, and
	// draining what is there lets the connection be reused.
	detail, _ := io.ReadAll(io.LimitReader(res.Body, 512))

	switch {
	case res.StatusCode >= 200 && res.StatusCode < 300:
		return nil
	case res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusGone:
		return ErrGone
	case res.StatusCode == http.StatusRequestEntityTooLarge:
		return ErrTooBig
	default:
		return fmt.Errorf("push service said %d: %s", res.StatusCode,
			strings.TrimSpace(string(detail)))
	}
}

// authorization builds the VAPID header of RFC 8292: a JWT saying which push
// service this is for and when it expires, signed with the server's key, and
// the public half of that key alongside it so the service can check the
// signature without ever having been told about us.
func (s *Sender) authorization(sub Subscription) (string, error) {
	u, err := url.Parse(sub.Endpoint)
	if err != nil {
		return "", err
	}
	// RFC 8292 wants a contact a push service could use to reach whoever is
	// sending, and pushes back on anything that is not a real URI. The site
	// the browser subscribed on is one, when it is served the way the rest of
	// this program insists on being served.
	subject := s.subject
	if subject == "" && strings.HasPrefix(sub.Origin, "https://") {
		subject = sub.Origin
	}
	if subject == "" {
		subject = u.Scheme + "://" + u.Host
	}

	header := b64.EncodeToString([]byte(`{"typ":"JWT","alg":"ES256"}`))
	claims, err := json.Marshal(map[string]any{
		"aud": u.Scheme + "://" + u.Host,
		// Twelve hours. The ceiling is twenty four and a token is minted per
		// message anyway, so there is nothing to gain by going near it.
		"exp": time.Now().Add(12 * time.Hour).Unix(),
		"sub": subject,
	})
	if err != nil {
		return "", err
	}
	signing := header + "." + b64.EncodeToString(claims)

	sum := sha256.Sum256([]byte(signing))
	r, sv, err := ecdsa.Sign(rand.Reader, s.key.priv, sum[:])
	if err != nil {
		return "", err
	}
	// JWS wants the two halves as fixed width big endian, not as the ASN.1
	// sequence ecdsa.SignASN1 would give.
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	sv.FillBytes(sig[32:])

	return "vapid t=" + signing + "." + b64.EncodeToString(sig) +
		", k=" + s.key.Public(), nil
}

// ------------------------------------------------------------ encryption --

// encrypt builds the aes128gcm body of RFC 8188 with the key agreement of
// RFC 8291. The browser is the only holder of the private half of p256dh, so
// only the browser can read the result; the push service carrying it cannot,
// which is the whole point of the exercise.
func encrypt(sub Subscription, payload []byte) ([]byte, error) {
	uaBytes, err := decodeB64(sub.Keys.P256dh)
	if err != nil {
		return nil, fmt.Errorf("p256dh: %w", err)
	}
	uaPub, err := ecdh.P256().NewPublicKey(uaBytes)
	if err != nil {
		return nil, fmt.Errorf("p256dh: %w", err)
	}
	authSecret, err := decodeB64(sub.Keys.Auth)
	if err != nil {
		return nil, fmt.Errorf("auth: %w", err)
	}

	// A keypair per message, so two messages to the same browser share no key
	// material at all.
	as, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	return seal(as, uaPub, authSecret, salt, payload)
}

// seal is encrypt with the two random inputs handed in, so a test can hold
// them still and check the answer against the vector in RFC 8291.
func seal(as *ecdh.PrivateKey, uaPub *ecdh.PublicKey, authSecret, salt, payload []byte) ([]byte, error) {
	shared, err := as.ECDH(uaPub)
	if err != nil {
		return nil, err
	}
	asBytes := as.PublicKey().Bytes()
	uaBytes := uaPub.Bytes()

	// RFC 8291: the shared secret is stretched with the browser's auth secret
	// as the salt and the two public keys as the context, and what comes out
	// is the input keying material the content encoding starts from. The
	// sender's public key travels in the header as the key id, which is how
	// the browser knows which half of the agreement to use.
	keyInfo := make([]byte, 0, len("WebPush: info")+1+len(uaBytes)+len(asBytes))
	keyInfo = append(keyInfo, "WebPush: info\x00"...)
	keyInfo = append(keyInfo, uaBytes...)
	keyInfo = append(keyInfo, asBytes...)
	ikm := expand(extract(authSecret, shared), keyInfo, 32)

	return sealRecord(ikm, salt, asBytes, payload)
}

// sealRecord is the aes128gcm content encoding of RFC 8188 on its own: one
// record, the key id in the header, and the padding delimiter that says there
// is no record after this one.
func sealRecord(ikm, salt, keyid, payload []byte) ([]byte, error) {
	prk := extract(salt, ikm)
	cek := expand(prk, []byte("Content-Encoding: aes128gcm\x00"), 16)
	nonce := expand(prk, []byte("Content-Encoding: nonce\x00"), 12)

	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	record := make([]byte, 0, len(payload)+1)
	record = append(record, payload...)
	record = append(record, 0x02)
	ciphertext := aead.Seal(nil, nonce, record, nil)

	body := make([]byte, 0, 16+4+1+len(keyid)+len(ciphertext))
	body = append(body, salt...)
	body = binary.BigEndian.AppendUint32(body, recordSize)
	body = append(body, byte(len(keyid)))
	body = append(body, keyid...)
	body = append(body, ciphertext...)
	return body, nil
}

// extract and expand are HKDF, RFC 5869. Nothing here ever asks for more than
// one hash block of output, so expand is the single round rather than the
// general loop.
func extract(salt, ikm []byte) []byte {
	h := hmac.New(sha256.New, salt)
	h.Write(ikm)
	return h.Sum(nil)
}

func expand(prk, info []byte, length int) []byte {
	h := hmac.New(sha256.New, prk)
	h.Write(info)
	h.Write([]byte{1})
	return h.Sum(nil)[:length]
}

// ------------------------------------------------------------ the client --

// Client builds the http.Client a Sender should use.
//
// The endpoint a message is posted to arrives from a browser, which means it
// arrives from whoever is on the other end of the browser: it is a URL this
// server can be talked into fetching. So the dialler refuses anything that is
// not on the public internet, and it does so on the address the name actually
// resolved to rather than on the name, which is the only check a second lookup
// cannot walk around. allowPrivate lifts it, for a push service on a test
// bench or a LAN.
func Client(allowPrivate bool) *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	if !allowPrivate {
		dialer.Control = refusePrivate
	}
	return &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			DialContext:         dialer.DialContext,
			ForceAttemptHTTP2:   true,
			MaxIdleConns:        32,
			IdleConnTimeout:     90 * time.Second,
			TLSHandshakeTimeout: 5 * time.Second,
		},
		// A push service answers; it does not send us somewhere else, and a
		// redirect is the far side of the guard above.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("a push service should not redirect")
		},
	}
}

func refusePrivate(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return fmt.Errorf("refusing to dial %q", address)
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() || ip.IsInterfaceLocalMulticast() {
		return fmt.Errorf("refusing to reach %s: a push endpoint has to be on the public internet", ip)
	}
	return nil
}

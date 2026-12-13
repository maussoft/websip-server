package push

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func mustDecode(t *testing.T, s string) []byte {
	t.Helper()
	b, err := decodeB64(s)
	if err != nil {
		t.Fatalf("decoding %q: %v", s, err)
	}
	return b
}

// The keys and the expected body from RFC 8291, section 5.
const (
	vectorPlaintext = "When I grow up, I want to be a watermelon"
	vectorAuth      = "BTBZMqHH6r4Tts7J_aSIgg"
	vectorUAPrivate = "q1dXpw3UpT5VOmu_cf_v6ih07Aems3njxI-JWgLcM94"
	vectorUAPublic  = "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4"
	vectorASPrivate = "yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw"
	vectorSalt      = "DGv6ra1nlYgDCS1FRnbzlw"
	vectorBody      = "DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27ml" +
		"mlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPT" +
		"pK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN"
)

// TestContentEncodingVector is the aes128gcm example from RFC 8188, section
// 3.1: one record, no key id, and the keying material handed straight in. It
// pins the content encoding on its own, before any key agreement is involved.
func TestContentEncodingVector(t *testing.T) {
	body, err := sealRecord(
		mustDecode(t, "yqdlZ-tYemfogSmv7Ws5PQ"),
		mustDecode(t, "I1BsxtFttlv3u_Oo94xnmw"),
		nil, []byte("I am the walrus"))
	if err != nil {
		t.Fatal(err)
	}
	want := "I1BsxtFttlv3u_Oo94xnmwAAEAAA-NAVub2qFgBEuQKRapoZu-IxkIva3MEB1PD-ly8Thjg"
	if got := b64.EncodeToString(body); got != want {
		t.Errorf("body\n got %s\nwant %s", got, want)
	}
}

// TestPushVector is the whole thing, key agreement included: RFC 8291,
// section 5.
func TestPushVector(t *testing.T) {
	as, err := ecdh.P256().NewPrivateKey(mustDecode(t, vectorASPrivate))
	if err != nil {
		t.Fatal(err)
	}
	ua, err := ecdh.P256().NewPublicKey(mustDecode(t, vectorUAPublic))
	if err != nil {
		t.Fatal(err)
	}
	body, err := seal(as, ua, mustDecode(t, vectorAuth), mustDecode(t, vectorSalt),
		[]byte(vectorPlaintext))
	if err != nil {
		t.Fatal(err)
	}
	if got := b64.EncodeToString(body); got != vectorBody {
		t.Errorf("body\n got %s\nwant %s", got, vectorBody)
	}
}

// open is the browser's half: it undoes what encrypt did, so a test can check
// that a real subscription's message says what it was meant to say.
func open(t *testing.T, uaPriv *ecdh.PrivateKey, authSecret, body []byte) []byte {
	t.Helper()
	if len(body) < 22 {
		t.Fatalf("body is %d bytes, too short to be one", len(body))
	}
	salt := body[:16]
	if rs := binary.BigEndian.Uint32(body[16:20]); rs != recordSize {
		t.Errorf("record size %d, want %d", rs, recordSize)
	}
	idLen := int(body[20])
	if idLen != 65 {
		t.Fatalf("key id is %d bytes, want the 65 of an uncompressed point", idLen)
	}
	asBytes := body[21 : 21+idLen]
	ciphertext := body[21+idLen:]

	asPub, err := ecdh.P256().NewPublicKey(asBytes)
	if err != nil {
		t.Fatal(err)
	}
	shared, err := uaPriv.ECDH(asPub)
	if err != nil {
		t.Fatal(err)
	}
	keyInfo := append([]byte("WebPush: info\x00"), uaPriv.PublicKey().Bytes()...)
	keyInfo = append(keyInfo, asBytes...)
	prk := extract(salt, expand(extract(authSecret, shared), keyInfo, 32))

	block, err := aes.NewCipher(expand(prk, []byte("Content-Encoding: aes128gcm\x00"), 16))
	if err != nil {
		t.Fatal(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	record, err := aead.Open(nil, expand(prk, []byte("Content-Encoding: nonce\x00"), 12), ciphertext, nil)
	if err != nil {
		t.Fatalf("the browser could not decrypt this: %v", err)
	}
	if len(record) == 0 || record[len(record)-1] != 0x02 {
		t.Errorf("the record does not end in the last-record delimiter")
	}
	return record[:len(record)-1]
}

// vectorSub is the RFC's receiver, dressed as the subscription a browser
// would have handed over.
func vectorSub(endpoint string) Subscription {
	var s Subscription
	s.Endpoint = endpoint
	s.Keys.P256dh = vectorUAPublic
	s.Keys.Auth = vectorAuth
	return s
}

func TestEncryptRoundTrip(t *testing.T) {
	uaPriv, err := ecdh.P256().NewPrivateKey(mustDecode(t, vectorUAPrivate))
	if err != nil {
		t.Fatal(err)
	}
	for _, payload := range []string{"", "ring", strings.Repeat("x", maxPayload)} {
		body, err := encrypt(vectorSub("https://push.example.net/x"), []byte(payload))
		if err != nil {
			t.Fatalf("payload of %d bytes: %v", len(payload), err)
		}
		if got := open(t, uaPriv, mustDecode(t, vectorAuth), body); string(got) != payload {
			t.Errorf("round trip gave %q, want %q", got, payload)
		}
	}
}

// A fresh keypair per message is the whole reason the ephemeral key is in the
// header, so two messages must not come out the same.
func TestEncryptIsFreshEveryTime(t *testing.T) {
	sub := vectorSub("https://push.example.net/x")
	first, err := encrypt(sub, []byte("ring"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := encrypt(sub, []byte("ring"))
	if err != nil {
		t.Fatal(err)
	}
	if string(first) == string(second) {
		t.Error("two messages encrypted to the same bytes")
	}
}

func TestPayloadTooLarge(t *testing.T) {
	key, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	s := NewSender(key, "", &http.Client{})
	err = s.Send(context.Background(), vectorSub("https://push.example.net/x"),
		make([]byte, maxPayload+1), Options{})
	if !errors.Is(err, ErrTooBig) {
		t.Errorf("sending an oversized payload gave %v, want ErrTooBig", err)
	}
}

// ------------------------------------------------------------------ vapid --

func TestAuthorizationHeader(t *testing.T) {
	key, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	sender := NewSender(key, "", &http.Client{})

	sub := vectorSub("https://push.example.net:8443/push/abc?q=1")
	sub.Origin = "https://ws.example.com"
	header, err := sender.authorization(sub)
	if err != nil {
		t.Fatal(err)
	}

	token, ok := strings.CutPrefix(header, "vapid t=")
	if !ok {
		t.Fatalf("header %q does not start with the vapid scheme", header)
	}
	jwt, pub, ok := strings.Cut(token, ", k=")
	if !ok {
		t.Fatalf("header %q carries no key", header)
	}
	if pub != key.Public() {
		t.Errorf("header carries key %q, want %q", pub, key.Public())
	}

	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		t.Fatalf("the token has %d parts, want 3", len(parts))
	}
	if head := string(mustDecode(t, parts[0])); head != `{"typ":"JWT","alg":"ES256"}` {
		t.Errorf("header is %s", head)
	}

	var claims struct {
		Aud string `json:"aud"`
		Sub string `json:"sub"`
		Exp int64  `json:"exp"`
	}
	if err := json.Unmarshal(mustDecode(t, parts[1]), &claims); err != nil {
		t.Fatal(err)
	}
	// The audience is the push service's origin, and nothing of the path that
	// identifies the browser behind it.
	if claims.Aud != "https://push.example.net:8443" {
		t.Errorf("aud is %q", claims.Aud)
	}
	if claims.Sub != "https://ws.example.com" {
		t.Errorf("sub is %q, want the site the browser subscribed on", claims.Sub)
	}
	if d := time.Until(time.Unix(claims.Exp, 0)); d <= 0 || d > 24*time.Hour {
		t.Errorf("exp is %v away, want inside a day and not in the past", d)
	}

	// The signature is the point of the exercise: a push service checks it
	// against the key sitting next to it in the same header.
	sig := mustDecode(t, parts[2])
	if len(sig) != 64 {
		t.Fatalf("signature is %d bytes, want the 64 of a raw ES256", len(sig))
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	pubKey := &ecdsa.PublicKey{
		Curve: elliptic.P256(),
		X:     new(big.Int).SetBytes(key.pub[1:33]),
		Y:     new(big.Int).SetBytes(key.pub[33:65]),
	}
	if !ecdsa.Verify(pubKey, sum[:],
		new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Error("the signature does not verify against the key in the header")
	}
}

func TestSubjectFallsBackToTheEndpoint(t *testing.T) {
	key, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	// An origin that is not https is not a contact address worth publishing,
	// so it is passed over rather than put in the token.
	sub := vectorSub("https://push.example.net/x")
	sub.Origin = "http://localhost:8080"
	header, err := NewSender(key, "", &http.Client{}).authorization(sub)
	if err != nil {
		t.Fatal(err)
	}
	claims := claimsOf(t, header)
	if claims["sub"] != "https://push.example.net" {
		t.Errorf("sub is %v, want the endpoint's own origin", claims["sub"])
	}

	// A subject the operator configured wins over both.
	header, err = NewSender(key, "mailto:ops@example.com", &http.Client{}).authorization(sub)
	if err != nil {
		t.Fatal(err)
	}
	if claims := claimsOf(t, header); claims["sub"] != "mailto:ops@example.com" {
		t.Errorf("sub is %v, want the configured one", claims["sub"])
	}
}

func claimsOf(t *testing.T, header string) map[string]any {
	t.Helper()
	token := strings.TrimPrefix(header, "vapid t=")
	jwt, _, _ := strings.Cut(token, ", k=")
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		t.Fatalf("not a token: %q", header)
	}
	var claims map[string]any
	if err := json.Unmarshal(mustDecode(t, parts[1]), &claims); err != nil {
		t.Fatal(err)
	}
	return claims
}

// ----------------------------------------------------------------- keys ----

func TestKeyFileRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys", "vapid.key")

	key, created, err := LoadKey(path)
	if err != nil {
		t.Fatal(err)
	}
	if !created {
		t.Error("the first load should have made a key")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Errorf("the key file is mode %o, want 600", mode)
	}

	again, created, err := LoadKey(path)
	if err != nil {
		t.Fatal(err)
	}
	if created {
		t.Error("the second load made a new key, which drops every subscription")
	}
	if again.Public() != key.Public() {
		t.Errorf("the key came back as %s, want %s", again.Public(), key.Public())
	}
}

// A key made by any other Web Push tool is a bare base64url scalar. Taking one
// is what lets a server move here without every browser having to subscribe
// again.
func TestKeyFromBareScalar(t *testing.T) {
	made, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	scalar := make([]byte, 32)
	made.priv.D.FillBytes(scalar)

	path := filepath.Join(t.TempDir(), "vapid.key")
	body := "# a key from somewhere else\n\n" + b64.EncodeToString(scalar) + "\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, created, err := LoadKey(path)
	if err != nil {
		t.Fatal(err)
	}
	if created {
		t.Error("a key that was there was replaced")
	}
	if loaded.Public() != made.Public() {
		t.Errorf("public key is %s, want %s", loaded.Public(), made.Public())
	}
}

func TestKeyFileGarbage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vapid.key")
	if err := os.WriteFile(path, []byte("not a key at all\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadKey(path); err == nil {
		t.Error("a file that is not a key was accepted as one")
	}
}

// -------------------------------------------------------- subscriptions ----

func TestSubscriptionValid(t *testing.T) {
	good := vectorSub("https://push.example.net/x")
	if err := good.Valid(); err != nil {
		t.Errorf("a good subscription was refused: %v", err)
	}

	// Padded standard base64 happens; a browser's own toJSON does not produce
	// it but the libraries that pass one along sometimes do.
	padded := good
	padded.Keys.Auth = base64.StdEncoding.EncodeToString(mustDecode(t, vectorAuth))
	if err := padded.Valid(); err != nil {
		t.Errorf("padded base64 was refused: %v", err)
	}

	bad := map[string]func(*Subscription){
		"not https":        func(s *Subscription) { s.Endpoint = "http://push.example.net/x" },
		"no host":          func(s *Subscription) { s.Endpoint = "https:///x" },
		"not a url":        func(s *Subscription) { s.Endpoint = "://" },
		"absurd endpoint":  func(s *Subscription) { s.Endpoint = "https://p.example/" + strings.Repeat("x", 1024) },
		"short auth":       func(s *Subscription) { s.Keys.Auth = b64.EncodeToString([]byte("short")) },
		"key not a point":  func(s *Subscription) { s.Keys.P256dh = b64.EncodeToString(make([]byte, 65)) },
		"key wrong length": func(s *Subscription) { s.Keys.P256dh = b64.EncodeToString([]byte{4, 1, 2}) },
		"key off curve": func(s *Subscription) {
			p := mustDecode(t, vectorUAPublic)
			p[64] ^= 1
			s.Keys.P256dh = b64.EncodeToString(p)
		},
	}
	for name, damage := range bad {
		s := vectorSub("https://push.example.net/x")
		damage(&s)
		if err := s.Valid(); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

// ----------------------------------------------------------------- send ----

func TestSend(t *testing.T) {
	uaPriv, err := ecdh.P256().NewPrivateKey(mustDecode(t, vectorUAPrivate))
	if err != nil {
		t.Fatal(err)
	}
	key, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}

	var got struct {
		method, encoding, ttl, urgency, topic, auth string
		body                                        []byte
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.method = r.Method
		got.encoding = r.Header.Get("Content-Encoding")
		got.ttl = r.Header.Get("TTL")
		got.urgency = r.Header.Get("Urgency")
		got.topic = r.Header.Get("Topic")
		got.auth = r.Header.Get("Authorization")
		got.body, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()

	// The guarded client refuses a loopback address, which is the whole point
	// of it, so a test that wants to reach one asks for a plain one.
	sender := NewSender(key, "mailto:ops@example.com", &http.Client{})
	err = sender.Send(context.Background(), vectorSub(srv.URL+"/push/abc"),
		[]byte(`{"phone":"k7f3-9q2m-x4bt"}`),
		Options{TTL: 30 * time.Second, Urgency: "high", Topic: "k7f39q2mx4bt"})
	if err != nil {
		t.Fatal(err)
	}

	if got.method != http.MethodPost {
		t.Errorf("method is %s", got.method)
	}
	if got.encoding != "aes128gcm" {
		t.Errorf("content-encoding is %q", got.encoding)
	}
	if got.ttl != "30" {
		t.Errorf("TTL is %q, want seconds", got.ttl)
	}
	if got.urgency != "high" || got.topic != "k7f39q2mx4bt" {
		t.Errorf("urgency %q topic %q", got.urgency, got.topic)
	}
	if !strings.HasPrefix(got.auth, "vapid t=") {
		t.Errorf("authorization is %q", got.auth)
	}
	if plain := open(t, uaPriv, mustDecode(t, vectorAuth), got.body); string(plain) != `{"phone":"k7f3-9q2m-x4bt"}` {
		t.Errorf("the browser would read %q", plain)
	}
}

func TestSendGone(t *testing.T) {
	key, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	for _, code := range []int{http.StatusNotFound, http.StatusGone} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "no such subscription", code)
		}))
		err := NewSender(key, "", &http.Client{}).Send(context.Background(),
			vectorSub(srv.URL), []byte("x"), Options{})
		srv.Close()
		if !errors.Is(err, ErrGone) {
			t.Errorf("%d gave %v, want ErrGone", code, err)
		}
	}
}

func TestSendRefused(t *testing.T) {
	key, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "too many requests", http.StatusTooManyRequests)
	}))
	defer srv.Close()
	err = NewSender(key, "", &http.Client{}).Send(context.Background(),
		vectorSub(srv.URL), []byte("x"), Options{})
	if err == nil || errors.Is(err, ErrGone) {
		t.Errorf("a 429 gave %v, want an error that is not ErrGone", err)
	}
	if !strings.Contains(err.Error(), "429") {
		t.Errorf("the error does not say what happened: %v", err)
	}
}

// An endpoint arrives from a browser, which means it arrives from whoever is
// using it. The dialler is the thing standing between that and this server's
// own network.
func TestClientRefusesPrivateAddresses(t *testing.T) {
	key, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	reached := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = true
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()

	err = NewSender(key, "", Client(false)).Send(context.Background(),
		vectorSub(srv.URL), []byte("x"), Options{})
	if err == nil {
		t.Fatal("a loopback endpoint was posted to")
	}
	if reached {
		t.Error("the request arrived, so the guard is not in the dialler")
	}
	if !strings.Contains(err.Error(), "public internet") {
		t.Errorf("the error does not explain itself: %v", err)
	}

	// And it lifts, for a push service on a bench.
	if err := NewSender(key, "", Client(true)).Send(context.Background(),
		vectorSub(srv.URL), []byte("x"), Options{}); err != nil {
		t.Errorf("push-local did not lift the guard: %v", err)
	}
}

func TestRefusePrivate(t *testing.T) {
	public := []string{"93.184.216.34:443", "[2606:2800:220:1:248:1893:25c8:1946]:443"}
	private := []string{
		"127.0.0.1:443", "[::1]:443", "10.0.0.1:443", "192.168.1.1:443",
		"172.16.0.1:443", "169.254.169.254:443", "0.0.0.0:443", "224.0.0.1:443",
	}
	for _, addr := range public {
		if err := refusePrivate("tcp", addr, nil); err != nil {
			t.Errorf("%s was refused: %v", addr, err)
		}
	}
	for _, addr := range private {
		if err := refusePrivate("tcp", addr, nil); err == nil {
			t.Errorf("%s was allowed", addr)
		}
	}
}

// ---------------------------------------------------------------- store ----

func TestStore(t *testing.T) {
	s := NewStore(2, 2)
	sub := func(endpoint string) Subscription { return vectorSub(endpoint) }

	if s.Has("k7f3-9q2m-x4bt") {
		t.Error("an empty store knows a phone")
	}

	s.Add("phone-a", sub("https://push.example.net/1"))
	s.Add("phone-a", sub("https://push.example.net/1"))
	if got := s.List("phone-a"); len(got) != 1 {
		t.Errorf("the same endpoint twice made %d subscriptions", len(got))
	}
	if !s.Has("phone-a") {
		t.Error("the phone it was just told about is unknown")
	}

	s.Add("phone-a", sub("https://push.example.net/2"))
	s.Add("phone-a", sub("https://push.example.net/3"))
	got := s.List("phone-a")
	if len(got) != 2 {
		t.Fatalf("a phone holds %d subscriptions, want the cap of 2", len(got))
	}
	if got[0].Endpoint != "https://push.example.net/2" {
		t.Errorf("the oldest was kept: %s", got[0].Endpoint)
	}

	// A third phone evicts the one nobody has opened for longest.
	s.Add("phone-b", sub("https://push.example.net/4"))
	s.Add("phone-a", sub("https://push.example.net/5"))
	s.Add("phone-c", sub("https://push.example.net/6"))
	if s.Has("phone-b") {
		t.Error("the least recently used phone survived the cap")
	}
	if !s.Has("phone-a") || !s.Has("phone-c") {
		t.Error("the recent phones were dropped")
	}

	phones, subs := s.Count()
	if phones != 2 || subs != 3 {
		t.Errorf("count is %d phones and %d subscriptions", phones, subs)
	}

	s.Remove("phone-c", "https://push.example.net/6")
	if s.Has("phone-c") {
		t.Error("a phone with nothing left in it is still there")
	}
	// Removing what is not there is not an error, because a browser that has
	// been forgotten will still say goodbye.
	s.Remove("phone-c", "https://push.example.net/6")
	s.Remove("nowhere", "https://push.example.net/9")
}

// The last subscription for a phone going is what takes its registrations
// down, so the store says so, once, and only when there is nothing left.
func TestStoreSaysWhenAPhoneRunsOut(t *testing.T) {
	s := NewStore(4, 4)
	var empty []string
	s.WhenEmpty(func(phone string) { empty = append(empty, phone) })

	s.Add("phone-a", vectorSub("https://push.example.net/1"))
	s.Add("phone-a", vectorSub("https://push.example.net/2"))

	s.Remove("phone-a", "https://push.example.net/1")
	if len(empty) != 0 {
		t.Errorf("a phone with one subscription left was called empty: %v", empty)
	}
	s.Remove("phone-a", "https://push.example.net/2")
	if len(empty) != 1 || empty[0] != "phone-a" {
		t.Errorf("the last one going said %v", empty)
	}

	// A goodbye from a browser that was already forgotten is not another one.
	s.Remove("phone-a", "https://push.example.net/2")
	s.Remove("nowhere", "https://push.example.net/9")
	if len(empty) != 1 {
		t.Errorf("it was said again: %v", empty)
	}
}

func TestStoreIsConcurrent(t *testing.T) {
	s := NewStore(8, 4)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			phone := string(rune('a' + i%5))
			s.Add(phone, vectorSub("https://push.example.net/"+phone))
			s.List(phone)
			s.Has(phone)
			s.Count()
			s.Remove(phone, "https://push.example.net/none")
		}(i)
	}
	wg.Wait()
}

// --------------------------------------------------------------- ringer ----

func TestRingerRingsAndForgets(t *testing.T) {
	uaPriv, err := ecdh.P256().NewPrivateKey(mustDecode(t, vectorUAPrivate))
	if err != nil {
		t.Fatal(err)
	}
	key, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	bodies := map[string][]byte{}
	done := make(chan struct{}, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies[r.URL.Path] = body
		mu.Unlock()
		if r.URL.Path == "/gone" {
			w.WriteHeader(http.StatusGone)
		} else {
			w.WriteHeader(http.StatusCreated)
		}
		done <- struct{}{}
	}))
	defer srv.Close()

	store := NewStore(4, 4)
	ringer := NewRinger(NewSender(key, "", &http.Client{}), store, 20*time.Second, quietLogger())
	store.Add("k7f3-9q2m-x4bt", vectorSub(srv.URL+"/live"))
	store.Add("k7f3-9q2m-x4bt", vectorSub(srv.URL+"/gone"))

	if !ringer.Subscribed("k7f3-9q2m-x4bt") {
		t.Error("the phone it was told about is not subscribed")
	}
	if n := ringer.Ring("k7f3-9q2m-x4bt", "c81f", "Alice", "+31201234567", "Front desk"); n != 2 {
		t.Errorf("rang %d browsers, want 2", n)
	}
	for i := 0; i < 2; i++ {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("the push never arrived")
		}
	}

	mu.Lock()
	body := bodies["/live"]
	mu.Unlock()
	var notice Notice
	if err := json.Unmarshal(open(t, uaPriv, mustDecode(t, vectorAuth), body), &notice); err != nil {
		t.Fatal(err)
	}
	// Who it is from, and which line it came in on: the notification is
	// often all somebody sees before deciding whether to answer.
	if notice.Call != "c81f" || notice.Name != "Alice" || notice.Number != "+31201234567" || notice.To != "Front desk" {
		t.Errorf("the caller id came through as %+v", notice)
	}
	// There is one address for the telephone, so that is where a tap on the
	// notification goes: which phone this browser is, is the browser's own.
	if notice.Phone != "k7f3-9q2m-x4bt" || notice.URL != "/" {
		t.Errorf("the notice points at %+v", notice)
	}

	// The subscription the service said was gone is dropped, so it is not
	// tried again on every call for the rest of the process's life.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if len(store.List("k7f3-9q2m-x4bt")) == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	left := store.List("k7f3-9q2m-x4bt")
	if len(left) != 1 || left[0].Endpoint != srv.URL+"/live" {
		t.Errorf("after a 410 the phone holds %v", left)
	}
}

func TestAMessageIsAnnouncedWithoutWhatItSays(t *testing.T) {
	key, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	uaPriv, err := ecdh.P256().NewPrivateKey(mustDecode(t, vectorUAPrivate))
	if err != nil {
		t.Fatal(err)
	}
	type sent struct {
		body       []byte
		ttl, topic string
	}
	got := make(chan sent, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- sent{b, r.Header.Get("TTL"), r.Header.Get("Topic")}
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()
	store := NewStore(4, 4)
	ringer := NewRinger(NewSender(key, "", &http.Client{}), store, 20*time.Second, quietLogger())
	store.Add("k7f3-9q2m-x4bt", vectorSub(srv.URL))
	if n := ringer.Message("k7f3-9q2m-x4bt", "100482913", "mara_de-wit"); n != 1 {
		t.Errorf("told %d browsers", n)
	}
	s := <-got
	var notice Notice
	if err := json.Unmarshal(open(t, uaPriv, mustDecode(t, vectorAuth), s.body), &notice); err != nil {
		t.Fatal(err)
	}
	if !notice.Message || notice.Name != "mara_de-wit" || notice.Number != "100482913" {
		t.Errorf("the notice is %+v", notice)
	}
	if s.ttl != "86400" || s.topic != "message100482913" {
		t.Errorf("kept for %s under %s", s.ttl, s.topic)
	}
}

func TestRingerWithNobodyListening(t *testing.T) {
	key, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	ringer := NewRinger(NewSender(key, "", &http.Client{}), NewStore(4, 4), 0, quietLogger())
	if n := ringer.Ring("k7f3-9q2m-x4bt", "", "", "", ""); n != 0 {
		t.Errorf("rang %d browsers in an empty phone", n)
	}
	if ringer.Subscribed("k7f3-9q2m-x4bt") {
		t.Error("an empty phone reports subscribers")
	}
}

func TestTopicIsAToken(t *testing.T) {
	if got := topicFor("k7f3-9q2m-x4bt"); got != "k7f39q2mx4bt" {
		t.Errorf("topic is %q", got)
	}
	if got := topicFor(strings.Repeat("a", 64)); len(got) != 32 {
		t.Errorf("topic is %d characters, want the 32 RFC 8030 allows", len(got))
	}
}

func TestServiceOfHidesTheEndpoint(t *testing.T) {
	got := serviceOf("https://fcm.googleapis.com/fcm/send/cVeryLongSecretToken")
	if got != "fcm.googleapis.com" {
		t.Errorf("serviceOf gave %q, which is more than a log should hold", got)
	}
	if serviceOf("://") != "unknown" {
		t.Error("an unparseable endpoint should be unknown, not empty")
	}
}

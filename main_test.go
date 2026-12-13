package main

import (
	"bufio"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/mevdschee/websip-server/internal/core"
	"github.com/mevdschee/websip-server/internal/push"
	"github.com/mevdschee/websip-server/internal/ws"
)

// client is a minimal WebSocket client, written here rather than imported so
// the tests exercise the server's framing against an independent implementation.
type client struct {
	t    *testing.T
	conn net.Conn
	br   *bufio.Reader
}

func dial(t *testing.T, base, path string) *client {
	t.Helper()
	u, err := url.Parse(base)
	if err != nil {
		t.Fatalf("parse base url: %v", err)
	}
	conn, err := net.Dial("tcp", u.Host)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("deadline: %v", err)
	}

	var nonce [16]byte
	rand.Read(nonce[:])
	key := base64.StdEncoding.EncodeToString(nonce[:])
	fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\n"+
		"Connection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n",
		path, u.Host, key)

	br := bufio.NewReader(conn)
	status, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	if !strings.HasPrefix(status, "HTTP/1.1 101") {
		t.Fatalf("expected 101, got %q", strings.TrimSpace(status))
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read headers: %v", err)
		}
		if strings.TrimSpace(line) == "" {
			break
		}
	}
	return &client{t: t, conn: conn, br: br}
}

// write sends a masked frame, as every client to server frame must be.
func (c *client) write(opcode byte, payload []byte) {
	c.t.Helper()
	frame := []byte{0x80 | opcode}
	n := len(payload)
	switch {
	case n < 126:
		frame = append(frame, 0x80|byte(n))
	case n <= 0xffff:
		frame = append(frame, 0x80|126, byte(n>>8), byte(n))
	default:
		frame = binary.BigEndian.AppendUint64(append(frame, 0x80|127), uint64(n))
	}
	mask := []byte{0xa1, 0xb2, 0xc3, 0xd4}
	frame = append(frame, mask...)
	for i, b := range payload {
		frame = append(frame, b^mask[i&3])
	}
	if _, err := c.conn.Write(frame); err != nil {
		c.t.Fatalf("write frame: %v", err)
	}
}

// readFrame returns the next frame, skipping the server's keepalive pings.
func (c *client) readFrame() (byte, []byte, error) {
	for {
		var h [2]byte
		if _, err := io.ReadFull(c.br, h[:]); err != nil {
			return 0, nil, err
		}
		if h[1]&0x80 != 0 {
			return 0, nil, fmt.Errorf("server masked a frame")
		}
		n := int64(h[1] & 0x7f)
		switch n {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(c.br, ext[:]); err != nil {
				return 0, nil, err
			}
			n = int64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(c.br, ext[:]); err != nil {
				return 0, nil, err
			}
			n = int64(binary.BigEndian.Uint64(ext[:]))
		}
		payload := make([]byte, n)
		if _, err := io.ReadFull(c.br, payload); err != nil {
			return 0, nil, err
		}
		if h[0]&0x0f == 0x9 { // ping
			continue
		}
		return h[0] & 0x0f, payload, nil
	}
}

// readJSON reads the next text frame and decodes it.
func (c *client) readJSON() map[string]any {
	c.t.Helper()
	op, payload, err := c.readFrame()
	if err != nil {
		c.t.Fatalf("read: %v", err)
	}
	if op != ws.OpText {
		c.t.Fatalf("expected text frame, got opcode %#x", op)
	}
	var m map[string]any
	if err := json.Unmarshal(payload, &m); err != nil {
		c.t.Fatalf("decode %q: %v", payload, err)
	}
	return m
}

// expect reads frames until one of the given type arrives.
func (c *client) expect(typ string) map[string]any {
	c.t.Helper()
	for i := 0; i < 20; i++ {
		m := c.readJSON()
		if m["type"] == typ {
			return m
		}
	}
	c.t.Fatalf("never saw a %q message", typ)
	return nil
}

func (c *client) say(v any) {
	c.t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		c.t.Fatal(err)
	}
	c.write(ws.OpText, raw)
}

// testDevice is a phone id of the shape a browser makes for itself.
const testDevice = "0123456789abcdef0123456789abcdef"

const otherDevice = "fedcba9876543210fedcba9876543210"

func newTestServer(t *testing.T) string {
	return newServer(t, nil)
}

// newPushServer is the same server with notifications switched on, and hands
// back the ringer so a test can see what the routes did to it.
func newPushServer(t *testing.T) (string, *push.Ringer) {
	t.Helper()
	key, _, err := push.LoadKey(filepath.Join(t.TempDir(), "vapid.key"))
	if err != nil {
		t.Fatalf("push key: %v", err)
	}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	ringer := push.NewRinger(push.NewSender(key, "", &http.Client{}),
		push.NewStore(8, 4), 30*time.Second, quiet)
	return newServer(t, ringer), ringer
}

func newServer(t *testing.T, ringer *push.Ringer) string {
	t.Helper()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	assets := fstest.MapFS{"index.html": {Data: []byte("<!doctype html>")}}
	srv := httptest.NewServer(routes(serverDeps{
		hub:      core.NewHub(core.Config{Accounts: core.NewAccounts("100", 0, nil), Log: quiet}),
		upgrader: &ws.Upgrader{MaxMessageSize: maxControl, ReadTimeout: 10 * time.Second, WriteTimeout: 5 * time.Second},
		webFS:    assets,
		ringer:   ringer,
		build:    buildStamp(assets),
		log:      quiet,
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// audioFrame builds a message the server will accept: the five byte header
// plus a valid Opus packet. TOC 0x78 is config 15, one mono 20 ms fullband
// hybrid frame.
func audioFrame(seq uint32, payload ...byte) []byte {
	msg := make([]byte, 5, 6+len(payload))
	msg[0] = 0x01
	binary.BigEndian.PutUint32(msg[1:], seq)
	msg = append(msg, 0x78)
	return append(msg, payload...)
}

// What the stats say, as far as a test asks.
type statsBody struct {
	Push struct {
		Devices       int `json:"devices"`
		Subscriptions int `json:"subscriptions"`
	} `json:"push"`
}

func getStats(t *testing.T, base string) statsBody {
	t.Helper()
	res, err := http.Get(base + "/api/stats")
	if err != nil {
		t.Fatalf("get stats: %v", err)
	}
	defer res.Body.Close()
	var out statsBody
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		t.Fatalf("decode stats: %v", err)
	}
	return out
}

func TestWhatADeviceIDLooksLike(t *testing.T) {
	for _, id := range []string{
		"",
		"short",
		"0123456789abcdeg",                      // g is not hex
		"0123456789ABCDEF0123456789ABCDEF",      // upper case is not the shape
		strings.Repeat("a", 65),                 // longer than anything needs
		"0123456789abcdef0123456789abcdef/../x", // a path, not an id
	} {
		if validDevice(id) {
			t.Errorf("%q was accepted as a device id", id)
		}
	}
	if !validDevice(testDevice) {
		t.Error("a plain hex id of the right length was refused")
	}
}

// ----------------------------------------------------------- notifications --

// subscriptionJSON is what PushManager.subscribe() hands a page. The keys are
// the receiver's from the example in RFC 8291, which is a real P-256 point and
// a real sixteen byte secret rather than something that only looks like one.
const subscriptionJSON = `{
  "endpoint": "https://push.example.net/push/JzLQ3raZJfFBR0aqvOMsLrt54w4rJUsV",
  "keys": {
    "p256dh": "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4",
    "auth": "BTBZMqHH6r4Tts7J_aSIgg"
  }
}`

func postJSON(t *testing.T, url, origin, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post %s: %v", url, err)
	}
	t.Cleanup(func() { res.Body.Close() })
	return res
}

func TestPushKeyIsOffered(t *testing.T) {
	base, ringer := newPushServer(t)

	res, err := http.Get(base + "/api/push/key")
	if err != nil {
		t.Fatalf("get key: %v", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("the key endpoint returned %d", res.StatusCode)
	}
	var got struct {
		Key string `json:"key"`
	}
	if err := json.NewDecoder(res.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.Key != ringer.PublicKey() {
		t.Errorf("the key offered is %q, want %q", got.Key, ringer.PublicKey())
	}
}

func TestPushSubscribeAndUnsubscribe(t *testing.T) {
	base, ringer := newPushServer(t)
	origin := base

	body := `{"device":"` + testDevice + `","subscription":` + subscriptionJSON + `}`
	if res := postJSON(t, base+"/api/push/subscribe", origin, body); res.StatusCode != http.StatusNoContent {
		t.Fatalf("subscribing returned %d, want 204", res.StatusCode)
	}
	if !ringer.Subscribed(testDevice) {
		t.Fatal("the subscription was accepted but not kept")
	}

	// Twice is what a browser does, once per visit, and it must not pile up.
	postJSON(t, base+"/api/push/subscribe", origin, body)
	if got := len(ringer.Store().List(testDevice)); got != 1 {
		t.Errorf("subscribing twice left %d subscriptions", got)
	}

	// The site the browser was on becomes the contact address in the token,
	// so it has to survive being stored.
	if got := ringer.Store().List(testDevice)[0].Origin; got != origin {
		t.Errorf("the origin was recorded as %q, want %q", got, origin)
	}

	drop := `{"device":"` + testDevice + `","endpoint":"https://push.example.net/push/JzLQ3raZJfFBR0aqvOMsLrt54w4rJUsV"}`
	if res := postJSON(t, base+"/api/push/unsubscribe", origin, drop); res.StatusCode != http.StatusNoContent {
		t.Fatalf("unsubscribing returned %d, want 204", res.StatusCode)
	}
	if ringer.Subscribed(testDevice) {
		t.Error("the subscription outlived the browser asking to be forgotten")
	}
}

func TestPushSubscribeRefusesTheRest(t *testing.T) {
	base, ringer := newPushServer(t)

	cases := []struct {
		name   string
		origin string
		body   string
		want   int
	}{
		{"another site", "https://evil.example", `{"device":"` + testDevice + `","subscription":` + subscriptionJSON + `}`, http.StatusForbidden},
		{"not a phone", base, `{"device":"nonsense","subscription":` + subscriptionJSON + `}`, http.StatusNotFound},
		{"not json", base, `{`, http.StatusBadRequest},
		{"http endpoint", base, `{"device":"` + testDevice + `","subscription":{"endpoint":"http://push.example.net/x","keys":{"p256dh":"BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4","auth":"BTBZMqHH6r4Tts7J_aSIgg"}}}`, http.StatusBadRequest},
		{"keys that are not keys", base, `{"device":"` + testDevice + `","subscription":{"endpoint":"https://push.example.net/x","keys":{"p256dh":"AAAA","auth":"AAAA"}}}`, http.StatusBadRequest},
	}
	for _, c := range cases {
		res := postJSON(t, base+"/api/push/subscribe", c.origin, c.body)
		if res.StatusCode != c.want {
			t.Errorf("%s returned %d, want %d", c.name, res.StatusCode, c.want)
		}
	}
	if phones, subs := ringer.Store().Count(); phones != 0 || subs != 0 {
		t.Errorf("the store took something anyway: %d phones, %d subscriptions", phones, subs)
	}

	// A body big enough to be an attack rather than a subscription.
	huge := `{"device":"` + testDevice + `","subscription":"` + strings.Repeat("x", 8<<10) + `"}`
	if res := postJSON(t, base+"/api/push/subscribe", base, huge); res.StatusCode != http.StatusBadRequest {
		t.Errorf("an oversized body returned %d, want 400", res.StatusCode)
	}
}

// With notifications switched off the routes are not there at all, rather than
// there and answering unhelpfully.
func TestPushRoutesAreAbsentWhenItIsOff(t *testing.T) {
	base := newTestServer(t)
	for _, path := range []string{"/api/push/key", "/api/push/subscribe"} {
		res, err := http.Get(base + path)
		if err != nil {
			t.Fatalf("get %s: %v", path, err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusNotFound {
			t.Errorf("%s returned %d with push off, want 404", path, res.StatusCode)
		}
	}
}

func TestStatsCountsSubscriptions(t *testing.T) {
	base, _ := newPushServer(t)
	postJSON(t, base+"/api/push/subscribe", base,
		`{"device":"`+testDevice+`","subscription":`+subscriptionJSON+`}`)

	stats := getStats(t, base)
	if stats.Push.Devices != 1 || stats.Push.Subscriptions != 1 {
		t.Errorf("stats report %+v", stats.Push)
	}
}

func TestSameOrigin(t *testing.T) {
	cases := []struct {
		origin, host string
		want         bool
	}{
		{"", "ws.example.com", true}, // not a browser
		{"https://ws.example.com", "ws.example.com", true},
		{"https://WS.example.com", "ws.example.com", true},
		{"https://ws.example.com:8443", "ws.example.com:8443", true},
		{"https://ws.example.com", "ws.example.com:8443", false},
		{"https://evil.example", "ws.example.com", false},
		{"null", "ws.example.com", false},
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodPost, "/api/push/subscribe", nil)
		r.Host = c.host
		if c.origin != "" {
			r.Header.Set("Origin", c.origin)
		}
		if got := sameOrigin(r); got != c.want {
			t.Errorf("origin %q against host %q gave %v", c.origin, c.host, got)
		}
	}
}

func TestSiteOrigin(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/api/push/subscribe", nil)
	r.Host = "ws.example.com"
	r.Header.Set("Origin", "https://ws.example.com")
	if got := siteOrigin(r); got != "https://ws.example.com" {
		t.Errorf("siteOrigin gave %q", got)
	}

	// Apache terminates the TLS, so the request that arrives is plain http and
	// only the forwarded header says otherwise.
	r = httptest.NewRequest(http.MethodPost, "/api/push/subscribe", nil)
	r.Host = "ws.example.com"
	r.Header.Set("X-Forwarded-Proto", "https")
	if got := siteOrigin(r); got != "https://ws.example.com" {
		t.Errorf("behind a proxy siteOrigin gave %q", got)
	}

	// An origin from somewhere else is not this site's address.
	r = httptest.NewRequest(http.MethodPost, "/api/push/subscribe", nil)
	r.Host = "ws.example.com"
	r.Header.Set("Origin", "https://evil.example")
	if got := siteOrigin(r); got != "http://ws.example.com" {
		t.Errorf("siteOrigin trusted a foreign origin: %q", got)
	}
}

func TestDefaultKeyPath(t *testing.T) {
	t.Setenv("STATE_DIRECTORY", "")
	if got := defaultKeyPath(); got != "vapid.key" {
		t.Errorf("without systemd the key path is %q", got)
	}
	t.Setenv("STATE_DIRECTORY", "/var/lib/private/wsas:/var/lib/private/other")
	if got := defaultKeyPath(); got != "/var/lib/private/wsas/vapid.key" {
		t.Errorf("under systemd the key path is %q", got)
	}
}

// A key that cannot be written is not a reason to refuse to run. Notifications
// are an extra on top of the telephone, and a machine that will not boot
// because it could not create one is worse than one that rings less.
func TestAnUnusableKeyDoesNotStopTheServer(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write into a directory with no write bit")
	}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))

	// A directory with nothing writable under it: what a unit with
	// ProtectSystem=strict and no StateDirectory= is looking at.
	locked := filepath.Join(t.TempDir(), "locked")
	if err := os.Mkdir(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o700) })

	if ringer := newRinger(pushConfig{path: filepath.Join(locked, "vapid.key")}, quiet); ringer != nil {
		t.Error("a key that could not be written produced a ringer anyway")
	}

	// And the telephone still serves, with the push routes simply not there.
	base := newTestServer(t)
	res, err := http.Get(base + "/")
	if err != nil {
		t.Fatalf("get /: %v", err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Errorf("/ returned %d with no notifications", res.StatusCode)
	}
}

func TestNewRingerKeepsItsKey(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	path := filepath.Join(t.TempDir(), "vapid.key")

	first := newRinger(pushConfig{path: path, maxDevices: 8, ttl: 30 * time.Second}, quiet)
	if first == nil {
		t.Fatal("no ringer from a writable path")
	}
	second := newRinger(pushConfig{path: path, maxDevices: 8, ttl: 30 * time.Second}, quiet)
	if second == nil {
		t.Fatal("no ringer on the second run")
	}
	// The same key across a restart is the whole reason it is a file. A new
	// one would silently stop every browser that had already subscribed.
	if first.PublicKey() != second.PublicKey() {
		t.Errorf("restarting changed the key: %s then %s", first.PublicKey(), second.PublicKey())
	}
}

// The test push is the one tap that says why a telephone is silent, so what it
// hands back has to be what the push service actually said.
func TestPushTest(t *testing.T) {
	base, ringer := newPushServer(t)

	// Nothing subscribed: the honest answer is that there was nowhere to send.
	res := postJSON(t, base+"/api/push/test", base, `{"device":"`+testDevice+`"}`)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("the test returned %d", res.StatusCode)
	}
	var out struct {
		Tried []push.Attempt `json:"tried"`
	}
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if len(out.Tried) != 0 {
		t.Errorf("with nothing subscribed it tried %v", out.Tried)
	}

	// A push service that refuses says so, in its own words, all the way back
	// to the screen.
	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "the vapid key does not match this subscription", http.StatusForbidden)
	}))
	defer refusing.Close()

	var sub push.Subscription
	sub.Endpoint = refusing.URL + "/push/abc"
	sub.Keys.P256dh = "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4"
	sub.Keys.Auth = "BTBZMqHH6r4Tts7J_aSIgg"
	ringer.Store().Add(testDevice, sub)

	res = postJSON(t, base+"/api/push/test", base, `{"device":"`+testDevice+`"}`)
	out.Tried = nil
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if len(out.Tried) != 1 {
		t.Fatalf("tried %v", out.Tried)
	}
	if !strings.Contains(out.Tried[0].Error, "403") ||
		!strings.Contains(out.Tried[0].Error, "vapid key does not match") {
		t.Errorf("the refusal came back as %q, which does not say what happened",
			out.Tried[0].Error)
	}
	// The endpoint is a capability to notify that browser, so only the service
	// it lives on is named.
	if strings.Contains(out.Tried[0].Service, "/push/abc") {
		t.Errorf("the whole endpoint came back: %q", out.Tried[0].Service)
	}

	// And it is not a way for another site to make this one send anything.
	if res := postJSON(t, base+"/api/push/test", "https://evil.example",
		`{"device":"`+testDevice+`"}`); res.StatusCode != http.StatusForbidden {
		t.Errorf("a cross origin test returned %d", res.StatusCode)
	}
	if res := postJSON(t, base+"/api/push/test", base,
		`{"device":"nonsense"}`); res.StatusCode != http.StatusNotFound {
		t.Errorf("a test for a bogus phone returned %d", res.StatusCode)
	}
}

// The build stamp exists so that "the deploy did not take" stops being a
// guess, so it has to change when the assets do and stay put when they do not.
func TestBuildStamp(t *testing.T) {
	one := fstest.MapFS{
		"index.html": {Data: []byte("<!doctype html>")},
		"app.js":     {Data: []byte("// one")},
	}
	same := fstest.MapFS{
		"app.js":     {Data: []byte("// one")},
		"index.html": {Data: []byte("<!doctype html>")},
	}
	other := fstest.MapFS{
		"index.html": {Data: []byte("<!doctype html>")},
		"app.js":     {Data: []byte("// two")},
	}
	if buildStamp(one) != buildStamp(same) {
		t.Error("the same assets hashed differently")
	}
	if buildStamp(one) == buildStamp(other) {
		t.Error("a changed asset did not change the build")
	}
	// A file added where there was none is a different build as well.
	added := fstest.MapFS{
		"index.html": {Data: []byte("<!doctype html>")},
		"app.js":     {Data: []byte("// one")},
		"sw.js":      {Data: []byte("// worker")},
	}
	if buildStamp(one) == buildStamp(added) {
		t.Error("an added asset did not change the build")
	}
	if got := len(buildStamp(one)); got != 12 {
		t.Errorf("the build stamp is %d characters, which is not a thing to read out", got)
	}
}

func TestVersionEndpoint(t *testing.T) {
	base, _ := newPushServer(t)
	res, err := http.Get(base + "/api/version")
	if err != nil {
		t.Fatalf("get version: %v", err)
	}
	defer res.Body.Close()
	var got struct {
		Build string `json:"build"`
		Push  bool   `json:"push"`
	}
	if err := json.NewDecoder(res.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.Build == "" {
		t.Error("the server does not say which build it is")
	}
	if !got.Push {
		t.Error("notifications are on but the version says otherwise")
	}

	// And it says so when they are off, which is the other thing worth asking.
	off := newTestServer(t)
	res, err = http.Get(off + "/api/version")
	if err != nil {
		t.Fatalf("get version: %v", err)
	}
	defer res.Body.Close()
	got.Push = true
	if err := json.NewDecoder(res.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.Push {
		t.Error("a server with no notifications says it has them")
	}
}

// newRingerFor is a ringer with a key of its own, for tests that need one.
func newRingerFor(t *testing.T) *push.Ringer {
	t.Helper()
	key, _, err := push.LoadKey(filepath.Join(t.TempDir(), "vapid.key"))
	if err != nil {
		t.Fatalf("push key: %v", err)
	}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	return push.NewRinger(push.NewSender(key, "", &http.Client{}),
		push.NewStore(8, 4), 30*time.Second, quiet)
}

func TestBrowserAddr(t *testing.T) {
	for _, c := range []struct {
		name, peer string
		forwarded  []string
		want       string
	}{
		{"no proxy", "192.0.2.1:5000", nil, "192.0.2.1"},
		{"a stranger's header is not believed", "192.0.2.1:5000", []string{"198.51.100.7"}, "192.0.2.1"},
		{"behind our proxy", "127.0.0.1:5000", []string{"198.51.100.7"}, "198.51.100.7"},
		{"only what our proxy added counts", "127.0.0.1:5000", []string{"203.0.113.9, 198.51.100.7"}, "198.51.100.7"},
		{"in the last header there is", "[::1]:5000", []string{"203.0.113.9", "198.51.100.7"}, "198.51.100.7"},
		{"nonsense", "127.0.0.1:5000", []string{"who knows"}, "127.0.0.1"},
		{"a local browser", "127.0.0.1:5000", nil, "127.0.0.1"},
	} {
		r := httptest.NewRequest("GET", "/ws", nil)
		r.RemoteAddr = c.peer
		for _, v := range c.forwarded {
			r.Header.Add("X-Forwarded-For", v)
		}
		if got := browserAddr(r); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

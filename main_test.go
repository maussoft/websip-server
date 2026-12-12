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

	"github.com/mevdschee/websip-server/internal/phone"
	"github.com/mevdschee/websip-server/internal/push"
	"github.com/mevdschee/websip-server/internal/state"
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
		c.t.Fatalf("test payload too large")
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

// testPhone is a phone id of the shape a browser makes for itself.
const testPhone = "0123456789abcdef0123456789abcdef"

func newTestServer(t *testing.T) string {
	base, _, _ := newServer(t, nil)
	return base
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
	base, r, _ := newServer(t, ringer)
	return base, r
}

func newServer(t *testing.T, ringer *push.Ringer) (string, *push.Ringer, *phone.Manager) {
	t.Helper()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	if testing.Verbose() {
		quiet = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	var pusher phone.Pusher
	if ringer != nil {
		pusher = ringer
	}
	phones := phone.New(phone.Config{
		Audio:        phone.AudioConfig{SampleRate: 48000, Channels: 1, FrameMs: 20, Bitrate: 16000},
		RTPLow:       42000,
		RTPHigh:      42040,
		PingInterval: time.Hour,
		Pusher:       pusher,
		Logger:       quiet,
	})
	t.Cleanup(phones.Shutdown)
	assets := fstest.MapFS{"index.html": {Data: []byte("<!doctype html>")}}
	mux := routes(serverDeps{
		phones:   phones,
		upgrader: &ws.Upgrader{MaxMessageSize: 8 << 10, ReadTimeout: 10 * time.Second, WriteTimeout: 5 * time.Second},
		webFS:    assets,
		page:     []byte("<!doctype html>"),
		ringer:   ringer,
		build:    buildStamp(assets),
		log:      quiet,
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL, ringer, phones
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

// The socket is the whole of the telephone: it opens, it is greeted, and what
// it is greeted with is what the page needs to build itself.
func TestTheSocketGreetsTheBrowser(t *testing.T) {
	base := newTestServer(t)
	c := dial(t, base, "/ws?p="+testPhone)

	hello := c.expect("hello")
	audio, _ := hello["audio"].(map[string]any)
	if audio == nil || audio["sampleRate"] != float64(48000) || audio["frameMs"] != float64(20) {
		t.Errorf("the browser was told to encode %v", hello["audio"])
	}
	if hello["maxAccounts"] == nil {
		t.Error("the browser was not told how many accounts it may configure")
	}
}

// A phone id is a credential: anyone holding it can make that telephone ring.
// The shape is all the server can check, and it checks it before anything else
// happens.
func TestOnlyAPhoneIDOfTheRightShapeIsAccepted(t *testing.T) {
	base := newTestServer(t)
	for _, id := range []string{
		"",
		"short",
		"0123456789abcdeg",                      // g is not hex
		"0123456789ABCDEF0123456789ABCDEF",      // upper case is not the shape
		strings.Repeat("a", 65),                 // longer than anything needs
		"0123456789abcdef0123456789abcdef/../x", // a path, not an id
	} {
		res, err := http.Get(base + "/ws?p=" + url.QueryEscape(id))
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		res.Body.Close()
		if res.StatusCode == http.StatusSwitchingProtocols {
			t.Errorf("%q was accepted as a phone id", id)
		}
	}
	if !validPhoneID(testPhone) {
		t.Error("a plain hex id of the right length was refused")
	}
}

// Relaying bytes nobody has looked at is how a server ends up forwarding
// whatever anyone sends, so a malformed packet is dropped and counted, and the
// connection carries on.
func TestMalformedAudioIsDroppedAndCounted(t *testing.T) {
	base := newTestServer(t)
	c := dial(t, base, "/ws?p="+testPhone)
	c.expect("hello")

	// TOC 0x79 is frame count code 1: two frames of equal size, so the
	// remaining payload must be even. Three bytes cannot be split in two.
	c.write(ws.OpBinary, []byte{0x01, 0, 0, 0, 1, 0x79, 0xaa, 0xbb, 0xcc})
	// A type the protocol has no codec for.
	c.write(ws.OpBinary, []byte{0x09, 0, 0, 0, 2, 0x11})
	// A frame with a header and nothing behind it.
	c.write(ws.OpBinary, []byte{0x01, 0, 0, 0, 3})
	// And a good one behind them, which proves the connection survived.
	c.write(ws.OpBinary, audioFrame(4, 0x11, 0x22))

	// The connection is still there and still answering.
	c.say(map[string]any{"type": "accounts", "config": ""})
	c.expect("accounts")

	deadline := time.Now().Add(3 * time.Second)
	for {
		stats := getStats(t, base)
		if len(stats.Phones) == 1 && stats.Phones[0].Invalid == 3 && stats.Phones[0].RxPackets == 1 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the server counted %+v", stats.Phones)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

type statsBody struct {
	Phones []struct {
		ID        string `json:"id"`
		Open      bool   `json:"open"`
		RxPackets uint64 `json:"rxPackets"`
		Invalid   uint64 `json:"invalid"`
	} `json:"phones"`
	Push struct {
		Phones        int `json:"phones"`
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

// An account line that does not read comes back as an account with the reason
// on it, over the same socket, without anything else having to happen.
func TestAnAccountLineIsReadOverTheSocket(t *testing.T) {
	base := newTestServer(t)
	c := dial(t, base, "/ws?p="+testPhone)
	c.expect("hello")

	c.say(map[string]any{"type": "accounts", "config": "not an address"})
	got := c.expect("accounts")
	list, _ := got["list"].([]any)
	if len(list) != 1 {
		t.Fatalf("the list came back as %v", got["list"])
	}
	first, _ := list[0].(map[string]any)
	if first["state"] != "unreadable" || first["detail"] == "" {
		t.Errorf("the line was reported as %v", first)
	}
}

// There is one address for the telephone and nothing in it: which phone this
// browser is stays in the browser, so there is no URL to share or bookmark.
func TestTheRootIsThePhone(t *testing.T) {
	base := newTestServer(t)
	res, err := noRedirect().Get(base + "/")
	if err != nil {
		t.Fatalf("get /: %v", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("/ returned %d, want the page itself", res.StatusCode)
	}
	if got := res.Header.Get("Cache-Control"); got != "no-store" {
		t.Errorf("the page is cached as %q", got)
	}
	body, _ := io.ReadAll(res.Body)
	if !strings.Contains(string(body), "<!doctype html>") {
		t.Errorf("/ served %q", body)
	}
}

func noRedirect() *http.Client {
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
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

	body := `{"phone":"` + testPhone + `","subscription":` + subscriptionJSON + `}`
	if res := postJSON(t, base+"/api/push/subscribe", origin, body); res.StatusCode != http.StatusNoContent {
		t.Fatalf("subscribing returned %d, want 204", res.StatusCode)
	}
	if !ringer.Subscribed(testPhone) {
		t.Fatal("the subscription was accepted but not kept")
	}

	// Twice is what a browser does, once per visit, and it must not pile up.
	postJSON(t, base+"/api/push/subscribe", origin, body)
	if got := len(ringer.Store().List(testPhone)); got != 1 {
		t.Errorf("subscribing twice left %d subscriptions", got)
	}

	// The site the browser was on becomes the contact address in the token,
	// so it has to survive being stored.
	if got := ringer.Store().List(testPhone)[0].Origin; got != origin {
		t.Errorf("the origin was recorded as %q, want %q", got, origin)
	}

	drop := `{"phone":"` + testPhone + `","endpoint":"https://push.example.net/push/JzLQ3raZJfFBR0aqvOMsLrt54w4rJUsV"}`
	if res := postJSON(t, base+"/api/push/unsubscribe", origin, drop); res.StatusCode != http.StatusNoContent {
		t.Fatalf("unsubscribing returned %d, want 204", res.StatusCode)
	}
	if ringer.Subscribed(testPhone) {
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
		{"another site", "https://evil.example", `{"phone":"` + testPhone + `","subscription":` + subscriptionJSON + `}`, http.StatusForbidden},
		{"not a phone", base, `{"phone":"nonsense","subscription":` + subscriptionJSON + `}`, http.StatusNotFound},
		{"not json", base, `{`, http.StatusBadRequest},
		{"http endpoint", base, `{"phone":"` + testPhone + `","subscription":{"endpoint":"http://push.example.net/x","keys":{"p256dh":"BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4","auth":"BTBZMqHH6r4Tts7J_aSIgg"}}}`, http.StatusBadRequest},
		{"keys that are not keys", base, `{"phone":"` + testPhone + `","subscription":{"endpoint":"https://push.example.net/x","keys":{"p256dh":"AAAA","auth":"AAAA"}}}`, http.StatusBadRequest},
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
	huge := `{"phone":"` + testPhone + `","subscription":"` + strings.Repeat("x", 8<<10) + `"}`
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
		`{"phone":"`+testPhone+`","subscription":`+subscriptionJSON+`}`)

	stats := getStats(t, base)
	if stats.Push.Phones != 1 || stats.Push.Subscriptions != 1 {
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

	first := newRinger(pushConfig{path: path, maxPhones: 8, ttl: 30 * time.Second}, quiet)
	if first == nil {
		t.Fatal("no ringer from a writable path")
	}
	second := newRinger(pushConfig{path: path, maxPhones: 8, ttl: 30 * time.Second}, quiet)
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
	res := postJSON(t, base+"/api/push/test", base, `{"phone":"`+testPhone+`"}`)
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
	ringer.Store().Add(testPhone, sub)

	res = postJSON(t, base+"/api/push/test", base, `{"phone":"`+testPhone+`"}`)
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
		`{"phone":"`+testPhone+`"}`); res.StatusCode != http.StatusForbidden {
		t.Errorf("a cross origin test returned %d", res.StatusCode)
	}
	if res := postJSON(t, base+"/api/push/test", base,
		`{"phone":"nonsense"}`); res.StatusCode != http.StatusNotFound {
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

// The service worker must never be served stale: a browser goes on running the
// copy it has until it fetches a different one, and a handset can sit on a
// worker from a deploy ago, ringing for nobody.
func TestTheWorkerIsNotCached(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	assets := fstest.MapFS{
		"index.html": {Data: []byte("<!doctype html>")},
		"sw.js":      {Data: []byte("// worker")},
	}
	mux := routes(serverDeps{
		phones:   phone.New(phone.Config{Logger: quiet}),
		upgrader: &ws.Upgrader{},
		webFS:    assets,
		page:     []byte("<!doctype html>"),
		build:    buildStamp(assets),
		log:      quiet,
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	res, err := http.Get(srv.URL + "/sw.js")
	if err != nil {
		t.Fatalf("get worker: %v", err)
	}
	defer res.Body.Close()
	if got := res.Header.Get("Cache-Control"); got != "no-cache" {
		t.Errorf("the worker is cached as %q", got)
	}
}

// A restart is what the state file is for. A browser configures an account and
// subscribes; what the server was holding is written down; and a server with
// nothing but that file puts it all back, without the browser having said a
// word. That is the difference between a telephone and one that works until
// the next deploy.
func TestStateSurvivesARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))

	// Port 9 is discard, so this registers nowhere and stays "registering".
	// Where the account went is not the question; whether it comes back is.
	const config = `"Front desk" <sip:1001:secret@127.0.0.1:9>`

	base, ringer, phones := newServer(t, newRingerFor(t))
	postJSON(t, base+"/api/push/subscribe", base,
		`{"phone":"`+testPhone+`","subscription":`+subscriptionJSON+`}`)

	c := dial(t, base, "/ws?p="+testPhone)
	c.expect("hello")
	c.say(map[string]any{"type": "accounts", "config": config})
	c.expect("accounts")

	f := openStateAt(t, path)
	c1, err := collect(phones, ringer, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Save(c1); err != nil {
		t.Fatalf("save: %v", err)
	}

	// The account is in it, password and all, and none of it is in plain
	// sight. That is the whole arrangement, and worth a test at this level
	// rather than only inside the package that does it.
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "secret") || strings.Contains(string(raw), "sip:") {
		t.Error("the state file has the account in it in plain sight")
	}

	// A second server, with nothing but the file.
	next := phone.New(phone.Config{
		Audio:   phone.AudioConfig{SampleRate: 48000, Channels: 1, FrameMs: 20, Bitrate: 16000},
		RTPLow:  42400,
		RTPHigh: 42420,
		Park:    time.Hour,
		Pusher:  ringer,
		Logger:  quiet,
	})
	t.Cleanup(next.Shutdown)

	restore(loaded(t, f), next, ringer, quiet)

	got := next.Snapshot()
	if len(got) != 1 {
		t.Fatalf("after the restart the server holds %d phones", len(got))
	}
	if len(got[0].Accounts) != 1 || got[0].Accounts[0].Name != "Front desk" {
		t.Errorf("the account came back as %+v", got[0].Accounts)
	}
	if got[0].Open {
		t.Error("it came back with a browser attached, which there is not")
	}
}

// A phone with nothing to notify is not brought back, because a registration
// held for a browser that cannot be woken only means a caller waiting on a
// telephone that is never going to ring. It is the rule a page closing already
// goes through, and a restart should look like nothing happened.
func TestAPhoneWithNoSubscriptionIsNotBroughtBack(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))

	f := openStateAt(t, path)
	if err := f.Save(state.Contents{Phones: []state.Phone{{
		ID:       testPhone,
		Accounts: `"Front desk" <sip:1001:secret@127.0.0.1:9>`,
		Seen:     time.Now(),
	}}}); err != nil {
		t.Fatal(err)
	}

	next := phone.New(phone.Config{
		RTPLow: 42440, RTPHigh: 42460, Park: time.Hour,
		Pusher: newRingerFor(t), Logger: quiet,
	})
	t.Cleanup(next.Shutdown)
	restore(loaded(t, f), next, newRingerFor(t), quiet)

	if got := next.Snapshot(); len(got) != 0 {
		t.Errorf("it came back anyway: %+v", got)
	}
}

// loaded is what a server without a switchboard finds in the file.
func loaded(t *testing.T, f *state.File) []state.Phone {
	t.Helper()
	saved, err := load(f, false, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return saved.Phones
}

// openStateAt is a state file under a key of the test's own, so nothing here
// depends on what the environment happens to be holding.
func openStateAt(t *testing.T, path string) *state.File {
	t.Helper()
	key := make([]byte, state.KeySize)
	for i := range key {
		key[i] = byte(i)
	}
	f, err := state.Open(path, key, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("open state: %v", err)
	}
	return f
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

// A state file this build cannot read is nearly always one a later build
// wrote. Writing over it would mean that going back to an older binary for an
// afternoon destroyed what the newer one was holding, so it is moved aside
// instead and the old one is still there to go back to.
func TestAnUnreadableStateFileIsMovedAsideNotOverwritten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))

	const fromTheFuture = `{"version":99,"phones":[{"id":"whatever"}]}`
	if err := os.WriteFile(path, []byte(fromTheFuture), 0o600); err != nil {
		t.Fatal(err)
	}

	f := openStateAt(t, path)
	next := phone.New(phone.Config{RTPLow: 42480, RTPHigh: 42500, Logger: quiet})
	t.Cleanup(next.Shutdown)
	restore(loaded(t, f), next, nil, quiet)

	// The one this build wrote over the top of it would have been empty.
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the unreadable file is still in the way: %v", err)
	}
	kept, err := os.ReadFile(path + ".unreadable")
	if err != nil {
		t.Fatalf("it was not moved aside: %v", err)
	}
	if string(kept) != fromTheFuture {
		t.Errorf("what was moved aside is not what was there: %s", kept)
	}
	// And the file it could not read left nothing behind in the server.
	if got := next.Snapshot(); len(got) != 0 {
		t.Errorf("it restored something out of a file it could not read: %+v", got)
	}
}

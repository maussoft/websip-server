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

	"github.com/mevdschee/websocket-audio-server/internal/hub"
	"github.com/mevdschee/websocket-audio-server/internal/push"
	"github.com/mevdschee/websocket-audio-server/internal/ws"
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
	for i := 0; i < 10; i++ {
		m := c.readJSON()
		if m["type"] == typ {
			return m
		}
	}
	c.t.Fatalf("never saw a %q message", typ)
	return nil
}

// expectBinary reads frames until an audio frame arrives, so control messages
// arriving in between do not confuse the audio assertions.
func (c *client) expectBinary() []byte {
	c.t.Helper()
	for i := 0; i < 10; i++ {
		op, payload, err := c.readFrame()
		if err != nil {
			c.t.Fatalf("read: %v", err)
		}
		if op == ws.OpBinary {
			return payload
		}
		if op != ws.OpText {
			c.t.Fatalf("unexpected opcode %#x while waiting for audio", op)
		}
	}
	c.t.Fatal("no audio frame arrived")
	return nil
}

func newTestServer(t *testing.T) string {
	base, _ := newServer(t, nil)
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
	return newServer(t, ringer)
}

func newServer(t *testing.T, ringer *push.Ringer) (string, *push.Ringer) {
	t.Helper()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	if testing.Verbose() {
		quiet = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	h := hub.New(hub.Config{
		Audio:        hub.AudioConfig{SampleRate: 48000, Channels: 1, FrameMs: 20, Bitrate: 24000},
		PingInterval: time.Hour,
		Logger:       quiet,
	})
	if ringer != nil {
		h.SetRinger(ringer)
	}
	assets := fstest.MapFS{"call.html": {Data: []byte("<!doctype html>")}}
	mux := routes(serverDeps{
		hub:      h,
		upgrader: &ws.Upgrader{MaxMessageSize: 8 << 10, ReadTimeout: 10 * time.Second, WriteTimeout: 5 * time.Second},
		webFS:    assets,
		callPage: []byte("<!doctype html>"),
		ringer:   ringer,
		build:    buildStamp(assets),
		log:      quiet,
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL, ringer
}

// audioFrame builds a relayable message: the five byte header plus a valid
// Opus packet. TOC 0x78 is config 15, one mono 20 ms fullband hybrid frame.
func audioFrame(seq uint32, payload ...byte) []byte {
	msg := make([]byte, 5, 5+1+len(payload))
	msg[0] = 0x01
	binary.BigEndian.PutUint32(msg[1:], seq)
	msg = append(msg, 0x78)
	return append(msg, payload...)
}

func TestAudioIsRelayedToTheOtherParty(t *testing.T) {
	base := newTestServer(t)
	room := newRoomID()

	alice := dial(t, base, "/ws/"+room)
	hello := alice.expect("hello")
	if hello["room"] != room {
		t.Fatalf("hello names room %v, want %v", hello["room"], room)
	}
	if hello["peer"] != nil {
		t.Fatalf("first party should be alone, got peer %v", hello["peer"])
	}

	bob := dial(t, base, "/ws/"+room)
	bobHello := bob.expect("hello")
	if bobHello["peer"] == nil {
		t.Fatal("second party should see the first")
	}
	if got := alice.expect("peer-join"); got["peer"] != bobHello["self"] {
		t.Fatalf("peer-join names %v, want %v", got["peer"], bobHello["self"])
	}

	sent := audioFrame(7, 0xde, 0xad, 0xbe, 0xef)
	alice.write(ws.OpBinary, sent)

	if got := bob.expectBinary(); string(got) != string(sent) {
		t.Fatalf("relayed %x, want %x", got, sent)
	}
}

func TestMalformedOpusIsNotRelayed(t *testing.T) {
	base := newTestServer(t)
	room := newRoomID()

	alice := dial(t, base, "/ws/"+room)
	alice.expect("hello")
	bob := dial(t, base, "/ws/"+room)
	bob.expect("hello")
	alice.expect("peer-join")

	// TOC 0x79 is frame count code 1: two frames of equal size, so the
	// remaining payload must be even. Three bytes cannot be split in two.
	bad := []byte{0x01, 0, 0, 0, 1, 0x79, 0xaa, 0xbb, 0xcc}
	alice.write(ws.OpBinary, bad)

	// A good packet behind it proves the connection survived and that only the
	// malformed one was dropped.
	good := audioFrame(2, 0x11, 0x22)
	alice.write(ws.OpBinary, good)

	if got := bob.expectBinary(); string(got) != string(good) {
		t.Fatalf("bob received %x, want the valid packet %x", got, good)
	}
}

func TestThirdPartyIsRefused(t *testing.T) {
	base := newTestServer(t)
	room := newRoomID()

	alice := dial(t, base, "/ws/"+room)
	alice.expect("hello")
	bob := dial(t, base, "/ws/"+room)
	bob.expect("hello")

	carol := dial(t, base, "/ws/"+room)
	msg := carol.expect("error")
	if msg["code"] != "room_full" {
		t.Fatalf("third party got %v, want room_full", msg["code"])
	}

	op, payload, err := carol.readFrame()
	if err != nil {
		t.Fatalf("expected a close frame: %v", err)
	}
	if op != 0x8 {
		t.Fatalf("expected close frame, got opcode %#x", op)
	}
	if code := binary.BigEndian.Uint16(payload); code != ws.CloseRoomFull {
		t.Fatalf("closed with %d, want %d", code, ws.CloseRoomFull)
	}
}

func TestFirstPartyOwnsTheLine(t *testing.T) {
	base := newTestServer(t)
	room := newRoomID()

	alice := dial(t, base, "/ws/"+room)
	if hello := alice.expect("hello"); hello["first"] != true {
		t.Fatalf("the first party got first=%v, want true", hello["first"])
	}

	bob := dial(t, base, "/ws/"+room)
	if hello := bob.expect("hello"); hello["first"] != false {
		t.Fatalf("the second party got first=%v, want false", hello["first"])
	}
}

func TestLineOwnershipMovesWhenTheFirstPartyLeaves(t *testing.T) {
	base := newTestServer(t)
	room := newRoomID()

	alice := dial(t, base, "/ws/"+room)
	alice.expect("hello")
	bob := dial(t, base, "/ws/"+room)
	bob.expect("hello")
	alice.expect("peer-join")

	alice.conn.Close()
	bob.expect("peer-leave")
	if msg := bob.expect("role"); msg["first"] != true {
		t.Fatalf("the remaining party got first=%v, want true", msg["first"])
	}

	// And a newcomer is now the second party, not the first.
	carol := dial(t, base, "/ws/"+room)
	if hello := carol.expect("hello"); hello["first"] != false {
		t.Fatalf("the newcomer got first=%v, want false", hello["first"])
	}
}

func TestAReturningPartyReclaimsItsOwnSlot(t *testing.T) {
	base := newTestServer(t)
	room := newRoomID()
	const aliceToken = "a1b2c3d4e5f60718"

	alice := dial(t, base, "/ws/"+room+"?s="+aliceToken)
	alice.expect("hello")
	bob := dial(t, base, "/ws/"+room+"?s=00112233445566ff")
	bob.expect("hello")
	alice.expect("peer-join")

	// Alice's phone moved from wifi to mobile data. Her old connection is
	// still open as far as the server can tell, so a room that only counted
	// its occupants would turn her away as a third party.
	again := dial(t, base, "/ws/"+room+"?s="+aliceToken)
	hello := again.expect("hello")
	if hello["first"] != true {
		t.Errorf("the returning party got first=%v, want the role it had", hello["first"])
	}
	if hello["peer"] == nil {
		t.Error("the returning party should still see the other one")
	}

	// The connection she left behind is closed out rather than left to rot.
	alice.conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		op, _, err := alice.readFrame()
		if err != nil || op == 0x8 {
			break
		}
	}

	// And the other party was never told that anybody left, because nobody did.
	bob.conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	for {
		op, payload, err := bob.readFrame()
		if err != nil {
			break
		}
		if op != ws.OpText {
			continue
		}
		var msg map[string]any
		if json.Unmarshal(payload, &msg) == nil && msg["type"] == "peer-leave" {
			t.Fatal("the other party was told somebody left, but nobody did")
		}
	}
}

func TestPeerLeaveIsAnnounced(t *testing.T) {
	base := newTestServer(t)
	room := newRoomID()

	alice := dial(t, base, "/ws/"+room)
	alice.expect("hello")
	bob := dial(t, base, "/ws/"+room)
	bob.expect("hello")
	alice.expect("peer-join")

	bob.conn.Close()
	if msg := alice.expect("peer-leave"); msg["peer"] == nil {
		t.Fatal("peer-leave should name the party that left")
	}
}

func TestMuteStateReachesTheOtherParty(t *testing.T) {
	base := newTestServer(t)
	room := newRoomID()

	alice := dial(t, base, "/ws/"+room)
	alice.expect("hello")
	bob := dial(t, base, "/ws/"+room)
	bob.expect("hello")
	alice.expect("peer-join")

	bob.write(ws.OpText, []byte(`{"type":"state","muted":true,"active":true}`))
	msg := alice.expect("peer-state")
	if msg["muted"] != true {
		t.Fatalf("alice saw muted=%v, want true", msg["muted"])
	}
	if msg["active"] != true {
		t.Fatalf("alice saw active=%v, want true", msg["active"])
	}
}

func TestSeparateRoomsDoNotMix(t *testing.T) {
	base := newTestServer(t)

	alice := dial(t, base, "/ws/"+newRoomID())
	alice.expect("hello")
	bob := dial(t, base, "/ws/"+newRoomID())
	bob.expect("hello")

	alice.write(ws.OpBinary, audioFrame(1, 0x42))

	// Nothing should reach an unrelated room.
	bob.conn.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
	if op, payload, err := bob.readFrame(); err == nil {
		t.Fatalf("bob received opcode %#x %x from another room", op, payload)
	}
}

func TestNewRoomIDIsAcceptedAndOthersAreNot(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 500; i++ {
		id := newRoomID()
		if !validRoomID(id) {
			t.Fatalf("generated id %q fails its own validator", id)
		}
		if seen[id] {
			t.Fatalf("generated a duplicate id %q", id)
		}
		seen[id] = true
	}
	for _, bad := range []string{"", "short", "k7f3-9q2m-x4b", "k7f3_9q2m_x4bt",
		"K7F3-9Q2M-X4BT", "k7f3-9q2m-x4bti", "../../etc/passwd", "k7f3-9q2m-x4b0"} {
		if validRoomID(bad) {
			t.Errorf("validator accepted %q", bad)
		}
	}
}

func TestCallURLsAreMintedAndServed(t *testing.T) {
	base := newTestServer(t)
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}

	resp, err := c.Get(base + "/new")
	if err != nil {
		t.Fatalf("get /new: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("/new returned %d, want 303", resp.StatusCode)
	}
	loc := resp.Header.Get("Location")
	target, err := url.Parse(loc)
	if err != nil {
		t.Fatalf("/new redirected to %q: %v", loc, err)
	}
	id := strings.TrimPrefix(target.Path, "/c/")
	if !validRoomID(id) {
		t.Fatalf("/new redirected to %q, which is not a call URL", loc)
	}
	// The mark is what tells the page this call is its own rather than one it
	// was sent, which is the difference between a telephone with a number and
	// a telephone borrowing somebody else's.
	if target.Query().Get(mintedParam) != "1" {
		t.Errorf("/new redirected to %q without marking it as freshly minted", loc)
	}

	page, err := http.Get(base + loc)
	if err != nil {
		t.Fatalf("get %s: %v", loc, err)
	}
	defer page.Body.Close()
	if page.StatusCode != http.StatusOK {
		t.Fatalf("call page returned %d", page.StatusCode)
	}

	bad, err := http.Get(base + "/c/not-a-room")
	if err != nil {
		t.Fatalf("get bad room: %v", err)
	}
	defer bad.Body.Close()
	if bad.StatusCode != http.StatusNotFound {
		t.Fatalf("bogus call URL returned %d, want 404", bad.StatusCode)
	}

	// A QR code carrying a telephone line should also mint the room it is used
	// in, so the query has to survive the hop to the call page.
	hop, err := c.Get(base + "/new?sip=abc123&keep=1")
	if err != nil {
		t.Fatalf("get /new with a query: %v", err)
	}
	hop.Body.Close()
	to, err := url.Parse(hop.Header.Get("Location"))
	if err != nil {
		t.Fatalf("/new redirected to something unparseable: %v", err)
	}
	if q := to.Query(); q.Get("sip") != "abc123" || q.Get("keep") != "1" {
		t.Errorf("/new dropped the query, redirected to %q", to)
	}
}

// ------------------------------------------------------------------ push ----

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
	room := newRoomID()
	origin := base

	body := `{"room":"` + room + `","subscription":` + subscriptionJSON + `}`
	if res := postJSON(t, base+"/api/push/subscribe", origin, body); res.StatusCode != http.StatusNoContent {
		t.Fatalf("subscribing returned %d, want 204", res.StatusCode)
	}
	if !ringer.Subscribed(room) {
		t.Fatal("the subscription was accepted but not kept")
	}

	// Twice is what a browser does, once per visit, and it must not pile up.
	postJSON(t, base+"/api/push/subscribe", origin, body)
	if got := len(ringer.Store().List(room)); got != 1 {
		t.Errorf("subscribing twice left %d subscriptions", got)
	}

	// The site the browser was on becomes the contact address in the token,
	// so it has to survive being stored.
	if got := ringer.Store().List(room)[0].Origin; got != origin {
		t.Errorf("the origin was recorded as %q, want %q", got, origin)
	}

	drop := `{"room":"` + room + `","endpoint":"https://push.example.net/push/JzLQ3raZJfFBR0aqvOMsLrt54w4rJUsV"}`
	if res := postJSON(t, base+"/api/push/unsubscribe", origin, drop); res.StatusCode != http.StatusNoContent {
		t.Fatalf("unsubscribing returned %d, want 204", res.StatusCode)
	}
	if ringer.Subscribed(room) {
		t.Error("the subscription outlived the browser asking to be forgotten")
	}
}

func TestPushSubscribeRefusesTheRest(t *testing.T) {
	base, ringer := newPushServer(t)
	room := newRoomID()

	cases := []struct {
		name   string
		origin string
		body   string
		want   int
	}{
		{"another site", "https://evil.example", `{"room":"` + room + `","subscription":` + subscriptionJSON + `}`, http.StatusForbidden},
		{"not a room", base, `{"room":"nonsense","subscription":` + subscriptionJSON + `}`, http.StatusNotFound},
		{"not json", base, `{`, http.StatusBadRequest},
		{"http endpoint", base, `{"room":"` + room + `","subscription":{"endpoint":"http://push.example.net/x","keys":{"p256dh":"BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4","auth":"BTBZMqHH6r4Tts7J_aSIgg"}}}`, http.StatusBadRequest},
		{"keys that are not keys", base, `{"room":"` + room + `","subscription":{"endpoint":"https://push.example.net/x","keys":{"p256dh":"AAAA","auth":"AAAA"}}}`, http.StatusBadRequest},
	}
	for _, c := range cases {
		res := postJSON(t, base+"/api/push/subscribe", c.origin, c.body)
		if res.StatusCode != c.want {
			t.Errorf("%s returned %d, want %d", c.name, res.StatusCode, c.want)
		}
	}
	if rooms, subs := ringer.Store().Count(); rooms != 0 || subs != 0 {
		t.Errorf("the store took something anyway: %d rooms, %d subscriptions", rooms, subs)
	}

	// A body big enough to be an attack rather than a subscription.
	huge := `{"room":"` + room + `","subscription":"` + strings.Repeat("x", 8<<10) + `"}`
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
	room := newRoomID()
	postJSON(t, base+"/api/push/subscribe", base,
		`{"room":"`+room+`","subscription":`+subscriptionJSON+`}`)

	res, err := http.Get(base + "/api/stats")
	if err != nil {
		t.Fatalf("get stats: %v", err)
	}
	defer res.Body.Close()
	var stats struct {
		Push struct {
			Rooms         int `json:"rooms"`
			Subscriptions int `json:"subscriptions"`
		} `json:"push"`
	}
	if err := json.NewDecoder(res.Body).Decode(&stats); err != nil {
		t.Fatal(err)
	}
	if stats.Push.Rooms != 1 || stats.Push.Subscriptions != 1 {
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

	// And the server still serves, with the push routes simply not there.
	base := newTestServer(t)
	res, err := http.Get(base + "/new")
	if err != nil {
		t.Fatalf("get /new: %v", err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusSeeOther {
		t.Errorf("/new returned %d with no notifications", res.StatusCode)
	}
}

func TestNewRingerKeepsItsKey(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	path := filepath.Join(t.TempDir(), "vapid.key")

	first := newRinger(pushConfig{path: path, maxRooms: 8, ttl: 30 * time.Second}, quiet)
	if first == nil {
		t.Fatal("no ringer from a writable path")
	}
	second := newRinger(pushConfig{path: path, maxRooms: 8, ttl: 30 * time.Second}, quiet)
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
	room := newRoomID()

	// Nothing subscribed: the honest answer is that there was nowhere to send.
	res := postJSON(t, base+"/api/push/test", base, `{"room":"`+room+`"}`)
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
	// to the settings screen.
	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "the vapid key does not match this subscription", http.StatusForbidden)
	}))
	defer refusing.Close()

	var sub push.Subscription
	sub.Endpoint = refusing.URL + "/push/abc"
	sub.Keys.P256dh = "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4"
	sub.Keys.Auth = "BTBZMqHH6r4Tts7J_aSIgg"
	ringer.Store().Add(room, sub)

	res = postJSON(t, base+"/api/push/test", base, `{"room":"`+room+`"}`)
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
		`{"room":"`+room+`"}`); res.StatusCode != http.StatusForbidden {
		t.Errorf("a cross origin test returned %d", res.StatusCode)
	}
	if res := postJSON(t, base+"/api/push/test", base,
		`{"room":"nonsense"}`); res.StatusCode != http.StatusNotFound {
		t.Errorf("a test for a bogus room returned %d", res.StatusCode)
	}
}

// The build stamp exists so that "the deploy did not take" stops being a
// guess, so it has to change when the assets do and stay put when they do not.
func TestBuildStamp(t *testing.T) {
	one := fstest.MapFS{
		"call.html": {Data: []byte("<!doctype html>")},
		"app.js":    {Data: []byte("// one")},
	}
	same := fstest.MapFS{
		"app.js":    {Data: []byte("// one")},
		"call.html": {Data: []byte("<!doctype html>")},
	}
	other := fstest.MapFS{
		"call.html": {Data: []byte("<!doctype html>")},
		"app.js":    {Data: []byte("// two")},
	}
	if buildStamp(one) != buildStamp(same) {
		t.Error("the same assets hashed differently")
	}
	if buildStamp(one) == buildStamp(other) {
		t.Error("a changed asset did not change the build")
	}
	// A file added where there was none is a different build as well.
	added := fstest.MapFS{
		"call.html": {Data: []byte("<!doctype html>")},
		"app.js":    {Data: []byte("// one")},
		"sw.js":     {Data: []byte("// worker")},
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

// ------------------------------------- a call between two browsers ----------

// pushCatcher is a push service that records what it was sent.
type pushCatcher struct {
	url  string
	hits chan string
}

func newPushCatcher(t *testing.T) *pushCatcher {
	t.Helper()
	c := &pushCatcher{hits: make(chan string, 8)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		select {
		case c.hits <- r.URL.Path:
		default:
		}
	}))
	t.Cleanup(srv.Close)
	c.url = srv.URL
	return c
}

// subscribe registers one device against a room, and hands back the endpoint
// so a test can say which browser it belongs to.
func (c *pushCatcher) subscribe(t *testing.T, ringer *push.Ringer, room, name string) string {
	t.Helper()
	var sub push.Subscription
	sub.Endpoint = c.url + "/" + name
	sub.Keys.P256dh = "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4"
	sub.Keys.Auth = "BTBZMqHH6r4Tts7J_aSIgg"
	ringer.Store().Add(room, sub)
	return sub.Endpoint
}

func (c *pushCatcher) rang(t *testing.T, d time.Duration) string {
	t.Helper()
	select {
	case path := <-c.hits:
		return path
	case <-time.After(d):
		return ""
	}
}

// A call between two browsers has to reach a party whose page is shut, the
// same as a telephone call does. Nobody is in the room to relay to, so the
// notification is the only thing that can carry it.
func TestCallingAnEmptyRoomRingsTheOtherParty(t *testing.T) {
	base, ringer := newPushServer(t)
	room := newRoomID()
	catcher := newPushCatcher(t)
	catcher.subscribe(t, ringer, room, "away")

	caller := dial(t, base, "/ws/"+room)
	caller.expect("hello")
	caller.write(ws.OpText, []byte(`{"type":"state","active":true,"muted":false}`))
	caller.write(ws.OpText, []byte(`{"type":"ring"}`))

	if got := catcher.rang(t, 5*time.Second); got != "/away" {
		t.Fatalf("the party who is not here was rung at %q, want /away", got)
	}
}

// Going active is not the same as calling. Answering a ringing phone looks
// identical from here, and so does picking the handset up to dial a number
// down the telephone line, which must not set anybody's handset off.
func TestGoingActiveAloneDoesNotRingAnybody(t *testing.T) {
	base, ringer := newPushServer(t)
	room := newRoomID()
	catcher := newPushCatcher(t)
	catcher.subscribe(t, ringer, room, "away")

	caller := dial(t, base, "/ws/"+room)
	caller.expect("hello")
	caller.write(ws.OpText, []byte(`{"type":"state","active":true,"muted":false}`))

	if got := catcher.rang(t, 500*time.Millisecond); got != "" {
		t.Errorf("picking the handset up rang %q on its own", got)
	}
}

// The caller is subscribed to their own room like everybody else, and a
// telephone that notifies you about the call you are placing is worse than one
// that says nothing.
func TestTheCallerIsNotRungByTheirOwnCall(t *testing.T) {
	base, ringer := newPushServer(t)
	room := newRoomID()
	catcher := newPushCatcher(t)
	mine := catcher.subscribe(t, ringer, room, "mine")
	catcher.subscribe(t, ringer, room, "theirs")

	caller := dial(t, base, "/ws/"+room)
	caller.expect("hello")
	caller.write(ws.OpText, []byte(`{"type":"push","endpoint":"`+mine+`"}`))
	caller.write(ws.OpText, []byte(`{"type":"ring"}`))

	if got := catcher.rang(t, 5*time.Second); got != "/theirs" {
		t.Fatalf("rang %q, want only the other party at /theirs", got)
	}
	if got := catcher.rang(t, 500*time.Millisecond); got != "" {
		t.Errorf("the caller's own handset was rung at %q", got)
	}
}

// Answering is not calling. The party who picks up a ringing phone must not
// send a notification of their own back down the line.
func TestAnsweringDoesNotRingAnybody(t *testing.T) {
	base, ringer := newPushServer(t)
	room := newRoomID()
	catcher := newPushCatcher(t)
	catcher.subscribe(t, ringer, room, "somebody")

	caller := dial(t, base, "/ws/"+room)
	caller.expect("hello")
	caller.write(ws.OpText, []byte(`{"type":"state","active":true,"muted":false}`))
	caller.write(ws.OpText, []byte(`{"type":"ring"}`))
	if got := catcher.rang(t, 5*time.Second); got != "/somebody" {
		t.Fatalf("the call was not announced: %q", got)
	}

	// The other party arrives and picks up. Its page knows it is answering and
	// says nothing, and the server would refuse anyway with somebody already
	// on the line.
	answerer := dial(t, base, "/ws/"+room)
	answerer.expect("hello")
	answerer.write(ws.OpText, []byte(`{"type":"state","active":true,"muted":false}`))
	answerer.write(ws.OpText, []byte(`{"type":"ring"}`))
	if got := catcher.rang(t, 500*time.Millisecond); got != "" {
		t.Errorf("answering rang %q", got)
	}
}

// Anybody holding the call URL can ask for a room to be rung, so asking on a
// loop must not turn somebody's handset into a doorbell.
func TestRingingIsRateLimited(t *testing.T) {
	base, ringer := newPushServer(t)
	room := newRoomID()
	catcher := newPushCatcher(t)
	catcher.subscribe(t, ringer, room, "somebody")

	caller := dial(t, base, "/ws/"+room)
	caller.expect("hello")
	for i := 0; i < 5; i++ {
		caller.write(ws.OpText, []byte(`{"type":"ring"}`))
	}
	if got := catcher.rang(t, 5*time.Second); got != "/somebody" {
		t.Fatalf("the call was not announced: %q", got)
	}
	if got := catcher.rang(t, 500*time.Millisecond); got != "" {
		t.Errorf("asking again rang %q as well", got)
	}
}

// ----------------------------------------------- whose call is whose --------

// The app opens at the root, and the number it lands on has to be the same one
// every time or it is not a telephone. Which call that is lives in the browser
// beside the telephone account, so the root is a page that reads it rather
// than a redirect the server could not work out.
func TestTheRootIsTheLauncher(t *testing.T) {
	base := newLauncherServer(t)

	res, err := http.Get(base + "/")
	if err != nil {
		t.Fatalf("get /: %v", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("/ returned %d, want the launcher", res.StatusCode)
	}
	if got := res.Header.Get("Cache-Control"); got != "no-store" {
		t.Errorf("the launcher is cached: %q", got)
	}
	body, _ := io.ReadAll(res.Body)
	page := string(body)
	// It has to carry the same key the page writes, or the app opens on a
	// call nobody put there.
	if !strings.Contains(page, "websocket-audio-server.room") {
		t.Error("the launcher does not read where the call is kept")
	}
	if !strings.Contains(page, "/new") {
		t.Error("the launcher has no way to mint a first call")
	}
	// Nothing to fetch: it runs before anything else or it is pointless.
	if strings.Contains(page, "<script src") || strings.Contains(page, "stylesheet") {
		t.Error("the launcher waits for something to be fetched")
	}
}

// newLauncherServer is the test server with the real launcher page in its
// assets, since that is the thing under test.
func newLauncherServer(t *testing.T) string {
	t.Helper()
	page, err := os.ReadFile("web/start.html")
	if err != nil {
		t.Fatalf("read the launcher: %v", err)
	}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := hub.New(hub.Config{
		Audio:        hub.AudioConfig{SampleRate: 48000, Channels: 1, FrameMs: 20, Bitrate: 24000},
		PingInterval: time.Hour,
		Logger:       quiet,
	})
	assets := fstest.MapFS{
		"call.html":  {Data: []byte("<!doctype html>")},
		"start.html": {Data: page},
	}
	srv := httptest.NewServer(routes(serverDeps{
		hub:      h,
		upgrader: &ws.Upgrader{MaxMessageSize: 8 << 10, ReadTimeout: 10 * time.Second, WriteTimeout: 5 * time.Second},
		webFS:    assets,
		callPage: []byte("<!doctype html>"),
		build:    buildStamp(assets),
		log:      quiet,
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// Without the launcher there is still a server: an asset that went missing
// should not leave the front door answering with nothing at all.
func TestTheRootFallsBackToMintingOne(t *testing.T) {
	base := newTestServer(t)
	res, err := noRedirect().Get(base + "/")
	if err != nil {
		t.Fatalf("get /: %v", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusSeeOther {
		t.Fatalf("/ returned %d with no launcher, want 303", res.StatusCode)
	}
	if got := res.Header.Get("Location"); got != "/new" {
		t.Errorf("/ fell back to %q", got)
	}
}

// noRedirect is a client that reports a redirect rather than following it, so
// a test can look at the hop itself.
func noRedirect() *http.Client {
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
}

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
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/mevdschee/websocket-audio-server/internal/hub"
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
	mux := routes(serverDeps{
		hub:      h,
		upgrader: &ws.Upgrader{MaxMessageSize: 8 << 10, ReadTimeout: 10 * time.Second, WriteTimeout: 5 * time.Second},
		webFS:    fstest.MapFS{"call.html": {Data: []byte("<!doctype html>")}},
		callPage: []byte("<!doctype html>"),
		log:      quiet,
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL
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
	id := strings.TrimPrefix(loc, "/c/")
	if !validRoomID(id) {
		t.Fatalf("/new redirected to %q, which is not a call URL", loc)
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
	// in, so the query has to survive both hops to the call page.
	for _, from := range []string{"/", "/new"} {
		hop, err := c.Get(base + from + "?sip=abc123&keep=1")
		if err != nil {
			t.Fatalf("get %s with a query: %v", from, err)
		}
		hop.Body.Close()
		to := hop.Header.Get("Location")
		if !strings.HasSuffix(to, "?sip=abc123&keep=1") {
			t.Errorf("%s dropped the query, redirected to %q", from, to)
		}
	}
}

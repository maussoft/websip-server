package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/mevdschee/websip-server/internal/phone"
	"github.com/mevdschee/websip-server/internal/switchboard/sdp"
	"github.com/mevdschee/websip-server/internal/ws"
)

// testExchange starts a switchboard on a free port, keeping its state in dir.
// It listens on UDP and TCP on one number, and a number free on the first may
// be taken on the second, so it tries a few.
func testExchange(t *testing.T, dir string) *exchange {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if testing.Verbose() {
		log = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	var err error
	for i := 0; i < 10; i++ {
		var x *exchange
		x, err = startExchange(exchangeConfig{
			domain: "phones.test", addr: "127.0.0.1:0", mintRate: 10,
			opus: sdp.Options{PlaybackRate: 8000, Bitrate: 12000, FEC: true},
			path: filepath.Join(dir, "switchboard.json"), keyPath: filepath.Join(dir, "state.key"),
		}, log)
		if err == nil {
			return x
		}
	}
	t.Fatalf("switchboard: %v", err)
	return nil
}

func exchangeServer(t *testing.T, x *exchange, rtpLow int) (string, *phone.Manager) {
	t.Helper()
	phones := phone.New(phone.Config{
		Audio:  phone.AudioConfig{SampleRate: 48000, Channels: 1, FrameMs: 20, Bitrate: 16000},
		RTPLow: rtpLow, RTPHigh: rtpLow + 40, PingInterval: time.Hour,
		Minter: x.minter, Logger: x.log,
	})
	srv := httptest.NewServer(routes(serverDeps{
		phones:   phones,
		upgrader: &ws.Upgrader{MaxMessageSize: 8 << 10, ReadTimeout: 10 * time.Second, WriteTimeout: 5 * time.Second},
		webFS:    fstest.MapFS{}, board: x, log: x.log,
	}))
	t.Cleanup(srv.Close)
	return srv.URL, phones
}

// until reads control messages until one satisfies want.
func (c *client) until(what string, want func(map[string]any) bool) map[string]any {
	c.t.Helper()
	for {
		op, payload, err := c.readFrame()
		if err != nil {
			c.t.Fatalf("waiting for %s: %v", what, err)
		}
		var m map[string]any
		if op == 1 && json.Unmarshal(payload, &m) == nil && want(m) {
			return m
		}
	}
}

func callIs(state string) func(map[string]any) bool {
	return func(m map[string]any) bool { return m["type"] == "call" && m["state"] == state }
}

// newcomer opens a page with nothing in it and comes back with a number.
func newcomer(t *testing.T, base, id string) (c *client, number, line string) {
	t.Helper()
	c = dial(t, base, "/ws?p="+id)
	c.expect("hello")
	c.say(map[string]any{"type": "accounts", "config": ""})
	got := c.until("an account", func(m map[string]any) bool { return m["type"] == "config" })
	line, _ = got["text"].(string)
	found := regexp.MustCompile(`<sip:(\d{6}):`).FindStringSubmatch(line)
	if found == nil {
		t.Fatalf("no number in %q", line)
	}
	c.registered()
	return c, found[1], line
}

func (c *client) registered() {
	c.t.Helper()
	c.until("a registration", func(m map[string]any) bool {
		list, _ := m["list"].([]any)
		if m["type"] != "accounts" || len(list) == 0 {
			return false
		}
		a, _ := list[0].(map[string]any)
		return a["state"] == "registered"
	})
}

const otherPhone = "fedcba9876543210fedcba9876543210"

// The whole program in one test: two browsers that have never been here are
// each given a number, and one calls the other.
func TestTwoNewcomersCanCallEachOther(t *testing.T) {
	x := testExchange(t, t.TempDir())
	base, phones := exchangeServer(t, x, 42500)
	t.Cleanup(x.stop)
	t.Cleanup(phones.Shutdown)

	alice, aliceNumber, _ := newcomer(t, base, testPhone)
	bob, bobNumber, _ := newcomer(t, base, otherPhone)

	alice.say(map[string]any{"type": "dial", "account": "0", "target": bobNumber})
	ringing := bob.until("the call to arrive", callIs("incoming"))
	if ringing["number"] != aliceNumber {
		t.Errorf("the call came from %v, want %s", ringing["number"], aliceNumber)
	}
	bob.say(map[string]any{"type": "answer"})
	bob.until("the answer to take", callIs("up"))
	if up := alice.until("the call to be up", callIs("up")); up["codec"] != "opus" {
		t.Errorf("the codec is %v, want opus", up["codec"])
	}

	alice.write(2, audioFrame(1, 0x01, 0x02, 0x03))
	for {
		op, payload, err := bob.readFrame()
		if err != nil {
			t.Fatalf("waiting for audio: %v", err)
		}
		if op == 2 && len(payload) > 5 {
			break
		}
	}

	res, err := http.Get(base + "/api/stats")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var stats struct {
		Switchboard map[string]int `json:"switchboard"`
	}
	json.NewDecoder(res.Body).Decode(&stats)
	if s := stats.Switchboard; s["accounts"] != 2 || s["registrations"] != 2 || s["calls"] != 1 {
		t.Errorf("stats say %v", s)
	}
}

// An account outlives the process, and a phone stopping says goodbye to the
// switchboard while there is still one to hear it.
func TestAnAccountSurvivesARestartOfEverything(t *testing.T) {
	dir := t.TempDir()
	x := testExchange(t, dir)
	base, phones := exchangeServer(t, x, 42550)
	_, number, _ := newcomer(t, base, testPhone)

	phones.Shutdown()
	if n := x.board.Registrar().Count(); n != 0 {
		t.Errorf("%d registrations left after the phones were shut down", n)
	}
	x.stop()

	raw, err := os.ReadFile(filepath.Join(dir, "switchboard.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), number) {
		t.Error("the file has a number in it in plain sight")
	}

	x = testExchange(t, dir)
	base, phones = exchangeServer(t, x, 42600)
	t.Cleanup(x.stop)
	t.Cleanup(phones.Shutdown)
	u, ok := x.users.Lookup(number)
	if !ok {
		t.Fatalf("%s did not survive the restart", number)
	}
	// The port is a new one in this test, so the line is written afresh. The
	// number and the password are the ones from before.
	advert := x.tp.Advertise()
	c := dial(t, base, "/ws?p="+testPhone)
	c.expect("hello")
	c.say(map[string]any{"type": "accounts",
		"config": u.AccountLine("phones.test", "udp", "sip:"+advert.HostPort(), 300)})
	c.registered()
}

func TestAPortInUseIsAnErrorRatherThanASilentSwitchboard(t *testing.T) {
	taken, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	dir := t.TempDir()
	x, err := startExchange(exchangeConfig{
		domain: "phones.test", addr: taken.LocalAddr().String(),
		opus: sdp.Options{Bitrate: 12000},
		path: filepath.Join(dir, "switchboard.json"), keyPath: filepath.Join(dir, "state.key"),
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil {
		x.stop()
		t.Fatal("started on a port somebody else has")
	}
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

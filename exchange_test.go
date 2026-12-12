package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"testing/fstest"
	"time"

	"github.com/mevdschee/websip-server/internal/phone"
	"github.com/mevdschee/websip-server/internal/state"
	"github.com/mevdschee/websip-server/internal/switchboard/sdp"
	"github.com/mevdschee/websip-server/internal/ws"
)

func testLog() *slog.Logger {
	if testing.Verbose() {
		return slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func testConfig() exchangeConfig {
	return exchangeConfig{
		domain: "phones.test", addr: "127.0.0.1:0", mintRate: 10,
		opus: sdp.Options{PlaybackRate: 8000, Bitrate: 12000, FEC: true},
	}
}

// testExchange starts a switchboard on a free port. It listens on UDP and TCP
// on one number, and a number free on the first may be taken on the second, so
// it tries a few.
func testExchange(t *testing.T, cfg exchangeConfig) *exchange {
	t.Helper()
	var err error
	for i := 0; i < 10; i++ {
		var x *exchange
		if x, err = startExchange(cfg, testLog()); err == nil {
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
	x := testExchange(t, testConfig())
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
// switchboard while there is still one to hear it. What was handed out is on
// disk before the browser has it, so this holds for a crash as well.
func TestAnAccountSurvivesARestartOfEverything(t *testing.T) {
	f := openStateAt(t, filepath.Join(t.TempDir(), "state.json"))
	var x *exchange
	var phones *phone.Manager
	cfg := testConfig()
	cfg.save = func() error {
		c, err := collect(phones, nil, x, nil)
		if err != nil {
			return err
		}
		return f.Save(c)
	}
	x = testExchange(t, cfg)
	base, m := exchangeServer(t, x, 42550)
	phones = m
	_, number, _ := newcomer(t, base, testPhone)

	// From here on nothing is saved: this is the crash.
	phones.Shutdown()
	if n := x.board.Registrar().Count(); n != 0 {
		t.Errorf("%d registrations left after the phones were shut down", n)
	}
	x.stop()

	saved, err := load(f, true, testLog())
	if err != nil {
		t.Fatal(err)
	}
	// The phones are left out: that they hold an account here is the next
	// test's business.
	next := testConfig()
	next.saved.Switchboard = saved.Switchboard
	x = testExchange(t, next)
	base, phones = exchangeServer(t, x, 42600)
	t.Cleanup(x.stop)
	t.Cleanup(phones.Shutdown)
	u, ok := x.users.Lookup(number)
	if !ok {
		t.Fatalf("%s did not survive the restart", number)
	}
	// The port is a new one in this test, so the line is written afresh. The
	// number and the password are the ones from before.
	c := dial(t, base, "/ws?p="+testPhone)
	c.expect("hello")
	c.say(map[string]any{"type": "accounts",
		"config": u.AccountLine("phones.test", "udp", "sip:"+x.tp.Advertise().HostPort(), 300)})
	c.registered()
}

func TestAnAccountThatCannotBeSavedIsNotHandedOut(t *testing.T) {
	cfg := testConfig()
	cfg.save = func() error { return errors.New("disk full") }
	x := testExchange(t, cfg)
	defer x.stop()
	if line, err := x.minter.Mint(context.Background(), "", "192.0.2.1"); err == nil {
		t.Errorf("handed out %q", line)
	}
	if n := x.users.Count(); n != 0 {
		t.Errorf("%d accounts are left behind", n)
	}
}

// Without a switchboard of our own the accounts in the file are not ours to
// lose either.
func TestAccountsAreCarriedThroughByAServerThatDoesNotUseThem(t *testing.T) {
	_, _, phones := newServer(t, nil)
	idle := json.RawMessage(`{"users":[{"extension":"123456"}]}`)
	c, err := collect(phones, nil, nil, idle)
	if err != nil {
		t.Fatal(err)
	}
	if string(c.Switchboard) != string(idle) {
		t.Errorf("came back as %s", c.Switchboard)
	}
}

func TestAnUnreadableStateFileStopsAServerWithAccounts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	os.WriteFile(path, []byte("not ours"), 0o600)
	if _, err := load(openStateAt(t, path), true, testLog()); err == nil {
		t.Error("it carried on")
	}
	if b, _ := os.ReadFile(path); string(b) != "not ours" {
		t.Errorf("the file was touched: %q", b)
	}
}

// ------------------------------------------------- taking over the old one --

// oldServer writes what a websip-accounts server leaves behind.
func oldServer(t *testing.T, contents string) (dir string) {
	t.Helper()
	dir = t.TempDir()
	key := bytes.Repeat([]byte{7}, 32)
	block, _ := aes.NewCipher(key)
	aead, _ := cipher.NewGCM(block)
	magic, nonce := []byte("WSACCTSTA1"), make([]byte, 12)
	sealed := aead.Seal(append(append([]byte(nil), magic...), nonce...), nonce, []byte(contents), magic)
	os.WriteFile(filepath.Join(dir, "state.json"), sealed, 0o600)
	os.WriteFile(filepath.Join(dir, "state.key"), []byte(base64.StdEncoding.EncodeToString(key)+"\n"), 0o600)
	return dir
}

const oldAccounts = `{"version":1,"users":[
	{"extension":"482913","name":"Front desk","password":"hunter2hunter2","created":"2026-01-02T03:04:05Z"}]}`

func TestTheOldAccountsAreTakenOverOnce(t *testing.T) {
	cfg := testConfig()
	cfg.importFrom = oldServer(t, oldAccounts)
	before, _ := os.ReadFile(filepath.Join(cfg.importFrom, "state.json"))
	// A phone that already has the account is how it nearly always is.
	cfg.saved.Phones = []state.Phone{{Accounts: `<sip:482913:hunter2hunter2@phones.test>`}}

	x := testExchange(t, cfg)
	u, ok := x.users.Lookup("482913")
	if !ok || u.Password != "hunter2hunter2" || u.Name != "Front desk" {
		t.Fatalf("came over as %+v", u)
	}
	if after, _ := os.ReadFile(filepath.Join(cfg.importFrom, "state.json")); !bytes.Equal(before, after) {
		t.Error("the old file was changed")
	}

	// The flag is still in the unit file at the next start, and an account
	// deleted in between stays deleted.
	x.users.Delete("482913")
	section, err := x.snapshot()
	x.stop()
	if err != nil {
		t.Fatal(err)
	}
	cfg.saved.Switchboard = section
	x = testExchange(t, cfg)
	defer x.stop()
	if x.users.Count() != 0 {
		t.Error("the second start brought a deleted account back")
	}
}

func TestATakeOverThatIsNotCompleteDoesNotStart(t *testing.T) {
	for name, spoil := range map[string]func(cfg *exchangeConfig){
		"no file": func(c *exchangeConfig) { os.Remove(filepath.Join(c.importFrom, "state.json")) },
		"no key":  func(c *exchangeConfig) { os.Remove(filepath.Join(c.importFrom, "state.key")) },
		"the wrong key": func(c *exchangeConfig) {
			os.WriteFile(filepath.Join(c.importFrom, "state.key"),
				[]byte(base64.StdEncoding.EncodeToString(make([]byte, 32))), 0o600)
		},
		"a later version": func(c *exchangeConfig) { c.importFrom = oldServer(t, `{"version":2,"users":[]}`) },
		"an impossible account": func(c *exchangeConfig) {
			c.importFrom = oldServer(t, `{"version":1,"users":[{"extension":"12","password":"x"}]}`)
		},
		"a number already handed out here": func(c *exchangeConfig) {
			c.saved.Switchboard = json.RawMessage(`{"users":[{"extension":"482913","password":"other"}]}`)
		},
		"forgetting to": func(c *exchangeConfig) {
			c.importFrom = ""
			c.saved.Phones = []state.Phone{{Accounts: `<sip:482913:hunter2hunter2@phones.test>`}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(state.KeyEnv, "")
			cfg := testConfig()
			cfg.importFrom = oldServer(t, oldAccounts)
			spoil(&cfg)
			if _, err := accountsFrom(cfg, testLog()); err == nil {
				t.Error("it went ahead")
			} else {
				t.Log(err)
			}
		})
	}
}

func TestAPortInUseIsAnErrorRatherThanASilentSwitchboard(t *testing.T) {
	taken, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	cfg := testConfig()
	cfg.addr = taken.LocalAddr().String()
	x, err := startExchange(cfg, testLog())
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

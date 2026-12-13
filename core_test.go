package main

import (
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/mevdschee/websip-server/internal/core"
	"github.com/mevdschee/websip-server/internal/push"
	"github.com/mevdschee/websip-server/internal/state"
	"github.com/mevdschee/websip-server/internal/ws"
)

// postbox is everybody's mailbox.
type postbox struct{ codes sync.Map }

func (p *postbox) SendCode(to, code string) error { p.codes.Store(to, code); return nil }
func (p *postbox) SendChanged(_, _ string) error  { return nil }

var mailbox = &postbox{}

// join makes an account for somebody who has never been here.
func join(t *testing.T, base, device string) (*client, string) {
	t.Helper()
	c := dial(t, base, "/ws")
	c.expect("hello")
	email := device + "@example.com"
	c.say(map[string]any{"type": "email", "id": 1, "email": email, "device": device})
	c.told("ok")
	code, _ := mailbox.codes.Load(email)
	c.say(map[string]any{"type": "confirm", "id": 2, "email": email, "code": code, "device": device, "username": "u-" + device[:8]})
	return c, c.told("ok")["number"].(string)
}

func coreServer(t *testing.T, people *core.Accounts, ringer *push.Ringer) string {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := core.Config{Accounts: people, Mailer: mailbox, Log: log, MaxFile: 1 << 20}
	if ringer != nil {
		cfg.Notifier = ringer
	}
	hub := core.NewHub(cfg)
	srv := httptest.NewServer(routes(serverDeps{
		hub:      hub,
		files:    fileUpgrader(),
		upgrader: &ws.Upgrader{MaxMessageSize: maxControl, ReadTimeout: 10 * time.Second, WriteTimeout: 5 * time.Second},
		webFS:    fstest.MapFS{}, ringer: ringer, log: log,
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(hub.Close)
	return srv.URL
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

func (c *client) told(typ string) map[string]any {
	c.t.Helper()
	return c.until(typ, func(m map[string]any) bool { return m["type"] == typ })
}

// Two people who have never been here, over real sockets.
func TestACallOverRealSockets(t *testing.T) {
	base := coreServer(t, core.NewAccounts("100", 0, nil), nil)
	alice, aliceNumber := join(t, base, testDevice)
	bob, bobNumber := join(t, base, otherDevice)

	alice.say(map[string]any{"type": "call", "id": 2, "to": bobNumber})
	in := bob.told("incoming")
	if in["from"] != aliceNumber {
		t.Errorf("the call came from %v", in["from"])
	}
	bob.say(map[string]any{"type": "answer", "id": 2, "call": in["call"]})
	bob.until("the call", callState("up"))
	alice.until("the call", callState("up"))

	want := audioFrame(1, 1, 2, 3)
	alice.write(2, want)
	for {
		op, got, err := bob.readFrame()
		if err != nil {
			t.Fatal(err)
		}
		if op == 2 {
			if !bytes.Equal(got, want) {
				t.Errorf("heard %v", got)
			}
			break
		}
	}
	bob.say(map[string]any{"type": "hangup", "id": 3, "call": in["call"]})
	alice.until("the end", callState("ended"))
}

func callState(state string) func(map[string]any) bool {
	return func(m map[string]any) bool { return m["type"] == "call-state" && m["state"] == state }
}

// A file over real sockets, in the largest piece there can be.
func TestAFileOverRealSockets(t *testing.T) {
	base := coreServer(t, core.NewAccounts("100", 0, nil), nil)
	alice, aliceNumber := join(t, base, testDevice)
	bob, bobNumber := join(t, base, otherDevice)
	pub := strings.Repeat("A", 43)
	const size = 4<<10 - 16

	alice.say(map[string]any{"type": "file-offer", "id": 3, "to": bobNumber, "file": "f1", "name": "a", "size": size, "pub": pub})
	bob.told("file-offer")
	bob.say(map[string]any{"type": "file-accept", "id": 3, "to": aliceNumber, "file": "f1", "pub": pub})
	var sides [2]*client
	for i, c := range []*client{alice, bob} {
		sides[i] = dial(t, base, "/file")
		sides[i].write(1, []byte(c.told("file-go")["token"].(string)))
	}
	want := bytes.Repeat([]byte{7}, 4<<10)
	sides[0].write(2, want)
	if op, got, err := sides[1].readFrame(); err != nil || op != 2 || !bytes.Equal(got, want) {
		t.Fatalf("received %d bytes, %v", len(got), err)
	}
	sides[1].write(1, []byte("done"))
	if op, got, err := sides[0].readFrame(); err != nil || op != 8 || !strings.Contains(string(got), "done") {
		t.Errorf("the sender was told %d %q %v", op, got, err)
	}
}

func TestTheMessengerIsServed(t *testing.T) {
	web, err := fs.Sub(embeddedWeb, "web")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(routes(serverDeps{webFS: web, log: slog.Default()}))
	defer srv.Close()
	for path, kind := range map[string]string{
		"": "text/html", "app.js": "text/javascript", "sw.js": "text/javascript",
		"style.css": "text/css", "fonts/inter.woff2": "font/woff2", "icon.svg": "image/svg+xml",
	} {
		res, err := http.Get(srv.URL + "/" + path)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != 200 || !strings.HasPrefix(res.Header.Get("Content-Type"), kind) ||
			res.Header.Get("Cache-Control") != "no-store" {
			t.Errorf("%q: %d %v", path, res.StatusCode, res.Header)
		}
	}
}

func TestAccountsSurviveARestartWithTheirNotifications(t *testing.T) {
	f := state.Open(filepath.Join(t.TempDir(), "state.json"), slog.Default())
	ringer := newRingerFor(t)
	people := core.NewAccounts("100", 0, nil)
	a, key, err := people.Create("mara", "mara@example.com", testDevice, "")
	if err != nil {
		t.Fatal(err)
	}
	base := coreServer(t, people, ringer)
	for _, device := range []string{testDevice, otherDevice} { // the second has no account
		postJSON(t, base+"/api/push/subscribe", base, `{"device":"`+device+`","subscription":`+subscriptionJSON+`}`)
	}
	raw, err := saveCore(people, ringer)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Save(state.Contents{Core: raw}); err != nil {
		t.Fatal(err)
	}

	saved, err := f.Load()
	if err != nil {
		t.Fatal(err)
	}
	next, nextRinger := core.NewAccounts("100", 0, nil), newRingerFor(t)
	if err := restoreCore(saved.Core, next, nextRinger); err != nil {
		t.Fatal(err)
	}
	if _, err := next.Check(a.Number, testDevice, key); err != nil {
		t.Errorf("the account did not come back: %v", err)
	}
	if !nextRinger.Subscribed(testDevice) || nextRinger.Subscribed(otherDevice) {
		t.Error("the subscriptions that came back are not those of the accounts")
	}
}

package main

import (
	"bytes"
	"io"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"testing/fstest"
	"time"

	"github.com/mevdschee/websip-server/internal/core"
	"github.com/mevdschee/websip-server/internal/push"
	"github.com/mevdschee/websip-server/internal/state"
	"github.com/mevdschee/websip-server/internal/ws"
)

func coreServer(t *testing.T, people *core.Accounts, ringer *push.Ringer) string {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := core.Config{Accounts: people, Log: log}
	if ringer != nil {
		cfg.Notifier = ringer
	}
	hub := core.NewHub(cfg)
	srv := httptest.NewServer(routes(serverDeps{
		hub:      hub,
		upgrader: &ws.Upgrader{MaxMessageSize: 8 << 10, ReadTimeout: 10 * time.Second, WriteTimeout: 5 * time.Second},
		webFS:    fstest.MapFS{}, ringer: ringer, log: log,
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(hub.Close)
	return srv.URL
}

func (c *client) told(typ string) map[string]any {
	c.t.Helper()
	return c.until(typ, func(m map[string]any) bool { return m["type"] == typ })
}

// Two people who have never been here, over real sockets.
func TestACallOverTheNewProtocol(t *testing.T) {
	base := coreServer(t, core.NewAccounts(0, nil), nil)
	join := func(device string) (*client, string) {
		c := dial(t, base, "/ws")
		c.expect("hello")
		c.say(map[string]any{"type": "create", "id": 1, "device": device})
		return c, c.told("ok")["number"].(string)
	}
	alice, aliceNumber := join(testPhone)
	bob, bobNumber := join(otherPhone)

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

func TestNewAccountsSurviveARestartWithTheirNotifications(t *testing.T) {
	f := openStateAt(t, filepath.Join(t.TempDir(), "state.json"))
	ringer := newRingerFor(t)
	people := core.NewAccounts(0, nil)
	a, key, err := people.Create(testPhone)
	if err != nil {
		t.Fatal(err)
	}
	base := coreServer(t, people, ringer)
	for _, device := range []string{testPhone, otherPhone} { // the second has no account
		postJSON(t, base+"/api/push/subscribe", base, `{"phone":"`+device+`","subscription":`+subscriptionJSON+`}`)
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
	next, nextRinger := core.NewAccounts(0, nil), newRingerFor(t)
	if err := restoreCore(saved.Core, next, nextRinger); err != nil {
		t.Fatal(err)
	}
	if _, err := next.Check(a.Number, key); err != nil {
		t.Errorf("the account did not come back: %v", err)
	}
	if !nextRinger.Subscribed(testPhone) || nextRinger.Subscribed(otherPhone) {
		t.Error("the subscriptions that came back are not those of the accounts")
	}
}

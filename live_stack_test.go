package main

import (
	"log/slog"
	"net/http/httptest"
	"os"
	"testing"
	"testing/fstest"
	"time"

	"github.com/mevdschee/websocket-audio-server/internal/phone"
	"github.com/mevdschee/websocket-audio-server/internal/ws"
)

// TestLiveThroughTheWholeStack does what the browser does: open the socket,
// hand over an account as the baresip line somebody typed, and wait to be told
// it registered. It registers and unregisters; it does not place a call.
//
//	SIP_LIVE=1 SIP_ACCOUNT='"Desk" <sip:1001:secret@pbx.example.com;transport=tcp>' \
//	    go test . -run TestLiveThroughTheWholeStack -v
func TestLiveThroughTheWholeStack(t *testing.T) {
	if os.Getenv("SIP_LIVE") != "1" {
		t.Skip("set SIP_LIVE=1 to talk to a real registrar")
	}
	account := os.Getenv("SIP_ACCOUNT")
	if account == "" {
		t.Fatal("set SIP_ACCOUNT to a baresip account line")
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	phones := phone.New(phone.Config{
		Audio:        phone.AudioConfig{SampleRate: 48000, Channels: 1, FrameMs: 20, Bitrate: 24000},
		RTPLow:       41800,
		RTPHigh:      41820,
		PingInterval: time.Hour,
		Logger:       log,
	})
	t.Cleanup(phones.Shutdown)
	srv := httptest.NewServer(routes(serverDeps{
		phones:   phones,
		upgrader: &ws.Upgrader{MaxMessageSize: 8 << 10, ReadTimeout: 30 * time.Second, WriteTimeout: 5 * time.Second},
		webFS:    fstest.MapFS{"index.html": {Data: []byte("<!doctype html>")}},
		page:     []byte("<!doctype html>"),
		log:      log,
	}))
	t.Cleanup(srv.Close)

	c := dial(t, srv.URL, "/ws?p="+testPhone)
	c.expect("hello")
	c.say(map[string]any{"type": "accounts", "config": account})

	deadline := time.Now().Add(25 * time.Second)
	for time.Now().Before(deadline) {
		m := c.expect("accounts")
		list, _ := m["list"].([]any)
		if len(list) == 0 {
			continue
		}
		first, _ := list[0].(map[string]any)
		t.Logf("account: %v %v", first["state"], first["detail"])
		switch first["state"] {
		case "registered":
			t.Logf("registered as %v on %v", first["address"], first["server"])
			return
		case "failed", "unreadable":
			t.Fatalf("registration failed: %v", first["detail"])
		}
	}
	t.Fatal("never registered")
}

package main

import (
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"os"
	"testing"
	"testing/fstest"
	"time"

	"github.com/mevdschee/websocket-audio-server/internal/hub"
	"github.com/mevdschee/websocket-audio-server/internal/phone"
	"github.com/mevdschee/websocket-audio-server/internal/ws"
)

// TestLiveThroughTheWholeStack does what the browser does: open the call page's
// socket, hand over an account, and wait to be told it registered.
func TestLiveThroughTheWholeStack(t *testing.T) {
	if os.Getenv("SIP_LIVE") != "1" {
		t.Skip("set SIP_LIVE=1 to talk to a real registrar")
	}
	// The plain test server has no telephone line, because the tests that use
	// it are not about one. Build the same thing with one attached.
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	h := hub.New(hub.Config{
		Audio:        hub.AudioConfig{SampleRate: 48000, Channels: 1, FrameMs: 20, Bitrate: 24000},
		PingInterval: time.Hour,
		Logger:       log,
	})
	lines := phone.New(h, phone.Config{RTPLow: 41800, RTPHigh: 41820, FrameMs: 20, Bitrate: 24000, Logger: log})
	h.SetLines(lines)
	t.Cleanup(lines.Shutdown)
	srv := httptest.NewServer(routes(serverDeps{
		hub:      h,
		upgrader: &ws.Upgrader{MaxMessageSize: 8 << 10, ReadTimeout: 30 * time.Second, WriteTimeout: 5 * time.Second},
		webFS:    fstest.MapFS{"call.html": {Data: []byte("<!doctype html>")}},
		callPage: []byte("<!doctype html>"),
		log:      log,
	}))
	t.Cleanup(srv.Close)

	c := dial(t, srv.URL, "/ws/aaaa-bbbb-cccc?s=0123456789abcdef")
	c.expect("hello")

	cfg, _ := json.Marshal(map[string]any{
		"type": "sip-configure",
		"sip": map[string]any{
			"enabled": true, "server": os.Getenv("SIP_SERVER"), "port": 5070,
			"transport": os.Getenv("SIP_TRANSPORT"), "domain": os.Getenv("SIP_DOMAIN"),
			"user": os.Getenv("SIP_USER"), "password": os.Getenv("SIP_PASS"),
			"register": true, "expires": 300,
		},
	})
	c.write(ws.OpText, cfg)

	deadline := time.Now().Add(25 * time.Second)
	for time.Now().Before(deadline) {
		m := c.expect("sip-status")
		t.Logf("line: %v %v", m["state"], m["detail"])
		if m["state"] == "registered" {
			t.Logf("registered as %v on %v over %v", m["account"], m["server"], m["transport"])
			return
		}
		if m["state"] == "failed" {
			t.Fatalf("registration failed: %v", m["detail"])
		}
	}
	t.Fatal("never registered")
}

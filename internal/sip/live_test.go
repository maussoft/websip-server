package sip

import (
	"log/slog"
	"os"
	"testing"
	"time"
)

type probeHandler struct {
	t     *testing.T
	regCh chan string
}

func (h *probeHandler) Registration(state RegState, detail string) {
	h.t.Logf("REGISTRATION: %s %s", state, detail)
	select {
	case h.regCh <- string(state) + " " + detail:
	default:
	}
}
func (h *probeHandler) Incoming(c *Call, offer []byte) {
	h.t.Logf("INCOMING from %s", c.Remote.URI.String())
}
func (h *probeHandler) Progress(c *Call, code int, early []byte) { h.t.Logf("PROGRESS %d", code) }
func (h *probeHandler) Answered(c *Call, answer []byte)          { h.t.Logf("ANSWERED") }
func (h *probeHandler) Ended(c *Call, reason string)             { h.t.Logf("ENDED: %s", reason) }

func TestLiveRegistration(t *testing.T) {
	if os.Getenv("SIP_LIVE") != "1" {
		t.Skip("set SIP_LIVE=1 to talk to a real registrar")
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	h := &probeHandler{t: t, regCh: make(chan string, 8)}
	p := New(Account{
		Server:    os.Getenv("SIP_SERVER"),
		Port:      5070,
		Transport: os.Getenv("SIP_TRANSPORT"),
		Domain:    os.Getenv("SIP_DOMAIN"),
		User:      os.Getenv("SIP_USER"),
		Password:  os.Getenv("SIP_PASS"),
		Expires:   300,
		Register:  true,
	}, h, log)

	if err := p.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer p.Stop()

	deadline := time.After(20 * time.Second)
	for {
		select {
		case s := <-h.regCh:
			if len(s) >= 10 && s[:10] == "registered" {
				t.Logf("SUCCESS: %s", s)
				time.Sleep(2 * time.Second)
				return
			}
			if len(s) >= 6 && s[:6] == "failed" {
				t.Fatalf("registration failed: %s", s)
			}
		case <-deadline:
			t.Fatal("no registration within 20s")
		}
	}
}

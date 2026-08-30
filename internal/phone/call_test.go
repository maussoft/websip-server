package phone

import (
	"log/slog"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/mevdschee/websocket-audio-server/internal/hub"
)

// bench wires a hub, a line manager and one browser to a test PBX, which is
// every piece of the telephone except the page itself.
type bench struct {
	t    *testing.T
	pbx  *testPBX
	h    *hub.Hub
	m    *Manager
	b    *fakeBrowser
	room string
	sip  Settings
}

func newBench(t *testing.T, room string, rtpLow int) *bench {
	return newBenchWith(t, room, rtpLow, nil)
}

// newBenchWith is newBench with a say in how the manager is configured, for
// the tests about what a line does when the page it belongs to has gone.
func newBenchWith(t *testing.T, room string, rtpLow int, tune func(*Config)) *bench {
	t.Helper()
	level := slog.LevelWarn
	if testing.Verbose() {
		level = slog.LevelInfo
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	pbx := newTestPBX(t, "1001", "s3cret")
	h := hub.New(hub.Config{
		Audio:        hub.AudioConfig{SampleRate: 48000, Channels: 1, FrameMs: 20, Bitrate: 24000},
		PingInterval: time.Minute,
		Logger:       log,
	})
	cfg := Config{
		RTPLow: rtpLow, RTPHigh: rtpLow + 20,
		FrameMs: 20, Bitrate: 24000, Logger: log,
	}
	if tune != nil {
		tune(&cfg)
	}
	m := New(h, cfg)
	h.SetLines(m)
	t.Cleanup(m.Shutdown)

	b := newFakeBrowser()
	go h.Serve(room, "0123456789abcdef", b)
	b.await(t, "hello", nil, 3*time.Second)

	host, portText, _ := splitHostPortForTest(pbx.addr())
	port, _ := strconv.Atoi(portText)
	account := Settings{
		Enabled: true, Server: host, Port: port, Transport: "udp",
		Domain: pbx.realm, User: "1001", Password: "s3cret",
		Register: true, Expires: 300,
	}
	b.say(map[string]any{"type": "sip-configure", "sip": account})

	got := b.await(t, "sip-status", func(m map[string]any) bool {
		return m["state"] == "registered" || m["state"] == "failed"
	}, 10*time.Second)
	if got["state"] != "registered" {
		t.Fatalf("the line did not register: %v", got)
	}
	select {
	case <-pbx.registered:
	case <-time.After(3 * time.Second):
		t.Fatal("the pbx never saw a registration")
	}
	return &bench{t: t, pbx: pbx, h: h, m: m, b: b, room: room, sip: account}
}

// reopen is the page being opened again: a new browser in the same room,
// handing over the same account, which is how a parked line is taken back.
func (bn *bench) reopen() *fakeBrowser {
	bn.t.Helper()
	b := newFakeBrowser()
	go bn.h.Serve(bn.room, "fedcba9876543210", b)
	b.await(bn.t, "hello", nil, 3*time.Second)
	b.say(map[string]any{"type": "sip-configure", "sip": bn.sip})
	bn.b = b
	return b
}

func splitHostPortForTest(addr string) (host, port string, err error) {
	for i := len(addr) - 1; i >= 0; i-- {
		if addr[i] == ':' {
			return addr[:i], addr[i+1:], nil
		}
	}
	return addr, "", nil
}

// sendSilence plays the part of the browser's microphone.
func (bn *bench) sendSilence(codec string, stop <-chan struct{}) {
	go func() {
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
		payload := make([]byte, 160)
		for i := range payload {
			payload[i] = 0xd5 // A-law silence
		}
		var seq uint32
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				bn.b.sendAudio(hub.AudioType(codec), seq, payload)
				seq++
			}
		}
	}()
}

// TestIncomingCallRingsTheBrowser is the feature itself: a call arrives over
// SIP and the page rings, exactly as it would if another browser had called.
func TestIncomingCallRingsTheBrowser(t *testing.T) {
	bn := newBench(t, "incoming-room", 41000)

	bn.pbx.ring("call-incoming-1", "0612345678")

	// The line joins the room as the second party, and it has already picked
	// up, which is what makes the browser's phone ring.
	bn.b.await(t, "peer-join", nil, 5*time.Second)
	info := bn.b.await(t, "peer-info", nil, 5*time.Second)
	if info["number"] != "0612345678" {
		t.Errorf("caller id: want 0612345678, got %v", info["number"])
	}
	if info["name"] != "Test Caller" {
		t.Errorf("caller name: want %q, got %v", "Test Caller", info["name"])
	}
	codec := bn.b.await(t, "peer-codec", nil, 5*time.Second)
	if codec["codec"] != hub.CodecPCMA {
		t.Fatalf("codec: want pcma, got %v", codec["codec"])
	}
	ringing := bn.b.await(t, "peer-state", func(m map[string]any) bool {
		return m["active"] == true
	}, 5*time.Second)
	if ringing["active"] != true {
		t.Fatal("the caller should be active, which is what rings the phone")
	}

	// Pick up.
	before, _, _ := bn.b.counts()
	bn.b.say(map[string]any{"type": "state", "active": true, "muted": false})
	stop := make(chan struct{})
	bn.sendSilence(hub.CodecPCMA, stop)

	time.Sleep(2 * time.Second)
	close(stop)

	packets, _, kinds := bn.b.counts()
	got := packets - before
	if got < 50 {
		t.Fatalf("expected roughly a hundred packets in two seconds, got %d", got)
	}
	if kinds[hub.AudioType(hub.CodecPCMA)] == 0 {
		t.Fatalf("no A-law audio reached the browser; saw %v", kinds)
	}
	t.Logf("the browser received %d packets of %v", got, kinds)

	// And the far end heard us.
	if n := len(bn.pbx.rtpFrom); n < 50 {
		t.Fatalf("the pbx received only %d packets from the browser", n)
	}
	size := <-bn.pbx.rtpFrom
	if size != 160 {
		t.Errorf("payload: want 160 bytes of A-law, got %d", size)
	}
	t.Logf("the pbx received %d packets from the browser", len(bn.pbx.rtpFrom)+1)

	// Hanging up in the browser ends the telephone call.
	bn.b.say(map[string]any{"type": "bye"})
	select {
	case <-bn.pbx.byes:
	case <-time.After(3 * time.Second):
		t.Fatal("hanging up in the browser did not send a BYE")
	}
}

// TestOutgoingCallReachesTheFarEnd is the keypad: the browser dials and the
// audio flows once the far end answers.
func TestOutgoingCallReachesTheFarEnd(t *testing.T) {
	bn := newBench(t, "outgoing-room", 41100)

	bn.b.say(map[string]any{"type": "state", "active": true, "muted": false})
	bn.b.say(map[string]any{"type": "sip-dial", "target": "0201234567"})

	select {
	case h := <-bn.pbx.invited:
		if !contains(h["to"], "0201234567") {
			t.Errorf("the pbx was asked for %q", h["to"])
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no INVITE reached the pbx")
	}

	// The far end rings, then answers. Only then does the line report itself
	// as active, which is what stops the browser's ringback.
	codec := bn.b.await(t, "peer-codec", nil, 5*time.Second)
	if codec["codec"] != hub.CodecPCMA {
		t.Fatalf("codec: want pcma, got %v", codec["codec"])
	}
	bn.b.await(t, "peer-state", func(m map[string]any) bool {
		return m["active"] == true
	}, 5*time.Second)

	before, _, _ := bn.b.counts()
	stop := make(chan struct{})
	bn.sendSilence(hub.CodecPCMA, stop)
	time.Sleep(2 * time.Second)
	close(stop)

	packets, _, kinds := bn.b.counts()
	if got := packets - before; got < 50 {
		t.Fatalf("expected audio back from the far end, got %d packets", got)
	} else {
		t.Logf("the browser received %d packets of %v", got, kinds)
	}
	if n := len(bn.pbx.rtpFrom); n < 50 {
		t.Fatalf("the pbx received only %d packets from the browser", n)
	}
}

// TestTheLineGoesWhenTheBrowserDoes checks that closing the page takes the
// registration with it. A line nobody is behind should not stay logged in.
func TestTheLineGoesWhenTheBrowserDoes(t *testing.T) {
	bn := newBench(t, "release-room", 41200)
	bn.pbx.ring("call-release-1", "0612345678")
	bn.b.await(t, "peer-join", nil, 5*time.Second)
	bn.b.say(map[string]any{"type": "state", "active": true, "muted": false})
	time.Sleep(300 * time.Millisecond)

	bn.b.Close(1000, "the tab was closed")
	select {
	case <-bn.pbx.byes:
	case <-time.After(5 * time.Second):
		t.Fatal("closing the page did not end the telephone call")
	}
}

func contains(haystack, needle string) bool {
	return len(haystack) >= len(needle) && index(haystack, needle) >= 0
}

func index(h, n string) int {
	for i := 0; i+len(n) <= len(h); i++ {
		if h[i:i+len(n)] == n {
			return i
		}
	}
	return -1
}

// TestAnIncomingCallIsAcceptedAfterAnOutgoingOne is the sequence a person
// actually performs: make a call, hang up, then be called back. Everything the
// first call touched has to be given up cleanly or the second one is refused.
func TestAnIncomingCallIsAcceptedAfterAnOutgoingOne(t *testing.T) {
	bn := newBench(t, "again-room", 41300)

	// One outgoing call, answered and then ended from this end.
	bn.b.say(map[string]any{"type": "state", "active": true, "muted": false})
	bn.b.say(map[string]any{"type": "sip-dial", "target": "0201234567"})
	select {
	case <-bn.pbx.invited:
	case <-time.After(5 * time.Second):
		t.Fatal("no INVITE reached the pbx")
	}
	bn.b.await(t, "peer-state", func(m map[string]any) bool { return m["active"] == true },
		5*time.Second)

	bn.b.say(map[string]any{"type": "bye"})
	select {
	case <-bn.pbx.byes:
	case <-time.After(5 * time.Second):
		t.Fatal("hanging up did not send a BYE")
	}
	// The browser is back on hook but still on its line.
	bn.b.await(t, "peer-leave", nil, 5*time.Second)
	bn.b.say(map[string]any{"type": "state", "active": false, "muted": false})
	time.Sleep(300 * time.Millisecond)

	// Now somebody calls in.
	mark := bn.b.mark()
	bn.pbx.ring("call-after-outgoing", "0612345678")

	bn.b.awaitFrom(t, mark, "peer-join", nil, 5*time.Second)
	info := bn.b.awaitFrom(t, mark, "peer-info", nil, 5*time.Second)
	if info["number"] != "0612345678" {
		t.Errorf("caller id: %v", info["number"])
	}
	bn.b.awaitFrom(t, mark, "peer-state", func(m map[string]any) bool {
		return m["active"] == true
	}, 5*time.Second)

	// And it can be answered and carries audio, like any other.
	before, _, _ := bn.b.counts()
	bn.b.say(map[string]any{"type": "state", "active": true, "muted": false})
	stop := make(chan struct{})
	bn.sendSilence(hub.CodecPCMA, stop)
	time.Sleep(1500 * time.Millisecond)
	close(stop)

	packets, _, _ := bn.b.counts()
	if got := packets - before; got < 40 {
		t.Fatalf("the second call carried only %d packets", got)
	} else {
		t.Logf("the call back carried %d packets", got)
	}
}

// TestTheLineIsFreeAgainAfterACallThatWasRefused is the case that breaks a
// phone quietly: a call that fails before it ever rings. If the line does not
// let go of it, nothing can get in afterwards and there is nothing on screen
// to say why.
func TestTheLineIsFreeAgainAfterACallThatWasRefused(t *testing.T) {
	bn := newBench(t, "refused-room", 41400)
	bn.pbx.refuse.Store(486) // busy here, arriving immediately

	bn.b.say(map[string]any{"type": "state", "active": true, "muted": false})
	bn.b.say(map[string]any{"type": "sip-dial", "target": "0201234567"})
	select {
	case <-bn.pbx.invited:
	case <-time.After(5 * time.Second):
		t.Fatal("no INVITE reached the pbx")
	}
	bn.b.await(t, "sip-ended", nil, 5*time.Second)
	time.Sleep(300 * time.Millisecond)

	// The line must be free. Somebody calls in.
	bn.pbx.refuse.Store(0)
	mark := bn.b.mark()
	bn.pbx.ring("call-after-refusal", "0612345678")
	bn.b.awaitFrom(t, mark, "peer-join", nil, 5*time.Second)
	bn.b.awaitFrom(t, mark, "peer-state", func(m map[string]any) bool {
		return m["active"] == true
	}, 5*time.Second)
}

// TestTheLineIsFreeAgainAfterTheFarEndHangsUp is the same question for the
// ordinary ending, where the other party puts the phone down first.
func TestTheLineIsFreeAgainAfterTheFarEndHangsUp(t *testing.T) {
	bn := newBench(t, "farend-room", 41500)

	bn.b.say(map[string]any{"type": "state", "active": true, "muted": false})
	bn.b.say(map[string]any{"type": "sip-dial", "target": "0201234567"})
	var contact, callID string
	select {
	case h := <-bn.pbx.invited:
		contact, callID = uriIn(h["contact"]), h["call-id"]
	case <-time.After(5 * time.Second):
		t.Fatal("no INVITE reached the pbx")
	}
	bn.b.await(t, "peer-state", func(m map[string]any) bool { return m["active"] == true },
		5*time.Second)

	// The switch hangs up.
	bn.pbx.bye(callID, contact)
	bn.b.await(t, "sip-ended", nil, 5*time.Second)
	bn.b.await(t, "peer-leave", nil, 5*time.Second)
	bn.b.say(map[string]any{"type": "state", "active": false, "muted": false})
	time.Sleep(300 * time.Millisecond)

	mark := bn.b.mark()
	bn.pbx.ring("call-after-farend", "0612345678")
	bn.b.awaitFrom(t, mark, "peer-join", nil, 5*time.Second)
	bn.b.awaitFrom(t, mark, "peer-state", func(m map[string]any) bool {
		return m["active"] == true
	}, 5*time.Second)
}

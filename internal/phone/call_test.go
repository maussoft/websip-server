package phone

import (
	"testing"
	"time"

	"github.com/mevdschee/websocket-audio-server/internal/audio"
)

// A call arriving on an account rings the page, and it arrives knowing which
// account it came in on: with several lines, that is half of what a person
// needs before deciding whether to answer.
func TestACallRingsTheBrowserWithTheAccountItCameInOn(t *testing.T) {
	bn := newBench(t, testPhoneID, 41000)

	bn.pbx.ring("incoming-1", "0612345678")

	got := bn.b.await(t, "call", isCall("incoming"), 5*time.Second)
	if got["number"] != "0612345678" {
		t.Errorf("caller id: want 0612345678, got %v", got["number"])
	}
	if got["name"] != "Test Caller" {
		t.Errorf("caller name: want Test Caller, got %v", got["name"])
	}
	if got["label"] != "Front desk" {
		t.Errorf("account: want Front desk, got %v", got["label"])
	}
	// The caller hears ringback while the page is ringing, and nothing has
	// been answered yet.
	awaitStatus(t, bn, 180, 5*time.Second)
}

// Picking up answers the caller, and then the audio runs both ways in the
// codec the far end chose, which nothing on the server converts.
func TestPickingUpCarriesAudioBothWays(t *testing.T) {
	bn := newBench(t, testPhoneID, 41020)

	bn.pbx.ring("incoming-2", "0612345678")
	bn.b.await(t, "call", isCall("incoming"), 5*time.Second)

	bn.b.say(map[string]any{"type": "answer"})
	up := bn.b.await(t, "call", isCall("up"), 5*time.Second)
	// The switch offers A-law and mu-law and no Opus, so A-law is what the
	// browser is told to speak.
	if up["codec"] != audio.CodecPCMA {
		t.Errorf("codec: want pcma, got %v", up["codec"])
	}

	select {
	case <-bn.pbx.answered:
	case <-time.After(5 * time.Second):
		t.Fatal("the switch never got an answer")
	}

	// The switch is sending A-law silence at us; it should reach the browser
	// as A-law, byte for byte, with no codec anywhere in between.
	waitFor(t, 5*time.Second, func() bool {
		n, _, kinds := bn.b.counts()
		return n > 5 && kinds[audio.TypePCMA] > 5
	})
	_, _, kinds := bn.b.counts()
	if kinds[audio.TypeOpus] != 0 {
		t.Errorf("the browser was sent Opus on a G.711 call: %v", kinds)
	}

	// And the other way: what the browser sends turns into RTP of the same
	// length, which is the whole of what forwarding a payload untouched means.
	for i := 0; i < 10; i++ {
		bn.b.sendAudio(audio.TypePCMA, uint32(i), alaw(20))
	}
	select {
	case n := <-bn.pbx.rtpFrom:
		if n != 160 {
			t.Errorf("the switch got a %d byte payload, want 160", n)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no audio reached the switch")
	}
}

// A handset that changes network reconnects long before the server has
// noticed the old socket is dead, and it takes its call back with it. The page
// on the other end has built its audio again from nothing and is numbering it
// from the start, which is not something to be told apart from a frame that
// turned up late, so the new socket is what says so.
func TestACallSurvivesTheSocketUnderItAndKeepsCarryingAudio(t *testing.T) {
	bn := newBench(t, testPhoneID, 41060)

	bn.pbx.ring("incoming-reconnect", "0612345678")
	bn.b.await(t, "call", isCall("incoming"), 5*time.Second)
	bn.b.say(map[string]any{"type": "answer"})
	bn.b.await(t, "call", isCall("up"), 5*time.Second)
	select {
	case <-bn.pbx.answered:
	case <-time.After(5 * time.Second):
		t.Fatal("the switch never got an answer")
	}

	for i := 0; i < 10; i++ {
		bn.b.sendAudio(audio.TypePCMA, uint32(i), alaw(20))
	}
	select {
	case <-bn.pbx.rtpFrom:
	case <-time.After(5 * time.Second):
		t.Fatal("no audio reached the switch before the reconnect")
	}
	// Everything that first burst put on the wire, so that what is waited for
	// after the reconnect can only have come from the socket that replaced it.
	time.Sleep(200 * time.Millisecond)
	for draining := true; draining; {
		select {
		case <-bn.pbx.rtpFrom:
		default:
			draining = false
		}
	}

	// The page comes back on a new socket. The old one is displaced rather
	// than detached, so the call is still here.
	b := bn.reopen()
	call := b.await(t, "call", isCall("up"), 5*time.Second)
	if call["number"] != "0612345678" {
		t.Errorf("the call came back as %v", call["number"])
	}

	// And it is numbering from the start, the way a page that has just opened
	// its microphone again does.
	for i := 0; i < 10; i++ {
		b.sendAudio(audio.TypePCMA, uint32(i), alaw(20))
	}
	select {
	case n := <-bn.pbx.rtpFrom:
		if n != 160 {
			t.Errorf("the switch got a %d byte payload, want 160", n)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the call came back but its audio did not")
	}
}

// Four lines, one handset. A second call while the first is up is refused
// rather than silently taken, because a call answered by nobody is worse than
// a caller who hears the tone and rings back.
func TestASecondCallIsToldTheLineIsBusy(t *testing.T) {
	bn := newBench(t, testPhoneID, 41040)

	bn.pbx.ring("busy-first", "0612345678")
	bn.b.await(t, "call", isCall("incoming"), 5*time.Second)
	bn.b.say(map[string]any{"type": "answer"})
	bn.b.await(t, "call", isCall("up"), 5*time.Second)

	bn.pbx.ring("busy-second", "0698765432")
	awaitStatus(t, bn, 486, 5*time.Second)
}

// The keypad dials out over the account the dialer picked.
func TestDiallingOut(t *testing.T) {
	bn := newBench(t, testPhoneID, 41060)

	bn.b.say(map[string]any{"type": "dial", "account": "0", "target": "0201234567"})

	select {
	case headers := <-bn.pbx.invited:
		if !contains(headers["to"], "0201234567") {
			t.Errorf("the switch was asked for %q", headers["to"])
		}
		// The display name names the connection, and it is also what the far
		// end is shown as the caller.
		if !contains(headers["from"], "Front desk") {
			t.Errorf("the caller id sent out was %q", headers["from"])
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the switch never saw an INVITE")
	}

	bn.b.await(t, "call", isCall("ringing"), 5*time.Second)
	up := bn.b.await(t, "call", isCall("up"), 5*time.Second)
	if up["codec"] != audio.CodecPCMA {
		t.Errorf("codec: want pcma, got %v", up["codec"])
	}
}

// A switch that refuses a number answers before the dial that asked has
// returned, which used to leave the phone holding a call that was already
// over. The next call has to get through.
func TestARefusedCallLeavesTheLineFree(t *testing.T) {
	bn := newBench(t, testPhoneID, 41080)

	bn.pbx.refuse.Store(404)
	mark := bn.b.mark()
	bn.b.say(map[string]any{"type": "dial", "account": "0", "target": "0000"})
	bn.b.awaitFrom(t, mark, "call", isCall("idle"), 5*time.Second)

	bn.pbx.refuse.Store(0)
	mark = bn.b.mark()
	bn.b.say(map[string]any{"type": "dial", "account": "0", "target": "0201234567"})
	bn.b.awaitFrom(t, mark, "call", isCall("up"), 10*time.Second)
}

// Hanging up ends the dialog at the far end as well, rather than leaving a
// switch holding a call nobody is on.
func TestHangingUpTellsTheFarEnd(t *testing.T) {
	bn := newBench(t, testPhoneID, 41100)

	bn.b.say(map[string]any{"type": "dial", "account": "0", "target": "0201234567"})
	bn.b.await(t, "call", isCall("up"), 10*time.Second)

	mark := bn.b.mark()
	bn.b.say(map[string]any{"type": "hangup"})
	select {
	case <-bn.pbx.byes:
	case <-time.After(5 * time.Second):
		t.Fatal("the switch never got a BYE")
	}
	bn.b.awaitFrom(t, mark, "call", isCall("idle"), 5*time.Second)
}

// The page closing ends the call with it. There is nothing left to carry the
// audio, and a far end holding an open call hears silence.
func TestClosingThePageEndsTheCall(t *testing.T) {
	bn := newBench(t, testPhoneID, 41120)

	bn.b.say(map[string]any{"type": "dial", "account": "0", "target": "0201234567"})
	bn.b.await(t, "call", isCall("up"), 10*time.Second)

	bn.b.Close(0, "")
	select {
	case <-bn.pbx.byes:
	case <-time.After(5 * time.Second):
		t.Fatal("the switch never got a BYE")
	}
}

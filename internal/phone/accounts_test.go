package phone

import (
	"strings"
	"testing"
	"time"
)

// A line that does not read is still an account on the screen, with the reason
// on it. Dropping it silently loses whatever somebody typed.
func TestALineThatDoesNotReadIsReportedAndDoesNotStopTheOthers(t *testing.T) {
	bn := newBench(t, testPhoneID, 41200)

	bn.b.say(map[string]any{"type": "accounts",
		"config": "this is not a sip address\n" + bn.config})

	bad := bn.b.account(t, "0", func(a map[string]any) bool { return a["state"] == "unreadable" }, 5*time.Second)
	if bad["detail"] == "" {
		t.Error("the unreadable line came with no reason on it")
	}
	if bad["config"] != "this is not a sip address" {
		t.Errorf("the line that failed lost its text: %v", bad["config"])
	}
	// The one below it still comes up, which is the point of reporting rather
	// than refusing the whole configuration.
	bn.b.account(t, "1", func(a map[string]any) bool { return a["state"] == "registered" }, 10*time.Second)
}

// Several accounts on one socket, each with a light of its own.
func TestTwoAccountsOnOnePhone(t *testing.T) {
	bn := newBench(t, testPhoneID, 41220)

	second := accountLine(bn.pbx, "Mobile")
	bn.b.say(map[string]any{"type": "accounts", "config": bn.config + "\n" + second})

	first := bn.b.account(t, "0", func(a map[string]any) bool { return a["state"] == "registered" }, 10*time.Second)
	if first["name"] != "Front desk" {
		t.Errorf("the first account is called %v", first["name"])
	}
	other := bn.b.account(t, "1", func(a map[string]any) bool { return a["state"] == "registered" }, 10*time.Second)
	if other["name"] != "Mobile" {
		t.Errorf("the second account is called %v", other["name"])
	}
}

// An account with no display name is known by its address, because a row in a
// list with nothing in it is worse than a long name.
func TestAnAccountWithoutANameIsCalledByItsAddress(t *testing.T) {
	bn := newBench(t, testPhoneID, 41240)

	unnamed := strings.TrimPrefix(bn.config, `"Front desk" `)
	bn.b.say(map[string]any{"type": "accounts", "config": unnamed})

	want := "sip:1001@" + bn.pbx.realm
	bn.b.account(t, "0", func(a map[string]any) bool {
		return a["state"] == "registered" && a["name"] == want
	}, 10*time.Second)
}

// A page that reconnects sends the same accounts again, and the registrations
// must be left where they are. A registration that comes and goes with every
// change of network is a telephone that rings for nobody in between.
func TestReconnectingDoesNotRegisterAgain(t *testing.T) {
	bn := newBench(t, testPhoneID, 41260)
	before := bn.pbx.regs.Load()

	bn.b.say(map[string]any{"type": "accounts", "config": bn.config})
	bn.b.account(t, "0", func(a map[string]any) bool { return a["state"] == "registered" }, 5*time.Second)

	// And again over a new connection, which is what a phone changing network
	// actually does.
	b := bn.reopen()
	b.account(t, "0", func(a map[string]any) bool { return a["state"] == "registered" }, 5*time.Second)

	time.Sleep(300 * time.Millisecond)
	if after := bn.pbx.regs.Load(); after != before {
		t.Errorf("the account registered %d more times over a reconnect", after-before)
	}
}

// There is a limit, and it says so rather than quietly dropping the lines past
// it. Somebody who pasted five accounts into a phone that takes two needs to
// be told which two are running.
func TestMoreAccountsThanTheServerAllows(t *testing.T) {
	bn := newBenchWith(t, testPhoneID, 41280, func(c *Config) { c.MaxAccounts = 2 })

	bn.b.say(map[string]any{"type": "accounts",
		"config": bn.config + "\n" + accountLine(bn.pbx, "Two") + "\n" + accountLine(bn.pbx, "Three")})

	note := bn.b.await(t, "note", nil, 5*time.Second)
	text, _ := note["text"].(string)
	if !strings.Contains(text, "left out") {
		t.Errorf("the note said %q", text)
	}
	got := bn.b.await(t, "accounts", func(m map[string]any) bool {
		list, _ := m["list"].([]any)
		return len(list) == 2
	}, 5*time.Second)
	if got == nil {
		t.Fatal("the list was not cut down to what the server allows")
	}
}

// The SIP log is the one place a refused registration is written down in the
// registrar's own words, so it goes to the page rather than only to a journal
// on a server somebody may not have.
func TestTheSipLogReachesTheBrowser(t *testing.T) {
	bn := newBench(t, testPhoneID, 41300)

	got := bn.b.await(t, "sip", func(m map[string]any) bool {
		lines, _ := m["lines"].([]any)
		for _, item := range lines {
			l, _ := item.(map[string]any)
			text, _ := l["text"].(string)
			if l["dir"] == "tx" && strings.HasPrefix(text, "REGISTER") {
				return true
			}
		}
		return false
	}, 10*time.Second)
	if got == nil {
		t.Fatal("the REGISTER never reached the page")
	}

	// Every line is tagged with the account it belongs to, which is what makes
	// one log for several accounts readable.
	bn.b.await(t, "sip", func(m map[string]any) bool {
		lines, _ := m["lines"].([]any)
		for _, item := range lines {
			l, _ := item.(map[string]any)
			if l["account"] == "Front desk" && l["dir"] == "rx" {
				return true
			}
		}
		return false
	}, 10*time.Second)
}

// A page that opens later is handed what it missed. An account that went red
// an hour ago has to be explainable when somebody finally looks.
//
// It needs somewhere to be notified, because that is what holds the phone
// while the page is shut. With nothing to wake, the accounts are given up the
// moment the browser goes and there is nothing left to have a log.
func TestAPageThatOpensLaterGetsTheLogItMissed(t *testing.T) {
	bn := newBenchWith(t, testPhoneID, 41320, func(c *Config) {
		c.Park = time.Minute
		c.Pusher = newFakePusher(true)
	})

	bn.b.Close(0, "")
	waitFor(t, 3*time.Second, func() bool { return bn.m.parked(testPhoneID) })
	b := bn.open()

	b.await(t, "sip", func(m map[string]any) bool {
		lines, _ := m["lines"].([]any)
		if len(lines) < 2 {
			return false
		}
		for _, item := range lines {
			l, _ := item.(map[string]any)
			text, _ := l["text"].(string)
			if strings.HasPrefix(text, "REGISTER") {
				return true
			}
		}
		return false
	}, 5*time.Second)
}

// An account that names a codec set gets it, and one that names nothing gets
// everything. This is the only knob that changes what goes out in an offer.
func TestCodecPreferenceReachesTheOffer(t *testing.T) {
	bn := newBench(t, testPhoneID, 41340)

	bn.b.say(map[string]any{"type": "accounts",
		"config": bn.config + ";audio_codecs=pcmu"})
	bn.b.account(t, "0", func(a map[string]any) bool { return a["state"] == "registered" }, 10*time.Second)

	bn.b.say(map[string]any{"type": "dial", "account": "0", "target": "0201234567"})
	select {
	case <-bn.pbx.invited:
	case <-time.After(5 * time.Second):
		t.Fatal("the switch never saw an INVITE")
	}
	// The switch offers A-law first, but this account only asked for mu-law,
	// so mu-law is what the call runs on.
	up := bn.b.await(t, "call", isCall("up"), 10*time.Second)
	if up["codec"] != "pcmu" {
		t.Errorf("codec: want pcmu, got %v", up["codec"])
	}
}

// Taking an account away takes its call with it. A call left attached to an
// account that has gone is a telephone that is busy for ever.
func TestRemovingAnAccountEndsItsCall(t *testing.T) {
	bn := newBench(t, testPhoneID, 41360)

	bn.b.say(map[string]any{"type": "dial", "account": "0", "target": "0201234567"})
	bn.b.await(t, "call", isCall("up"), 10*time.Second)

	mark := bn.b.mark()
	bn.b.say(map[string]any{"type": "accounts", "config": ""})
	bn.b.awaitFrom(t, mark, "call", isCall("idle"), 5*time.Second)
	select {
	case <-bn.pbx.byes:
	case <-time.After(5 * time.Second):
		t.Fatal("the switch was never told the call was over")
	}

	// And the phone is free again rather than looking busy for ever.
	bn.b.say(map[string]any{"type": "accounts", "config": bn.config})
	bn.b.account(t, "0", func(a map[string]any) bool { return a["state"] == "registered" }, 10*time.Second)
	mark = bn.b.mark()
	bn.b.say(map[string]any{"type": "dial", "account": "0", "target": "0201234567"})
	bn.b.awaitFrom(t, mark, "call", isCall("up"), 10*time.Second)
}

// A registrar that will not accept the credentials usually says so by
// challenging again rather than refusing outright, and nearly all of them mint
// a fresh nonce each time. Answering every one of those as it arrives is an
// endless loop at network speed: a mistyped password turned into hundreds of
// REGISTERs a second at somebody else's server.
func TestAWrongPasswordDoesNotHammerTheRegistrar(t *testing.T) {
	bn := newBench(t, testPhoneID, 41380)

	bn.pbx.stonewall.Store(true)
	before := bn.pbx.seen.Load()

	// A different line, so it is a fresh account rather than the one that is
	// already registered and happy.
	bn.b.say(map[string]any{"type": "accounts",
		"config": `"Wrong" <sip:1001:notthepassword@` + bn.pbx.realm + `>;outbound="sip:` +
			bn.pbx.addr() + `"`})

	bn.b.account(t, "0", func(a map[string]any) bool { return a["state"] == "failed" }, 10*time.Second)

	// It gave up, and it is not quietly still going. Whatever it does next is
	// a minute away, so a second of silence is the whole answer.
	settled := bn.pbx.seen.Load()
	time.Sleep(time.Second)
	after := bn.pbx.seen.Load()
	if after != settled {
		t.Errorf("the phone was still registering after it gave up: %d more in a second",
			after-settled)
	}
	// The initial one, plus at most maxAuthTries answers, plus whatever UDP
	// retransmission put on the wire. Anything past a handful is the loop.
	if n := settled - before; n > 8 {
		t.Errorf("it sent %d REGISTERs before giving up", n)
	}
	t.Logf("%d REGISTERs, then it stopped", settled-before)
}

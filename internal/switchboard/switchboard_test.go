package switchboard_test

import (
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mevdschee/websip-server/internal/switchboard"
	"github.com/mevdschee/websip-server/internal/switchboard/sdp"
	"github.com/mevdschee/websip-server/internal/switchboard/sip"
	"github.com/mevdschee/websip-server/internal/users"
)

const domain = "test.invalid"

// bench is a whole telephone system on the loopback, with nothing written to
// disk and nothing logged unless the test asks.
type bench struct {
	t     *testing.T
	users *users.Store
	board *switchboard.Switchboard
	tp    *sip.Transport
	addr  *net.UDPAddr
	log   *slog.Logger
	ring  time.Duration
	idle  time.Duration
}

func newBench(t *testing.T) *bench { return newBenchTimeouts(t, 0, 0) }

// newBenchTimeouts is the same with a ring or an idle timeout short enough for
// a test to sit through. Zero leaves the ordinary ones, which are minutes and
// hours.
func newBenchTimeouts(t *testing.T, ring, idle time.Duration) *bench {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if testing.Verbose() {
		log = slog.Default()
	}
	b := &bench{t: t, log: log, ring: ring, idle: idle}
	t.Cleanup(func() { b.tp.Close() })
	b.start("127.0.0.1:0", users.New(domain, 0, log))

	advert := b.tp.Advertise()
	b.addr = &net.UDPAddr{IP: net.ParseIP(advert.Host), Port: advert.Port}
	return b
}

// start puts a switchboard on an address, which is what both the first run and
// every restart after it amount to.
func (b *bench) start(addr string, store *users.Store) {
	b.t.Helper()
	board := switchboard.New(switchboard.Config{
		Domain:      domain,
		Users:       store,
		Opus:        sdp.Options{PlaybackRate: 8000, Bitrate: 16000, FEC: true},
		RingTimeout: b.ring,
		IdleTimeout: b.idle,
		Log:         b.log,
	})
	tp, err := sip.Listen(addr, "", b.log, board.Handle)
	if err != nil {
		b.t.Fatalf("listen: %v", err)
	}
	board.Attach(tp)
	b.users, b.board, b.tp = store, board, tp
}

// restart stands in for the process going away and coming back: everything
// worth keeping through the state file, a new switchboard on the same address,
// and what came out of the file put back into it.
//
// It goes through JSON on the way, because that is what the file does, and a
// contact URI that does not survive being written down is the whole of what
// this is for.
func (b *bench) restart() {
	b.t.Helper()
	accounts, bindings := b.users.Snapshot(), b.board.Registrar().Snapshot()
	written, err := json.Marshal(bindings)
	if err != nil {
		b.t.Fatalf("writing the registrations down: %v", err)
	}
	var read []switchboard.SavedBinding
	if err := json.Unmarshal(written, &read); err != nil {
		b.t.Fatalf("reading the registrations back: %v", err)
	}

	b.tp.Close()
	store := users.New(domain, 0, b.log)
	store.Restore(accounts)
	b.start(b.addr.String(), store)
	b.board.Registrar().Restore(read, time.Now())
}

// phone mints an account and hands back a telephone logged in to nothing yet.
func (b *bench) phone() *testPhone {
	b.t.Helper()
	u, err := b.users.Mint("")
	if err != nil {
		b.t.Fatalf("mint: %v", err)
	}
	return newPhone(b.t, b.addr, u.Extension, u.Password, domain)
}

// ---- registering ------------------------------------------------------------

func TestRegistrationNeedsThePassword(t *testing.T) {
	b := newBench(t)
	p := b.phone()

	// An unauthenticated REGISTER is challenged rather than accepted.
	p.send(p.registerRequest("", 300))
	res := p.waitResponse(3*time.Second, final)
	if res.status() != 401 {
		t.Fatalf("an unauthenticated registration got %s, want 401", res.start)
	}
	if !strings.Contains(res.get("www-authenticate"), "nonce=") {
		t.Errorf("the challenge has no nonce in it: %q", res.get("www-authenticate"))
	}

	// And the right password gets in.
	p.mustRegister()
	if got := b.board.Registrar().Count(); got != 1 {
		t.Errorf("registrar holds %d bindings, want 1", got)
	}
}

func TestTheWrongPasswordGetsNowhere(t *testing.T) {
	b := newBench(t)
	p := b.phone()
	p.pass = "not the password"

	if res := p.register(300); res.status() != 401 {
		t.Fatalf("a wrong password got %s, want 401", res.start)
	}
	if got := b.board.Registrar().Count(); got != 0 {
		t.Errorf("registrar holds %d bindings after a refused registration, want 0", got)
	}
}

func TestAnExtensionNobodyHasIsChallengedLikeAnyOther(t *testing.T) {
	// Telling a caller that a number does not exist, when a wrong password
	// gets a different answer, is a way to read out the list of numbers.
	b := newBench(t)
	p := newPhone(t, b.addr, "999999", "anything", domain)
	if res := p.register(300); res.status() != 401 {
		t.Fatalf("an unknown extension got %s, want the same 401 a wrong password gets", res.start)
	}
}

func TestUnregisteringGivesUpTheBinding(t *testing.T) {
	b := newBench(t)
	p := b.phone()
	p.mustRegister()

	p.send(p.registerRequest("", 0))
	challenge := p.waitResponse(3*time.Second, final)
	auth := p.authorize(challenge.get("www-authenticate"), "REGISTER", "sip:"+domain)
	p.send(p.registerRequest(auth, 0))
	if res := p.waitResponse(3*time.Second, final); res.status() != 200 {
		t.Fatalf("unregistering got %s, want 200", res.start)
	}
	if got := b.board.Registrar().Count(); got != 0 {
		t.Errorf("registrar still holds %d bindings, want 0", got)
	}
}

func TestATooShortRegistrationIsRefusedWithALimit(t *testing.T) {
	b := newBench(t)
	p := b.phone()
	p.send(p.registerRequest("", 5))
	challenge := p.waitResponse(3*time.Second, final)
	auth := p.authorize(challenge.get("www-authenticate"), "REGISTER", "sip:"+domain)
	p.send(p.registerRequest(auth, 5))
	res := p.waitResponse(3*time.Second, final)
	if res.status() != 423 {
		t.Fatalf("a five second registration got %s, want 423", res.start)
	}
	if res.get("min-expires") == "" {
		t.Error("423 did not say what the minimum is, so the telephone cannot try again")
	}
}

// ---- coming back ------------------------------------------------------------

// A restart is the case the state file exists for. Both telephones come back
// reachable without having said another word, and a call goes through, which
// is what a restart used to cost: every extension unreachable until it
// happened to refresh, on a system that was up and answering the whole time.
func TestRegistrationsComeBackAfterARestart(t *testing.T) {
	b := newBench(t)
	alice, bob := b.phone(), b.phone()
	alice.mustRegister()
	bob.mustRegister()

	b.restart()

	if got := b.board.Registrar().Count(); got != 2 {
		t.Fatalf("%d registrations came back, want 2", got)
	}
	taken := bob.answerNextCall(5 * time.Second)
	if res := alice.call(bob.ext, alice.offerSDP()); res.status() != 200 {
		t.Fatalf("the call after the restart got %s, want 200", res.start)
	}
	alice.ackCall()
	if _, ok := <-taken; !ok {
		t.Fatal("the callee was never rung, so the restored contact was no good")
	}
}

// A restart is not a reason to give a telephone longer than it asked for. One
// whose registration ran out while the process was away does not come back
// merely because it was written down.
func TestARegistrationThatRanOutDoesNotComeBack(t *testing.T) {
	r := switchboard.NewRegistrar(slog.New(slog.NewTextHandler(io.Discard, nil)))
	now := time.Now()
	back := r.Restore([]switchboard.SavedBinding{
		{Extension: "100001", Contact: "sip:100001@127.0.0.1:5062", Expires: now.Add(-time.Second)},
		{Extension: "100002", Contact: "sip:100002@127.0.0.1:5063", Expires: now.Add(time.Minute)},
		{Extension: "100003", Contact: "not a uri at all", Expires: now.Add(time.Minute)},
	}, now)
	if back != 1 {
		t.Errorf("%d registrations came back, want the one that was still in date", back)
	}
	if _, ok := r.Lookup("100001"); ok {
		t.Error("a registration that had run out came back")
	}
	if _, ok := r.Lookup("100003"); ok {
		t.Error("a registration with an unreadable contact came back")
	}
	b, ok := r.Lookup("100002")
	if !ok {
		t.Fatal("the registration still in date did not come back")
	}
	if got := b.Contact.String(); got != "sip:100002@127.0.0.1:5063" {
		t.Errorf("it came back reachable at %q", got)
	}
}

// ---- calling ----------------------------------------------------------------

func TestACallIsPutThroughAndCutDownToOpus(t *testing.T) {
	b := newBench(t)
	alice, bob := b.phone(), b.phone()
	alice.mustRegister()
	bob.mustRegister()

	taken := bob.answerNextCall(5 * time.Second)
	res := alice.call(bob.ext, alice.offerSDP())
	if res.status() != 200 {
		t.Fatalf("the call got %s, want 200", res.start)
	}
	alice.ackCall()

	invite, ok := <-taken
	if !ok {
		t.Fatal("the callee was never rung")
	}

	// What the callee was shown. The offer named Opus, both G.711s and the
	// keypad tones; only Opus and the tones may survive.
	offer := invite.body
	m := mediaLine(t, offer)
	if got := strings.Fields(m); len(got) != 5 || got[3] != "111" || got[4] != "101" {
		t.Errorf("the callee was offered %q; want only the Opus and telephone-event payloads", m)
	}
	for _, gone := range []string{"PCMA", "PCMU"} {
		if strings.Contains(offer, gone) {
			t.Errorf("%s survived into the offer the callee saw:\n%s", gone, offer)
		}
	}
	for _, want := range []string{"maxplaybackrate=8000", "sprop-maxcapturerate=8000", "stereo=0"} {
		if !strings.Contains(offer, want) {
			t.Errorf("the offer does not ask for %s:\n%s", want, offer)
		}
	}

	// And what the caller was shown coming back. The terms have to be on the
	// answer too, or only one direction is narrowband.
	for _, want := range []string{"maxplaybackrate=8000", "sprop-maxcapturerate=8000"} {
		if !strings.Contains(res.body, want) {
			t.Errorf("the answer does not ask for %s:\n%s", want, res.body)
		}
	}

	// The media address is the telephones' own, untouched: they send the audio
	// to each other and this server never sees a packet of it.
	if want := "c=IN IP4 127.0.0.1"; !strings.Contains(offer, want) {
		t.Errorf("the connection address was rewritten; want %q in\n%s", want, offer)
	}
	if got, want := mediaPort(t, offer), bob.port(); got == want {
		t.Errorf("the offer points at the callee's own port %d, which cannot be right", got)
	}
	if got, want := mediaPort(t, offer), alice.port()+1; got != want {
		t.Errorf("the callee was told to send audio to port %d, want the caller's %d", got, want)
	}

	if got := b.board.Calls().Count(); got != 1 {
		t.Fatalf("%d calls in progress, want 1", got)
	}

	// And putting it down frees both ends.
	byeSeen := bob.expect(3*time.Second, "BYE")
	alice.sendBye(bob.ext)
	if res := alice.waitResponse(3*time.Second, final); res.status() != 200 {
		t.Fatalf("the BYE got %s, want 200", res.start)
	}
	if _, ok := <-byeSeen; !ok {
		t.Fatal("the BYE never reached the other telephone")
	}
	if got := b.board.Calls().Count(); got != 0 {
		t.Errorf("%d calls in progress after the BYE, want 0", got)
	}
}

func TestTheCalleeCanHangUpToo(t *testing.T) {
	b := newBench(t)
	alice, bob := b.phone(), b.phone()
	alice.mustRegister()
	bob.mustRegister()

	taken := bob.answerNextCall(5 * time.Second)
	if res := alice.call(bob.ext, alice.offerSDP()); res.status() != 200 {
		t.Fatalf("the call got %s, want 200", res.start)
	}
	alice.ackCall()
	if _, ok := <-taken; !ok {
		t.Fatal("the callee was never rung")
	}

	byeSeen := alice.expect(3*time.Second, "BYE")
	bob.sendBye(alice.ext)
	if res := bob.waitResponse(3*time.Second, final); res.status() != 200 {
		t.Fatalf("the callee's BYE got %s, want 200", res.start)
	}
	if _, ok := <-byeSeen; !ok {
		t.Fatal("the BYE never reached the caller")
	}
	if got := b.board.Calls().Count(); got != 0 {
		t.Errorf("%d calls in progress, want 0", got)
	}
}

func TestOnlyOneCallAtATime(t *testing.T) {
	b := newBench(t)
	alice, bob, carol := b.phone(), b.phone(), b.phone()
	alice.mustRegister()
	bob.mustRegister()
	carol.mustRegister()

	taken := bob.answerNextCall(5 * time.Second)
	if res := alice.call(bob.ext, alice.offerSDP()); res.status() != 200 {
		t.Fatalf("the first call got %s, want 200", res.start)
	}
	alice.ackCall()
	<-taken

	// Carol rings Bob, who is talking to Alice.
	if res := carol.call(bob.ext, carol.offerSDP()); res.status() != 486 {
		t.Fatalf("a call to somebody already talking got %s, want 486", res.start)
	}
	// And nothing reached Bob, who must not have been disturbed.
	if _, ok := bob.awaitRequest(300*time.Millisecond, "INVITE"); ok {
		t.Error("the second call was put through to a telephone already on one")
	}
}

func TestACallToNobodyIsRefused(t *testing.T) {
	b := newBench(t)
	alice := b.phone()
	alice.mustRegister()

	if res := alice.call("999999", alice.offerSDP()); res.status() != 404 {
		t.Fatalf("a call to an extension nobody has got %s, want 404", res.start)
	}
}

func TestACallToSomebodyNotRegisteredIsRefused(t *testing.T) {
	b := newBench(t)
	alice, bob := b.phone(), b.phone()
	alice.mustRegister() // and Bob does not

	if res := alice.call(bob.ext, alice.offerSDP()); res.status() != 480 {
		t.Fatalf("a call to an unregistered extension got %s, want 480", res.start)
	}
}

func TestAnOfferWithoutOpusIsRefused(t *testing.T) {
	b := newBench(t)
	alice, bob := b.phone(), b.phone()
	alice.mustRegister()
	bob.mustRegister()

	res := alice.call(bob.ext, alice.g711SDP())
	if res.status() != 488 {
		t.Fatalf("a G.711 only offer got %s, want 488", res.start)
	}
	if !strings.Contains(strings.ToLower(res.get("warning")), "opus") {
		t.Errorf("the refusal does not say why: %q", res.get("warning"))
	}
	if _, ok := bob.awaitRequest(300*time.Millisecond, "INVITE"); ok {
		t.Error("a call that cannot be Opus was put through anyway")
	}
}

func TestACallNeedsAnOffer(t *testing.T) {
	b := newBench(t)
	alice, bob := b.phone(), b.phone()
	alice.mustRegister()
	bob.mustRegister()

	if res := alice.call(bob.ext, ""); res.status() != 488 {
		t.Fatalf("an INVITE with no offer got %s, want 488", res.start)
	}
}

func TestRingingYourOwnNumberIsRefused(t *testing.T) {
	b := newBench(t)
	alice := b.phone()
	alice.mustRegister()

	if res := alice.call(alice.ext, alice.offerSDP()); res.status() != 403 {
		t.Fatalf("calling yourself got %s, want 403", res.start)
	}
}

func TestACallCannotBePlacedUnderSomebodyElsesNumber(t *testing.T) {
	b := newBench(t)
	alice, bob, carol := b.phone(), b.phone(), b.phone()
	alice.mustRegister()
	bob.mustRegister()
	carol.mustRegister()

	// Alice proves her own password and writes Carol's number in the From, so
	// that Bob's telephone would show Carol ringing. The caller id is the
	// whole point of a caller id.
	res := alice.callAs(bob.ext, carol.ext, alice.offerSDP())
	if res.status() != 403 {
		t.Fatalf("a call placed under another number got %s, want 403", res.start)
	}
	if _, ok := bob.awaitRequest(300*time.Millisecond, "INVITE"); ok {
		t.Error("the call was put through under a number that was not the caller's")
	}
}

func TestGivingUpBeforeItIsAnswered(t *testing.T) {
	b := newBench(t)
	alice, bob := b.phone(), b.phone()
	alice.mustRegister()
	bob.mustRegister()

	ringing := bob.ringNextCall(5 * time.Second)

	// Place the call and get past the challenge, but do not wait for an
	// answer that is never coming.
	alice.send(alice.inviteRequest(bob.ext, "", alice.offerSDP()))
	challenge := alice.waitResponse(3*time.Second, final)
	if challenge.status() != 407 {
		t.Fatalf("the INVITE got %s, want 407", challenge.start)
	}
	auth := alice.authorize(challenge.get("proxy-authenticate"), "INVITE", "sip:"+bob.ext+"@"+domain)
	alice.ackTo(challenge, bob.ext)
	alice.send(alice.inviteRequest(bob.ext, auth, alice.offerSDP()))

	if _, ok := <-ringing; !ok {
		t.Fatal("the callee was never rung")
	}
	// Wait for the 180 to have come back before giving up, so that this is a
	// cancel of a call in progress rather than a race with one.
	alice.waitResponse(3*time.Second, func(m sipMsg) bool { return m.status() == 180 })

	cancelSeen := bob.expect(3*time.Second, "CANCEL")
	alice.cancel(bob.ext)
	if _, ok := <-cancelSeen; !ok {
		t.Fatal("the cancel never reached the ringing telephone")
	}
}

// A telephone picked up just as the ring timeout gives up on it has raced the
// CANCEL and won. The answer finds its way back to the caller, so the ACK it
// sends has to reach the callee: without it the callee repeats its 200 for half
// a minute and then tears down a call the caller can already hear.
func TestAnAnswerAfterTheRingTimeoutIsStillAcknowledged(t *testing.T) {
	b := newBenchTimeouts(t, 20*time.Millisecond, 0)
	alice, bob := b.phone(), b.phone()
	alice.mustRegister()
	bob.mustRegister()

	ringing := bob.ringNextCall(5 * time.Second)

	alice.send(alice.inviteRequest(bob.ext, "", alice.offerSDP()))
	challenge := alice.waitResponse(3*time.Second, final)
	if challenge.status() != 407 {
		t.Fatalf("the INVITE got %s, want 407", challenge.start)
	}
	auth := alice.authorize(challenge.get("proxy-authenticate"), "INVITE", "sip:"+bob.ext+"@"+domain)
	alice.ackTo(challenge, bob.ext)
	alice.challengeTag = tagIn(challenge.get("to"))
	alice.send(alice.inviteRequest(bob.ext, auth, alice.offerSDP()))

	invite, ok := <-ringing
	if !ok {
		t.Fatal("the callee was never rung")
	}
	alice.waitResponse(3*time.Second, func(m sipMsg) bool { return m.status() == 180 })

	// Nobody picks up for longer than the ring timeout.
	time.Sleep(40 * time.Millisecond)
	b.board.Sweep()

	// And then somebody does.
	bob.respond(invite, "200", "OK", "", bob.answerSDP(invite.body))
	res := alice.waitResponse(3*time.Second, final)
	if res.status() != 200 {
		t.Fatalf("the late answer got %s to the caller, want 200", res.start)
	}
	alice.remember(res)
	alice.ackCall()

	if _, ok := bob.awaitRequest(2*time.Second, "ACK"); !ok {
		t.Fatal("the ACK never reached the callee, so the callee hangs up on a call the caller can hear")
	}

	// The two of them are talking, so the call goes back on the books it was
	// taken off: neither of them is free to be rung by somebody else.
	if got := b.board.Calls().Count(); got != 1 {
		t.Errorf("%d calls are on the books, want the one that is up", got)
	}
}

// The same ACK for a call this server has no record of at all, which is what a
// restart in the middle of a conversation leaves behind. It is routed on what
// it carries, because there is nothing else left to route it on.
func TestTheAckForAForgottenCallStillArrives(t *testing.T) {
	b := newBench(t)
	alice, bob := b.phone(), b.phone()
	alice.mustRegister()
	bob.mustRegister()

	alice.ackForgottenCall(bob.ext)

	if _, ok := bob.awaitRequest(2*time.Second, "ACK"); !ok {
		t.Fatal("the ACK was dropped, so the callee hangs up on a call the caller can hear")
	}
}

// The other kind of ACK, which is the reason the first one cannot simply be
// forwarded on sight. A challenge is refused here and acknowledged here, and
// the extension that was dialled must never see it: it has not been rung, and
// an ACK is how a telephone is told a call it is in has been confirmed.
func TestTheAcknowledgementOfAChallengeGoesNoFurther(t *testing.T) {
	b := newBench(t)
	alice, bob := b.phone(), b.phone()
	alice.mustRegister()
	bob.mustRegister()

	alice.send(alice.inviteRequest(bob.ext, "", alice.offerSDP()))
	challenge := alice.waitResponse(3*time.Second, final)
	if challenge.status() != 407 {
		t.Fatalf("the INVITE got %s, want 407", challenge.start)
	}
	alice.ackTo(challenge, bob.ext)

	if _, ok := bob.awaitRequest(300*time.Millisecond, "ACK"); ok {
		t.Fatal("the acknowledgement of the challenge was passed on to a telephone that was never rung")
	}
}

// A call nobody picks up has to be given up on rather than forgotten. The
// callee is sent the CANCEL the caller never got round to sending, and it is
// the callee that then declares the call over, so both telephones hear it from
// each other rather than from a server neither of them was talking to.
func TestACallNobodyAnswersIsGivenUpOn(t *testing.T) {
	b := newBenchTimeouts(t, 20*time.Millisecond, 0)
	alice, bob := b.phone(), b.phone()
	alice.mustRegister()
	bob.mustRegister()

	ringing := bob.ringNextCall(5 * time.Second)

	alice.send(alice.inviteRequest(bob.ext, "", alice.offerSDP()))
	challenge := alice.waitResponse(3*time.Second, final)
	auth := alice.authorize(challenge.get("proxy-authenticate"), "INVITE", "sip:"+bob.ext+"@"+domain)
	alice.ackTo(challenge, bob.ext)
	alice.challengeTag = tagIn(challenge.get("to"))
	alice.send(alice.inviteRequest(bob.ext, auth, alice.offerSDP()))

	invite, ok := <-ringing
	if !ok {
		t.Fatal("the callee was never rung")
	}
	alice.waitResponse(3*time.Second, func(m sipMsg) bool { return m.status() == 180 })

	// Nobody picks up.
	givenUp := bob.expect(3*time.Second, "CANCEL")
	time.Sleep(40 * time.Millisecond)
	b.board.Sweep()

	cancel, ok := <-givenUp
	if !ok {
		t.Fatal("the telephone was left ringing at nobody")
	}

	// The CANCEL has to name the transaction it is giving up on, or the
	// telephone has no way to tell which of its calls to stop.
	if got, want := requestURI(cancel), requestURI(invite); got != want {
		t.Errorf("the cancel is addressed to %q, want %q", got, want)
	}
	if got, want := cancel.get("call-id"), invite.get("call-id"); got != want {
		t.Errorf("the cancel is for call %q, want %q", got, want)
	}
	if got, want := cancel.all("via"), invite.all("via")[:1]; len(got) != 1 || got[0] != want[0] {
		t.Errorf("the cancel came in on %q, want the one via %q", got, want)
	}
	if got, want := cancel.get("cseq"), strings.Replace(invite.get("cseq"), "INVITE", "CANCEL", 1); got != want {
		t.Errorf("the cancel is %q, want %q", got, want)
	}

	// And the caller hears it from the telephone that was ringing.
	bob.respond(invite, "487", "Request Terminated", "", "")
	res := alice.waitResponse(3*time.Second, final)
	if res.status() != 487 {
		t.Fatalf("the caller got %s, want 487", res.start)
	}

	// Both of them are free to ring somebody else.
	if got := b.board.Calls().Count(); got != 0 {
		t.Errorf("%d calls are still on the books, want 0", got)
	}
}

// requestURI is the middle of a request line.
func requestURI(m sipMsg) string {
	fields := strings.Fields(m.start)
	if len(fields) < 2 {
		return ""
	}
	return fields[1]
}

// A conversation nothing has been heard about for the whole idle timeout is
// signalling that went missing, and both ends have to be let out of it. Only
// forgetting it left a telephone holding a line it would never be told it
// could put down.
func TestACallNothingIsHeardAboutIsHungUp(t *testing.T) {
	b := newBenchTimeouts(t, 0, 20*time.Millisecond)
	alice, bob := b.phone(), b.phone()
	alice.mustRegister()
	bob.mustRegister()

	taken := bob.answerNextCall(5 * time.Second)
	res := alice.call(bob.ext, alice.offerSDP())
	if res.status() != 200 {
		t.Fatalf("the call got %s, want 200", res.start)
	}
	alice.ackCall()
	if _, ok := <-taken; !ok {
		t.Fatal("the callee was never rung")
	}
	bob.waitRequest(2*time.Second, "ACK")

	// The tag the callee answered with is the one both ends file the dialog
	// under, so it is the one a BYE written for either of them has to carry.
	calleeTag := tagIn(res.get("to"))
	if calleeTag == "" {
		t.Fatal("the callee answered without a tag, so there was no dialog to end")
	}

	// And then neither of them says another word.
	hungUp, alsoHungUp := bob.expect(3*time.Second, "BYE"), alice.expect(3*time.Second, "BYE")
	time.Sleep(40 * time.Millisecond)
	b.board.Sweep()

	toCallee, ok := <-hungUp
	if !ok {
		t.Fatal("the callee was left holding a line it will never be told to put down")
	}
	toCaller, ok := <-alsoHungUp
	if !ok {
		t.Fatal("the caller was left holding a line it will never be told to put down")
	}

	// Each of them is sent the BYE the other one never sent, so each has to
	// arrive looking like the far end of the dialog it is in.
	for _, c := range []struct {
		what          string
		bye           sipMsg
		from, to, uri string
	}{
		{"the callee", toCallee, alice.tag, calleeTag, bob.contact()},
		{"the caller", toCaller, calleeTag, alice.tag, alice.contact()},
	} {
		if got := c.bye.get("call-id"); got != alice.callID {
			t.Errorf("%s was sent a bye for call %q, want %q", c.what, got, alice.callID)
		}
		if got := tagIn(c.bye.get("from")); got != c.from {
			t.Errorf("%s was sent a bye from tag %q, want %q", c.what, got, c.from)
		}
		if got := tagIn(c.bye.get("to")); got != c.to {
			t.Errorf("%s was sent a bye to tag %q, want %q", c.what, got, c.to)
		}
		if got := requestURI(c.bye); got != c.uri {
			t.Errorf("%s was sent a bye addressed to %q, want %q", c.what, got, c.uri)
		}
		// Out of order is a bye a telephone answers 500 to and stays up on.
		n, method := cseqOf(t, c.bye)
		if method != "BYE" || n <= alice.cseq {
			t.Errorf("%s was sent a %q, want a BYE numbered above %d", c.what, c.bye.get("cseq"), alice.cseq)
		}
	}

	if got := b.board.Calls().Count(); got != 0 {
		t.Errorf("%d calls are still on the books, want 0", got)
	}
}

// cseqOf reads a sequence number and method apart.
func cseqOf(t *testing.T, m sipMsg) (int, string) {
	t.Helper()
	fields := strings.Fields(m.get("cseq"))
	if len(fields) != 2 {
		t.Fatalf("unreadable cseq %q", m.get("cseq"))
	}
	n, err := strconv.Atoi(fields[0])
	if err != nil {
		t.Fatalf("unreadable cseq %q", m.get("cseq"))
	}
	return n, fields[1]
}

// Both ends of the audio are written down, not just the one in the offer.
//
// The audio never comes through here, so what this server records about it is
// the whole of what can be known from the outside. Keeping only the caller's
// end made a call with sound going one way indistinguishable from a call with
// sound going both, because there was nothing to compare against.
func TestBothEndsOfTheAudioAreRecorded(t *testing.T) {
	b := newBench(t)
	alice, bob := b.phone(), b.phone()
	alice.mustRegister()
	bob.mustRegister()

	taken := bob.answerNextCall(5 * time.Second)
	if res := alice.call(bob.ext, alice.offerSDP()); res.status() != 200 {
		t.Fatalf("the call got %s, want 200", res.start)
	}
	alice.ackCall()
	invite, ok := <-taken
	if !ok {
		t.Fatal("the callee was never rung")
	}

	live := b.board.Calls().All()
	if len(live) != 1 {
		t.Fatalf("%d calls on the books, want 1", len(live))
	}
	call := live[0]

	wantCaller := "127.0.0.1:" + strconv.Itoa(mediaPort(t, invite.body))
	if call.CallerMedia != wantCaller {
		t.Errorf("the caller's audio is recorded as %q, want %q", call.CallerMedia, wantCaller)
	}
	if call.CalleeMedia == "" {
		t.Fatal("the callee's audio was not recorded, so only one direction of the call is visible")
	}
	// Two telephones on one machine differ by port, and a call where the two
	// ends are the same address and port is one telephone talking to itself.
	if call.CalleeMedia == call.CallerMedia {
		t.Errorf("both ends of the audio are recorded as %q", call.CallerMedia)
	}
}

// ---- session timers, RFC 4028 -----------------------------------------------

// A call that asked for nothing is given an interval anyway. Without one the
// two telephones never speak up again and this server cannot tell a
// conversation from a line somebody walked away from.
func TestACallIsGivenASessionIntervalItDidNotAskFor(t *testing.T) {
	b := newBench(t)
	alice, bob := b.phone(), b.phone()
	alice.mustRegister()
	bob.mustRegister()

	ringing := bob.ringNextCall(5 * time.Second)
	alice.send(alice.inviteRequest(bob.ext, "", alice.offerSDP()))
	challenge := alice.waitResponse(3*time.Second, final)
	auth := alice.authorize(challenge.get("proxy-authenticate"), "INVITE", "sip:"+bob.ext+"@"+domain)
	alice.ackTo(challenge, bob.ext)
	alice.challengeTag = tagIn(challenge.get("to"))
	alice.send(alice.inviteRequest(bob.ext, auth, alice.offerSDP()))

	invite, ok := <-ringing
	if !ok {
		t.Fatal("the callee was never rung")
	}
	if got := invite.get("session-expires"); got != "1800" {
		t.Errorf("the callee was offered a session of %q, want 1800", got)
	}
	if got := invite.get("min-se"); got != "90" {
		t.Errorf("the callee was told the minimum is %q, want 90", got)
	}
}

// One that asked for longer than this server will believe in is shortened, and
// one that asked for less than it will accept is refused with the minimum. Who
// refreshes is between the two telephones, so that parameter is carried across
// untouched.
func TestASessionIntervalIsShortenedOrRefused(t *testing.T) {
	for _, c := range []struct {
		name, asked, want string
	}{
		{"longer than this server asks for", "7200;refresher=uac", "1800;refresher=uac"},
		{"shorter, which is the caller's business", "300;refresher=uas", "300;refresher=uas"},
		{"exactly the minimum", "90", "90"},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := newBench(t)
			alice, bob := b.phone(), b.phone()
			alice.mustRegister()
			bob.mustRegister()
			alice.session = c.asked

			ringing := bob.ringNextCall(5 * time.Second)
			alice.send(alice.inviteRequest(bob.ext, "", alice.offerSDP()))
			challenge := alice.waitResponse(3*time.Second, final)
			auth := alice.authorize(challenge.get("proxy-authenticate"), "INVITE", "sip:"+bob.ext+"@"+domain)
			alice.ackTo(challenge, bob.ext)
			alice.challengeTag = tagIn(challenge.get("to"))
			alice.send(alice.inviteRequest(bob.ext, auth, alice.offerSDP()))

			invite, ok := <-ringing
			if !ok {
				t.Fatal("the callee was never rung")
			}
			if got := invite.get("session-expires"); got != c.want {
				t.Errorf("the callee was offered %q, want %q", got, c.want)
			}
		})
	}
}

func TestASessionShorterThanTheMinimumIsRefused(t *testing.T) {
	b := newBench(t)
	alice, bob := b.phone(), b.phone()
	alice.mustRegister()
	bob.mustRegister()
	alice.session = "60"

	rung := bob.ringNextCall(300 * time.Millisecond)
	res := alice.call(bob.ext, alice.offerSDP())
	if res.status() != 422 {
		t.Fatalf("a sixty second session got %s, want 422", res.start)
	}
	if got := res.get("min-se"); got != "90" {
		t.Errorf("the refusal says the minimum is %q, so the caller cannot ask again", got)
	}
	if _, ok := <-rung; ok {
		t.Error("the callee was rung for a call that was refused")
	}
}

// The interval that counts is the one on the answer, because that is the one
// both ends agreed to. A call held to it is hung up when a refresh does not
// arrive; a call between two telephones that said nothing about timers is not,
// because neither of them is going to refresh anything and a quiet call is
// still a call.
func TestOnlyAnAgreedSessionShortensHowLongACallMayGoQuiet(t *testing.T) {
	calls := switchboard.NewCalls()
	refreshing := &switchboard.Call{ID: "refreshing", Caller: "100001", Callee: "100002"}
	quiet := &switchboard.Call{ID: "quiet", Caller: "100003", Callee: "100004"}
	for _, c := range []*switchboard.Call{refreshing, quiet} {
		if _, err := calls.Begin(c); err != nil {
			t.Fatalf("booking %s: %v", c.ID, err)
		}
	}
	calls.Answered("refreshing", switchboard.Answer{Tag: "far", Session: time.Minute})
	calls.Answered("quiet", switchboard.Answer{Tag: "far"})

	// Two minutes later, with an idle timeout of an hour.
	gone := calls.Reap(time.Hour, time.Now().Add(2*time.Minute))
	if len(gone) != 1 || gone[0].ID != "refreshing" {
		t.Fatalf("the sweep took %+v, want only the call that promised to refresh", gone)
	}
	if _, ok := calls.Get("quiet"); !ok {
		t.Error("a call that agreed no interval was hung up for being quiet")
	}
}

// ---- reading a description --------------------------------------------------

func mediaLine(t *testing.T, body string) string {
	t.Helper()
	for _, line := range strings.Split(body, "\r\n") {
		if strings.HasPrefix(line, "m=audio") {
			return line
		}
	}
	t.Fatalf("no audio stream in:\n%s", body)
	return ""
}

func mediaPort(t *testing.T, body string) int {
	t.Helper()
	fields := strings.Fields(mediaLine(t, body))
	port, err := strconv.Atoi(fields[1])
	if err != nil {
		t.Fatalf("unreadable port in %q", fields[1])
	}
	return port
}

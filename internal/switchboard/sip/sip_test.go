package sip

import (
	"strings"
	"testing"
	"time"
)

const invite = "INVITE sip:100456@ws.belfabriek.app SIP/2.0\r\n" +
	"Via: SIP/2.0/UDP 127.0.0.1:5062;rport;branch=z9hG4bKone\r\n" +
	"Via: SIP/2.0/UDP 127.0.0.1:5061;branch=z9hG4bKtwo\r\n" +
	"Max-Forwards: 70\r\n" +
	"f: \"Smith, J\" <sip:100123@ws.belfabriek.app>;tag=abc\r\n" +
	"To: <sip:100456@ws.belfabriek.app>\r\n" +
	"i: a-call-id\r\n" +
	"CSeq: 2 INVITE\r\n" +
	"m: <sip:100123@127.0.0.1:5062;transport=udp>\r\n" +
	"Content-Type: application/sdp\r\n" +
	"Content-Length: 3\r\n\r\nv=0"

func TestParseRequest(t *testing.T) {
	m, err := Parse([]byte(invite))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if m.IsResponse() || m.Method != "INVITE" {
		t.Fatalf("read it as %q", m.String())
	}
	if m.URI.User != "100456" || m.URI.Host != "ws.belfabriek.app" {
		t.Errorf("request uri is %q", m.URI.String())
	}
	if got := string(m.Body); got != "v=0" {
		t.Errorf("body is %q, want %q", got, "v=0")
	}
	if n, method := m.CSeq(); n != 2 || method != "INVITE" {
		t.Errorf("cseq is %d %s", n, method)
	}
	if m.CallID() != "a-call-id" {
		t.Errorf("the compact Call-ID was not expanded: %q", m.CallID())
	}
}

func TestCompactHeadersAreExpanded(t *testing.T) {
	// The compact forms are legal on the wire and unreadable in a log, and
	// anything looking a header up by its real name has to find it.
	m, _ := Parse([]byte(invite))
	if got := m.From().Display; got != "Smith, J" {
		t.Errorf("From display is %q, want %q", got, "Smith, J")
	}
	c, err := ParseNameAddr(m.Header.Get("Contact"))
	if err != nil || c.URI.Port != 5062 {
		t.Errorf("Contact came out %v (%v)", c, err)
	}
}

func TestACommaInADisplayNameIsNotTwoHeaders(t *testing.T) {
	// Via and Record-Route are lists that a comma divides; a display name is
	// text that may contain one, and telling them apart is the whole job.
	got := SplitCommas(`"Smith, J" <sip:a@b>;tag=x`)
	if len(got) != 1 {
		t.Errorf("split a name with a comma into %d entries: %q", len(got), got)
	}
	got = SplitCommas("SIP/2.0/UDP a:1;branch=x, SIP/2.0/UDP b:2;branch=y")
	if len(got) != 2 {
		t.Fatalf("split two vias into %d entries: %q", len(got), got)
	}
}

func TestViaIsAStackAndKeepsItsOrder(t *testing.T) {
	m, _ := Parse([]byte(invite))
	vias := m.Header.Values("Via")
	if len(vias) != 2 || !strings.Contains(vias[0], "5062") {
		t.Fatalf("vias came out as %q", vias)
	}
	// Adding one on top must not disturb what is under it, and taking it off
	// again must give the stack back exactly.
	m.Header.Prepend("Via", "SIP/2.0/UDP proxy:5060;branch=z9hG4bKnew")
	if got := m.Header.Values("Via"); len(got) != 3 || !strings.Contains(got[0], "proxy") {
		t.Fatalf("after pushing: %q", got)
	}
	if _, ok := m.Header.DelFirst("Via"); !ok {
		t.Fatal("could not pop the via back off")
	}
	if got := m.Header.Values("Via"); len(got) != 2 || !strings.Contains(got[0], "5062") {
		t.Errorf("after popping: %q", got)
	}
}

func TestSetFirstLeavesTheRestOfAStackAlone(t *testing.T) {
	// Stamping the top Via with where a request came from must not throw away
	// the Vias underneath it, which are the way back for every response.
	m, _ := Parse([]byte(invite))
	m.Header.SetFirst("Via", "SIP/2.0/UDP 127.0.0.1:5062;received=127.0.0.1;branch=z9hG4bKone")
	got := m.Header.Values("Via")
	if len(got) != 2 {
		t.Fatalf("the stack is %d deep after stamping the top, want 2: %q", len(got), got)
	}
	if !strings.Contains(got[0], "received=") || !strings.Contains(got[1], "5061") {
		t.Errorf("stamping went to the wrong place: %q", got)
	}
}

func TestEncodeAlwaysRecomputesTheLength(t *testing.T) {
	// A proxy that rewrites a body and leaves the old length behind turns the
	// next message on a TCP connection into gibberish.
	m, _ := Parse([]byte(invite))
	m.Body = []byte("v=0\r\nlonger than it was")
	out := string(m.Encode())
	if !strings.Contains(out, "Content-Length: "+itoa(len(m.Body))) {
		t.Errorf("the length was not recomputed:\n%s", out)
	}
	if strings.Count(out, "Content-Length") != 1 {
		t.Errorf("the old length is still in there:\n%s", out)
	}
	back, err := Parse([]byte(out))
	if err != nil {
		t.Fatalf("what was written does not parse: %v", err)
	}
	if string(back.Body) != string(m.Body) {
		t.Errorf("the body did not survive the round trip")
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

func TestParseResponse(t *testing.T) {
	m, err := Parse([]byte("SIP/2.0 486 Busy Here\r\nCall-ID: x\r\nContent-Length: 0\r\n\r\n"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !m.IsResponse() || m.Status != 486 || m.Reason != "Busy Here" {
		t.Errorf("read it as %q", m.String())
	}
}

func TestFoldedHeadersAreJoined(t *testing.T) {
	raw := "OPTIONS sip:a@b SIP/2.0\r\nVia: SIP/2.0/UDP a:1\r\n" +
		"Subject: one\r\n two\r\nContent-Length: 0\r\n\r\n"
	m, err := Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if got := m.Header.Get("Subject"); got != "one two" {
		t.Errorf("folded header came out %q", got)
	}
}

func TestAResponseCarriesTheHeadersThatIdentifyTheTransaction(t *testing.T) {
	m, _ := Parse([]byte(invite))
	res := m.Response(180, "")
	for _, name := range []string{"Via", "From", "To", "Call-ID", "CSeq"} {
		if res.Header.Get(name) == "" {
			t.Errorf("the response dropped %s, so nothing will recognise it", name)
		}
	}
	if got := len(res.Header.Values("Via")); got != 2 {
		t.Errorf("the response carries %d vias, want the request's 2", got)
	}
	if !strings.Contains(res.Header.Get("To"), "tag=") {
		t.Error("a response above 100 needs a tag on the To")
	}
	if got := res.Header.Get("From"); !strings.Contains(got, "tag=abc") {
		t.Errorf("the From tag was not carried over: %q", got)
	}
}

func TestATrying100GetsNoTag(t *testing.T) {
	m, _ := Parse([]byte(invite))
	if strings.Contains(m.Response(100, "").Header.Get("To"), "tag=") {
		t.Error("100 Trying must not put a tag on the To")
	}
}

// ---- addresses ---------------------------------------------------------------

func TestParseURI(t *testing.T) {
	u, err := ParseURI("sip:100123:se;cret@host.example:5062;transport=tcp;lr")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if u.User != "100123" || u.Password != "se;cret" {
		t.Errorf("credentials came out %q / %q", u.User, u.Password)
	}
	if u.Host != "host.example" || u.Port != 5062 {
		t.Errorf("host came out %s:%d", u.Host, u.Port)
	}
	if u.Transport() != "TCP" {
		t.Errorf("transport is %q", u.Transport())
	}
	if !u.HasParam("lr") {
		t.Error("the valueless lr parameter was lost")
	}
}

func TestAURIWithNoTransportIsUDP(t *testing.T) {
	u, _ := ParseURI("sip:a@b")
	if u.Transport() != "UDP" || u.HostPort() != "b:5060" {
		t.Errorf("defaults came out %s %s", u.Transport(), u.HostPort())
	}
}

func TestAValuelessParameterStaysValueless(t *testing.T) {
	u, _ := ParseURI("sip:proxy:5060")
	u.SetFlag("lr")
	if got := u.String(); got != "sip:proxy:5060;lr" {
		t.Errorf("wrote %q, want %q", got, "sip:proxy:5060;lr")
	}
}

func TestIPv6Literals(t *testing.T) {
	u, err := ParseURI("sip:a@[2001:db8::1]:5060")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if u.Host != "2001:db8::1" {
		t.Errorf("host came out %q", u.Host)
	}
	if got := u.String(); got != "sip:a@[2001:db8::1]:5060" {
		t.Errorf("wrote %q", got)
	}
}

func TestParametersAfterTheBracketBelongToTheHeader(t *testing.T) {
	// This is the one that catches everybody: inside the angle brackets the
	// parameters are the URI's, and after them they are the header's.
	n, err := ParseNameAddr(`"A Name" <sip:a@b;transport=tcp>;tag=xyz;expires=300`)
	if err != nil {
		t.Fatal(err)
	}
	if n.Display != "A Name" {
		t.Errorf("display is %q", n.Display)
	}
	if n.URI.Param("transport") != "tcp" {
		t.Error("the transport belongs to the URI and was not found there")
	}
	if n.Tag() != "xyz" || n.Param("expires") != "300" {
		t.Errorf("header parameters came out tag=%q expires=%q", n.Tag(), n.Param("expires"))
	}
	if n.URI.HasParam("tag") {
		t.Error("the tag was put on the URI, where it does not belong")
	}
}

func TestABareAddressEndsAtTheFirstSemicolon(t *testing.T) {
	n, err := ParseNameAddr("sip:a@b;tag=xyz")
	if err != nil {
		t.Fatal(err)
	}
	if n.URI.String() != "sip:a@b" || n.Tag() != "xyz" {
		t.Errorf("came out uri=%q tag=%q", n.URI.String(), n.Tag())
	}
}

func TestViaSendToPrefersWhatWasSeenOverWhatWasClaimed(t *testing.T) {
	// The sender's own idea of its address is the one thing it cannot check,
	// which is why received and rport are written by whoever forwarded it.
	v, err := ParseVia("SIP/2.0/UDP 10.0.0.1:5060;branch=z9hG4bKx;received=203.0.113.9;rport=41234")
	if err != nil {
		t.Fatal(err)
	}
	if got := v.SendTo(); got != "203.0.113.9:41234" {
		t.Errorf("responses would go to %q", got)
	}
	plain, _ := ParseVia("SIP/2.0/TCP host.example;branch=z9hG4bKy")
	if got := plain.SendTo(); got != "host.example:5060" {
		t.Errorf("a via with nothing added would go to %q", got)
	}
}

func TestARequestUriIsNotANameAddr(t *testing.T) {
	if _, err := ParseURI("<sip:a@b>"); err == nil {
		t.Error("angle brackets were accepted as part of a URI")
	}
}

// ---- digest ------------------------------------------------------------------

func TestDigestAcceptsTheRightPasswordAndRefusesTheRest(t *testing.T) {
	a := NewAuthenticator("test.invalid", time.Minute)
	passwords := func(user string) (string, bool) {
		if user == "100123" {
			return "secret", true
		}
		return "", false
	}
	nonce := nonceIn(t, a.Challenge(false))

	good := answer(t, "100123", "secret", "test.invalid", nonce, "REGISTER", "sip:test.invalid")
	if got := a.Check(good, "REGISTER", passwords); got != Accepted {
		t.Errorf("the right password came to %v, want Accepted", got)
	}
	bad := answer(t, "100123", "wrong", "test.invalid", nonce, "REGISTER", "sip:test.invalid")
	if got := a.Check(bad, "REGISTER", passwords); got != Rejected {
		t.Errorf("a wrong password came to %v, want Rejected", got)
	}
	unknown := answer(t, "999999", "secret", "test.invalid", nonce, "REGISTER", "sip:test.invalid")
	if got := a.Check(unknown, "REGISTER", passwords); got != Rejected {
		t.Errorf("an unknown user came to %v, want the same Rejected", got)
	}
	// The digest covers the method: an answer computed for one request must
	// not authorise another.
	if got := a.Check(good, "INVITE", passwords); got != Rejected {
		t.Errorf("a REGISTER answer authorised an INVITE: %v", got)
	}
}

func TestAMadeUpNonceIsRefused(t *testing.T) {
	a := NewAuthenticator("test.invalid", time.Minute)
	passwords := func(string) (string, bool) { return "secret", true }
	creds := answer(t, "100123", "secret", "test.invalid", "a-nonce-nobody-issued", "REGISTER", "sip:test.invalid")
	if got := a.Check(creds, "REGISTER", passwords); got != Rejected {
		t.Errorf("a nonce this server never issued came to %v", got)
	}
}

func TestAnExpiredNonceIsStaleRatherThanWrong(t *testing.T) {
	// The difference matters: stale tells the telephone to try again by
	// itself, and rejected tells it to ask the user for a password that was
	// never wrong.
	a := NewAuthenticator("test.invalid", time.Nanosecond)
	passwords := func(string) (string, bool) { return "secret", true }
	nonce := nonceIn(t, a.Challenge(false))
	time.Sleep(time.Millisecond)
	creds := answer(t, "100123", "secret", "test.invalid", nonce, "REGISTER", "sip:test.invalid")
	if got := a.Check(creds, "REGISTER", passwords); got != Stale {
		t.Errorf("an aged out nonce came to %v, want Stale", got)
	}
	if !strings.Contains(a.Challenge(true), "stale=true") {
		t.Error("the stale challenge does not say so")
	}
}

func nonceIn(t *testing.T, challenge string) string {
	t.Helper()
	c, ok := ParseCredentials(strings.Replace(challenge, "Digest ", "Digest username=x, response=y, ", 1))
	if !ok {
		t.Fatalf("could not read back the challenge %q", challenge)
	}
	return c.Nonce
}

// answer computes the digest the way a telephone would.
func answer(t *testing.T, user, pass, realm, nonce, method, uri string) Credentials {
	t.Helper()
	newHash, _ := hashFor("MD5")
	ha1 := sum(newHash, user, realm, pass)
	ha2 := sum(newHash, method, uri)
	const nc, cnonce = "00000001", "0a4f113b"
	return Credentials{
		Username: user, Realm: realm, Nonce: nonce, URI: uri, Algorithm: "MD5",
		QOP: "auth", NC: nc, CNonce: cnonce,
		Response: sum(newHash, ha1, nonce, nc, cnonce, "auth", ha2),
	}
}

func TestACancelIsBuiltFromTheInviteItGivesUpOn(t *testing.T) {
	m, err := Parse([]byte(invite))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	c := m.Cancel()

	if c.Method != "CANCEL" || c.URI.String() != m.URI.String() {
		t.Errorf("gave up on %s %s, want CANCEL %s", c.Method, c.URI.String(), m.URI.String())
	}
	// Section 9.1: the same call, the same sequence number, the other method.
	if c.CallID() != m.CallID() {
		t.Errorf("call id is %q, want %q", c.CallID(), m.CallID())
	}
	if n, method := c.CSeq(); n != 2 || method != "CANCEL" {
		t.Errorf("cseq is %d %s, want 2 CANCEL", n, method)
	}
	for _, name := range []string{"From", "To", "Max-Forwards"} {
		if got, want := c.Header.Get(name), m.Header.Get(name); got != want {
			t.Errorf("%s is %q, want %q", name, got, want)
		}
	}

	// And the top Via alone, so the answer comes back to the hop that gave up
	// rather than walking all the way home.
	vias := c.Header.Values("Via")
	if len(vias) != 1 || vias[0] != m.Header.Values("Via")[0] {
		t.Errorf("via stack is %q, want just %q", vias, m.Header.Values("Via")[0])
	}
	if len(c.Body) != 0 || c.Header.Get("Content-Type") != "" {
		t.Errorf("a cancel came out with a body: %q", c.String())
	}
	if c.Header.Get("Content-Length") != "0" {
		t.Errorf("content length is %q, want 0", c.Header.Get("Content-Length"))
	}
	if c.Header.Get("Contact") != "" {
		t.Errorf("a cancel came out with a contact on it: %q", c.String())
	}
}

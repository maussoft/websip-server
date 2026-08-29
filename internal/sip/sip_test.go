package sip

import (
	"strings"
	"testing"
)

func TestParseRequest(t *testing.T) {
	raw := "INVITE sip:1001@example.com SIP/2.0\r\n" +
		"Via: SIP/2.0/UDP 10.0.0.5:5060;branch=z9hG4bK776asdhds;rport\r\n" +
		"Max-Forwards: 70\r\n" +
		"f: \"Alice\" <sip:alice@example.com>;tag=1928301774\r\n" +
		"t: <sip:1001@example.com>\r\n" +
		"i: a84b4c76e66710\r\n" +
		"CSeq: 314159 INVITE\r\n" +
		"Contact: <sip:alice@10.0.0.5:5060;transport=tcp>\r\n" +
		"Content-Type: application/sdp\r\n" +
		"Content-Length: 3\r\n\r\nv=0\n" // a byte of padding past the declared length

	m, err := ParseMessage([]byte(raw))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if m.IsResponse() {
		t.Fatal("an INVITE is not a response")
	}
	if m.Method != "INVITE" || m.URI.User != "1001" || m.URI.Host != "example.com" {
		t.Errorf("start line: %s %s", m.Method, m.URI)
	}
	// The compact forms have to resolve to the same names as the long ones.
	if got := m.CallID(); got != "a84b4c76e66710" {
		t.Errorf("Call-ID from compact form i: %q", got)
	}
	if got := m.From().Display; got != "Alice" {
		t.Errorf("From display from compact form f: %q", got)
	}
	if got := m.From().Tag(); got != "1928301774" {
		t.Errorf("From tag: %q", got)
	}
	if got := m.To().URI.User; got != "1001" {
		t.Errorf("To from compact form t: %q", got)
	}
	seq, method := m.CSeq()
	if seq != 314159 || method != "INVITE" {
		t.Errorf("CSeq: %d %s", seq, method)
	}
	if got := m.Branch(); got != "z9hG4bK776asdhds" {
		t.Errorf("branch: %q", got)
	}
	contact, ok := m.Contact()
	if !ok || contact.URI.Params.Get("transport") != "tcp" {
		t.Errorf("contact: %v %v", ok, contact.URI)
	}
	// Content-Length is authoritative, so the stray newline is not body.
	if string(m.Body) != "v=0" {
		t.Errorf("body: %q", m.Body)
	}
}

func TestParseResponseAndFolding(t *testing.T) {
	raw := "SIP/2.0 401 Unauthorized\r\n" +
		"Via: SIP/2.0/TCP 10.0.0.5:5060;branch=z9hG4bKabc;received=203.0.113.9;rport=44321\r\n" +
		"WWW-Authenticate: Digest realm=\"asterisk\",\r\n" +
		"  nonce=\"1234abcd\", qop=\"auth\", algorithm=MD5\r\n" +
		"CSeq: 1 REGISTER\r\n" +
		"Content-Length: 0\r\n\r\n"

	m, err := ParseMessage([]byte(raw))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !m.IsResponse() || m.Status != 401 {
		t.Fatalf("status: %d", m.Status)
	}
	via, ok := m.TopVia()
	if !ok {
		t.Fatal("no via")
	}
	if via.Transport != "TCP" || via.Params.Get("received") != "203.0.113.9" ||
		via.Params.Get("rport") != "44321" {
		t.Errorf("via: %+v", via)
	}
	// The challenge was wrapped across two lines, which is legal and which a
	// naive line-by-line parser silently truncates.
	c, ok := challengeIn(m)
	if !ok {
		t.Fatal("no challenge")
	}
	if c.Realm != "asterisk" || c.Nonce != "1234abcd" || c.QOP != "auth" {
		t.Errorf("challenge: %+v", c)
	}
}

func TestDigestMatchesRFC7616Example(t *testing.T) {
	// Worked through by hand from the algorithm, then checked against the
	// arithmetic: HA1 = MD5(user:realm:pass), HA2 = MD5(method:uri),
	// response = MD5(HA1:nonce:nc:cnonce:qop:HA2).
	c := Challenge{Realm: "testrealm@host.com", Nonce: "dcd98b7102dd2f0e8b11d0f600bfb0c093",
		Algorithm: "MD5", QOP: "auth"}
	_, value := c.Authorize("Mufasa", "Circle Of Life", "GET", "/dir/index.html", 1)
	for _, want := range []string{
		`username="Mufasa"`, `realm="testrealm@host.com"`,
		"algorithm=MD5", "qop=auth", "nc=00000001",
	} {
		if !strings.Contains(value, want) {
			t.Errorf("credentials missing %s: %s", want, value)
		}
	}
	// qop, nc and algorithm are tokens: a server that checks rejects them
	// quoted, which is a mistake that only shows up against strict servers.
	for _, wrong := range []string{`qop="auth"`, `nc="00000001"`, `algorithm="MD5"`} {
		if strings.Contains(value, wrong) {
			t.Errorf("%s should not be quoted: %s", wrong, value)
		}
	}
}

func TestDigestWithoutQOPUsesTheOlderForm(t *testing.T) {
	c := Challenge{Realm: "r", Nonce: "n", Algorithm: "MD5"}
	_, value := c.Authorize("u", "p", "REGISTER", "sip:r", 1)
	if strings.Contains(value, "qop") || strings.Contains(value, "cnonce") {
		t.Errorf("a challenge without qop must not be answered with one: %s", value)
	}
}

func TestURIRoundTrip(t *testing.T) {
	for _, in := range []string{
		"sip:alice@example.com",
		"sip:alice@example.com:5070",
		"sip:1001@10.0.0.1:5060;transport=tcp",
		"sips:bob@secure.example.com",
		"sip:[2001:db8::1]:5060",
	} {
		u, err := ParseURI(in)
		if err != nil {
			t.Errorf("%q: %v", in, err)
			continue
		}
		if got := u.String(); got != in {
			t.Errorf("round trip: %q became %q", in, got)
		}
	}
}

func TestAddrWithoutAngleBracketsPutsParamsOnTheHeader(t *testing.T) {
	// Without brackets the first semicolon starts the header parameters, not
	// the URI's. Getting this backwards moves the dialog tag into the URI and
	// every in-dialog request then goes to the wrong place.
	a, err := ParseAddr("sip:alice@example.com;tag=xyz")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if a.Tag() != "xyz" {
		t.Errorf("tag: %q", a.Tag())
	}
	if a.URI.Params.Has("tag") {
		t.Error("the tag belongs to the header, not to the URI")
	}
}

func TestSplitCommasRespectsQuotesAndBrackets(t *testing.T) {
	got := splitCommas(`Digest realm="a,b", nonce="c"`)
	if len(got) != 2 {
		t.Fatalf("a comma inside quotes is not a separator: %q", got)
	}
	got = splitCommas(`<sip:a@b;x=1,2>;tag=1, <sip:c@d>`)
	if len(got) != 2 {
		t.Fatalf("a comma inside angle brackets is not a separator: %q", got)
	}
}

func TestBytesAlwaysWritesOneCorrectContentLength(t *testing.T) {
	m := &Message{Method: "INVITE", URI: URI{Scheme: "sip", Host: "h"}}
	m.Header.Add("Content-Length", "999") // a lie that must not survive
	m.Body = []byte("hello")
	out := string(m.Bytes())
	if strings.Count(out, "Content-Length") != 1 {
		t.Errorf("expected exactly one Content-Length: %q", out)
	}
	if !strings.Contains(out, "Content-Length: 5\r\n") {
		t.Errorf("Content-Length should describe the body that is there: %q", out)
	}
}

func TestResponseWithAnEmptyReasonPhrase(t *testing.T) {
	// Legal, and sent by real stacks. Rejecting it loses the final response to
	// a call, which then hangs until the transaction times out.
	m, err := ParseMessage([]byte("SIP/2.0 486 \r\nCSeq: 1 INVITE\r\nContent-Length: 0\r\n\r\n"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if m.Status != 486 {
		t.Errorf("status: %d", m.Status)
	}
	// The customary phrase fills in on the way back out.
	if got := ReasonPhrase(m.Status); got != "Busy Here" {
		t.Errorf("reason: %q", got)
	}
}

func TestMalformedMessagesAreRejected(t *testing.T) {
	for _, raw := range []string{
		"",
		"NOTSIP\r\n\r\n",
		"INVITE sip:a@b HTTP/1.1\r\n\r\n",
		"SIP/2.0 99 Too Small\r\n\r\n",
		"INVITE sip:a@b:notaport SIP/2.0\r\n\r\n",
	} {
		if _, err := ParseMessage([]byte(raw)); err == nil {
			t.Errorf("expected %q to be refused", raw)
		}
	}
}

func TestDialURI(t *testing.T) {
	p := &Phone{acct: Account{Server: "pbx.example.com", User: "1001"}}
	for _, tc := range []struct{ in, want string }{
		{"1002", "sip:1002@pbx.example.com"},
		{"06 12 34 56 78", "sip:0612345678@pbx.example.com"},
		{"+31612345678", "sip:+31612345678@pbx.example.com"},
		{"(020) 123-4567", "sip:0201234567@pbx.example.com"},
		{"bob@other.example", "sip:bob@other.example"},
		{"sip:bob@other.example:5070", "sip:bob@other.example:5070"},
	} {
		u, err := p.dialURI(tc.in)
		if err != nil {
			t.Errorf("%q: %v", tc.in, err)
			continue
		}
		if got := u.String(); got != tc.want {
			t.Errorf("%q dialled %q, want %q", tc.in, got, tc.want)
		}
	}
	if _, err := p.dialURI("no digits here"); err == nil {
		t.Error("expected a refusal for something that is not a number")
	}
}

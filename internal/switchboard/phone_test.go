package switchboard_test

import (
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// testPhone is a telephone in about three hundred lines: enough SIP to
// register, place a call, take one, and put it down again.
//
// It is written from the RFC rather than built on internal/sip on purpose. A
// stack tested against itself agrees with itself and proves nothing, so this
// formats and parses its own messages.
type testPhone struct {
	t      *testing.T
	conn   *net.UDPConn
	server *net.UDPAddr

	ext, pass, domain, name string
	// fromExt is the number written into the From. It is the phone's own
	// except in the one test that checks a call cannot be placed under
	// somebody else's.
	fromExt string

	callID string
	tag    string
	toTag  string
	// challengeTag is the tag a proxy put on its refusal. A real telephone
	// records the tag off any response and puts it on the retry, so the
	// second INVITE of a challenged call carries one even though no dialog
	// exists yet. Reproducing that is the whole point of it being here.
	challengeTag string
	cseq         int
	// session is what this telephone puts on its Session-Expires, if
	// anything. RFC 4028 lets it ask, and lets the proxy have the last word.
	session string
	routes  []string // the record-route set, as it came off the wire
	target  string   // the far end's contact, where in-dialog requests are aimed
	offered string   // the offer this phone last sent or received

	mu        sync.Mutex
	requests  chan sipMsg
	responses chan sipMsg
	closed    chan struct{}
}

func newPhone(t *testing.T, server *net.UDPAddr, ext, pass, domain string) *testPhone {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("phone %s: listen: %v", ext, err)
	}
	p := &testPhone{
		t: t, conn: conn, server: server,
		ext: ext, pass: pass, domain: domain, name: "Phone " + ext, fromExt: ext,
		callID:    "call-" + ext + "-" + strconv.FormatInt(time.Now().UnixNano(), 36),
		tag:       "tag-" + ext,
		requests:  make(chan sipMsg, 16),
		responses: make(chan sipMsg, 32),
		closed:    make(chan struct{}),
	}
	go p.read()
	t.Cleanup(func() { close(p.closed); conn.Close() })
	return p
}

func (p *testPhone) port() int { return p.conn.LocalAddr().(*net.UDPAddr).Port }

func (p *testPhone) contact() string {
	return "sip:" + p.ext + "@127.0.0.1:" + strconv.Itoa(p.port())
}

func (p *testPhone) read() {
	buf := make([]byte, 65535)
	for {
		n, _, err := p.conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		m := parseSIP(string(buf[:n]))
		ch := p.requests
		if m.isResponse() {
			ch = p.responses
		}
		select {
		case ch <- m:
		default:
		}
	}
}

func (p *testPhone) send(raw string) {
	if _, err := p.conn.WriteToUDP([]byte(raw), p.server); err != nil {
		p.t.Errorf("phone %s: send: %v", p.ext, err)
	}
}

// ---- the smallest SIP parser that can run a telephone ----------------------

type sipMsg struct {
	start  string
	header map[string][]string
	body   string
}

func parseSIP(raw string) sipMsg {
	m := sipMsg{header: map[string][]string{}}
	head, body, _ := strings.Cut(raw, "\r\n\r\n")
	m.body = body
	lines := strings.Split(head, "\r\n")
	m.start = lines[0]
	for _, line := range lines[1:] {
		name, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(name))
		m.header[key] = append(m.header[key], strings.TrimSpace(value))
	}
	return m
}

func (m sipMsg) isResponse() bool { return strings.HasPrefix(m.start, "SIP/2.0") }
func (m sipMsg) method() string   { return strings.Fields(m.start)[0] }
func (m sipMsg) get(name string) string {
	if v := m.header[name]; len(v) > 0 {
		return v[0]
	}
	return ""
}
func (m sipMsg) all(name string) []string { return m.header[name] }

func (m sipMsg) status() int {
	fields := strings.Fields(m.start)
	if len(fields) < 2 {
		return 0
	}
	n, _ := strconv.Atoi(fields[1])
	return n
}

// uriIn pulls the URI out of a header that may be a name-addr. Trimming angle
// brackets is not enough: the parameters after the closing one belong to the
// header rather than to the URI.
func uriIn(header string) string {
	if open := strings.IndexByte(header, '<'); open >= 0 {
		if end := strings.IndexByte(header[open:], '>'); end >= 0 {
			return header[open+1 : open+end]
		}
	}
	return strings.TrimSpace(strings.Split(header, ";")[0])
}

// tagSuffix writes a tag onto a header, or nothing when there is none.
func tagSuffix(tag string) string {
	if tag == "" {
		return ""
	}
	return ";tag=" + tag
}

func tagIn(header string) string {
	for _, part := range strings.Split(header, ";")[1:] {
		if k, v, ok := strings.Cut(strings.TrimSpace(part), "="); ok && k == "tag" {
			return v
		}
	}
	return ""
}

// ---- waiting ---------------------------------------------------------------

func (p *testPhone) waitResponse(d time.Duration, want func(sipMsg) bool) sipMsg {
	p.t.Helper()
	deadline := time.After(d)
	for {
		select {
		case m := <-p.responses:
			if want(m) {
				return m
			}
		case <-deadline:
			p.t.Fatalf("phone %s: nothing that matched arrived in %s", p.ext, d)
			return sipMsg{}
		}
	}
}

// awaitRequest is the form that may be called off the test goroutine, where
// Fatalf is not allowed to be.
func (p *testPhone) awaitRequest(d time.Duration, method string) (sipMsg, bool) {
	deadline := time.After(d)
	for {
		select {
		case m := <-p.requests:
			if m.method() == method {
				return m, true
			}
		case <-deadline:
			return sipMsg{}, false
		}
	}
}

func (p *testPhone) waitRequest(d time.Duration, method string) sipMsg {
	p.t.Helper()
	m, ok := p.awaitRequest(d, method)
	if !ok {
		p.t.Fatalf("phone %s: no %s arrived in %s", p.ext, method, d)
	}
	return m
}

// final skips the provisional responses, which say a call is on its way and
// nothing about whether it worked.
func final(m sipMsg) bool { return m.status() >= 200 }

// ---- digest ----------------------------------------------------------------

func md5hex(s string) string { h := md5.Sum([]byte(s)); return hex.EncodeToString(h[:]) }

// authorize answers a challenge the way RFC 7616 says, from scratch.
func (p *testPhone) authorize(challenge, method, uri string) string {
	field := func(name string) string {
		for _, part := range strings.Split(challenge, ",") {
			k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
			if ok && strings.EqualFold(strings.TrimPrefix(k, "Digest "), name) {
				return strings.Trim(strings.TrimSpace(v), `"`)
			}
		}
		return ""
	}
	realm, nonce, qop := field("realm"), field("nonce"), field("qop")
	ha1 := md5hex(p.ext + ":" + realm + ":" + p.pass)
	ha2 := md5hex(method + ":" + uri)
	out := fmt.Sprintf(`Digest username="%s", realm="%s", nonce="%s", uri="%s"`,
		p.ext, realm, nonce, uri)
	if strings.Contains(qop, "auth") {
		cnonce, nc := "0a4f113b", "00000001"
		response := md5hex(ha1 + ":" + nonce + ":" + nc + ":" + cnonce + ":auth:" + ha2)
		out += fmt.Sprintf(`, qop=auth, nc=%s, cnonce="%s", response="%s"`, nc, cnonce, response)
	} else {
		out += fmt.Sprintf(`, response="%s"`, md5hex(ha1+":"+nonce+":"+ha2))
	}
	out += ", algorithm=MD5"
	return out
}

// ---- registering ------------------------------------------------------------

func (p *testPhone) registerRequest(auth string, expires int) string {
	p.cseq++
	uri := "sip:" + p.domain
	req := "REGISTER " + uri + " SIP/2.0\r\n" +
		"Via: SIP/2.0/UDP 127.0.0.1:" + strconv.Itoa(p.port()) +
		";rport;branch=z9hG4bKreg" + strconv.Itoa(p.cseq) + p.ext + "\r\n" +
		"Max-Forwards: 70\r\n" +
		`From: "` + p.name + `" <sip:` + p.ext + "@" + p.domain + ">;tag=" + p.tag + "\r\n" +
		"To: <sip:" + p.ext + "@" + p.domain + ">\r\n" +
		"Call-ID: reg-" + p.callID + "\r\n" +
		"CSeq: " + strconv.Itoa(p.cseq) + " REGISTER\r\n" +
		"Contact: <" + p.contact() + ">\r\n" +
		"Expires: " + strconv.Itoa(expires) + "\r\n" +
		"User-Agent: test-phone\r\n"
	if auth != "" {
		req += "Authorization: " + auth + "\r\n"
	}
	return req + "Content-Length: 0\r\n\r\n"
}

// register does the whole two step: the challenge, then the answer.
func (p *testPhone) register(expires int) sipMsg {
	p.t.Helper()
	p.send(p.registerRequest("", expires))
	challenge := p.waitResponse(3*time.Second, final)
	if challenge.status() != 401 {
		return challenge
	}
	auth := p.authorize(challenge.get("www-authenticate"), "REGISTER", "sip:"+p.domain)
	p.send(p.registerRequest(auth, expires))
	return p.waitResponse(3*time.Second, final)
}

func (p *testPhone) mustRegister() {
	p.t.Helper()
	res := p.register(300)
	if res.status() != 200 {
		p.t.Fatalf("phone %s: registration got %s", p.ext, res.start)
	}
}

// ---- calling ---------------------------------------------------------------

// offerSDP is what a browser telephone offers: Opus first, then the two G.711s,
// then the keypad tones. Cutting it down to Opus alone is the server's job, and
// offering the others is how a test can see it done.
func (p *testPhone) offerSDP() string {
	return "v=0\r\n" +
		"o=- 1 1 IN IP4 127.0.0.1\r\ns=-\r\n" +
		"c=IN IP4 127.0.0.1\r\nt=0 0\r\n" +
		"m=audio " + strconv.Itoa(p.port()+1) + " RTP/AVP 111 8 0 101\r\n" +
		"a=rtpmap:111 opus/48000/2\r\n" +
		"a=fmtp:111 useinbandfec=1;maxaveragebitrate=24000;stereo=0;sprop-stereo=0\r\n" +
		"a=rtpmap:8 PCMA/8000\r\n" +
		"a=rtpmap:0 PCMU/8000\r\n" +
		"a=rtpmap:101 telephone-event/8000\r\n" +
		"a=fmtp:101 0-16\r\n" +
		"a=ptime:20\r\na=sendrecv\r\n"
}

// g711SDP offers no Opus at all, which is the one thing this server will not
// put a call through on.
func (p *testPhone) g711SDP() string {
	return "v=0\r\n" +
		"o=- 1 1 IN IP4 127.0.0.1\r\ns=-\r\n" +
		"c=IN IP4 127.0.0.1\r\nt=0 0\r\n" +
		"m=audio " + strconv.Itoa(p.port()+1) + " RTP/AVP 8 0\r\n" +
		"a=rtpmap:8 PCMA/8000\r\na=rtpmap:0 PCMU/8000\r\n" +
		"a=ptime:20\r\na=sendrecv\r\n"
}

func (p *testPhone) inviteRequest(callee, auth, body string) string {
	p.cseq++
	req := "INVITE sip:" + callee + "@" + p.domain + " SIP/2.0\r\n" +
		"Via: SIP/2.0/UDP 127.0.0.1:" + strconv.Itoa(p.port()) +
		";rport;branch=z9hG4bKinv" + p.callID + "\r\n" +
		"Max-Forwards: 70\r\n" +
		`From: "` + p.name + `" <sip:` + p.fromExt + "@" + p.domain + ">;tag=" + p.tag + "\r\n" +
		"To: <sip:" + callee + "@" + p.domain + ">" + tagSuffix(p.challengeTag) + "\r\n" +
		"Call-ID: " + p.callID + "\r\n" +
		"CSeq: " + strconv.Itoa(p.cseq) + " INVITE\r\n" +
		"Contact: <" + p.contact() + ">\r\n" +
		"Allow: INVITE, ACK, BYE, CANCEL, OPTIONS, INFO\r\n" +
		"Supported: timer\r\n"
	if p.session != "" {
		req += "Session-Expires: " + p.session + "\r\n"
	}
	if auth != "" {
		req += "Proxy-Authorization: " + auth + "\r\n"
	}
	req += "Content-Type: application/sdp\r\n" +
		"Content-Length: " + strconv.Itoa(len(body)) + "\r\n\r\n" + body
	return req
}

// call places one and returns the first final response, having answered the
// proxy's challenge on the way.
func (p *testPhone) call(callee, body string) sipMsg {
	p.t.Helper()
	p.offered = body
	p.send(p.inviteRequest(callee, "", body))
	res := p.waitResponse(3*time.Second, final)
	if res.status() == 407 {
		auth := p.authorize(res.get("proxy-authenticate"), "INVITE", "sip:"+callee+"@"+p.domain)
		p.ackTo(res, callee)
		// The tag off the refusal goes on the retry, which is what a real
		// telephone does and what a proxy must not mistake for a call it
		// already knows about.
		p.challengeTag = tagIn(res.get("to"))
		p.send(p.inviteRequest(callee, auth, body))
		res = p.waitResponse(5*time.Second, final)
	}
	p.remember(res)
	return res
}

// callAs places a call authenticated as this telephone but with somebody
// else's number written in the From, which is the caller id a call is
// answered on the strength of.
func (p *testPhone) callAs(callee, claimed, body string) sipMsg {
	p.t.Helper()
	was := p.fromExt
	p.fromExt = claimed
	defer func() { p.fromExt = was }()
	return p.call(callee, body)
}

// remember keeps what a response says about where the rest of this call has to
// be sent: the far end's contact, and the proxies that asked to stay in the
// path.
func (p *testPhone) remember(m sipMsg) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if t := tagIn(m.get("to")); t != "" {
		p.toTag = t
	}
	if c := m.get("contact"); c != "" {
		p.target = uriIn(c)
	}
	// A UAC reads the route set off the response in reverse: RFC 3261 12.1.2.
	rr := m.all("record-route")
	p.routes = p.routes[:0]
	for i := len(rr) - 1; i >= 0; i-- {
		p.routes = append(p.routes, rr[i])
	}
}

func (p *testPhone) routeHeaders() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := ""
	for _, r := range p.routes {
		out += "Route: " + r + "\r\n"
	}
	return out
}

// ackTo acknowledges a failure, which travels no further than the hop that
// produced it and so carries the original request URI.
func (p *testPhone) ackTo(res sipMsg, callee string) {
	req := "ACK sip:" + callee + "@" + p.domain + " SIP/2.0\r\n" +
		"Via: SIP/2.0/UDP 127.0.0.1:" + strconv.Itoa(p.port()) +
		";branch=z9hG4bKinv" + p.callID + "\r\n" +
		"Max-Forwards: 70\r\n" +
		"From: " + res.get("from") + "\r\n" +
		"To: " + res.get("to") + "\r\n" +
		"Call-ID: " + p.callID + "\r\n" +
		"CSeq: " + strconv.Itoa(p.cseq) + " ACK\r\n" +
		"Content-Length: 0\r\n\r\n"
	p.send(req)
}

// ackCall acknowledges an answered call, which goes end to end and so follows
// the route set.
func (p *testPhone) ackCall() {
	p.mu.Lock()
	target, toTag := p.target, p.toTag
	p.mu.Unlock()
	req := "ACK " + target + " SIP/2.0\r\n" +
		"Via: SIP/2.0/UDP 127.0.0.1:" + strconv.Itoa(p.port()) +
		";branch=z9hG4bKack" + p.callID + "\r\n" +
		"Max-Forwards: 70\r\n" +
		p.routeHeaders() +
		`From: "` + p.name + `" <sip:` + p.ext + "@" + p.domain + ">;tag=" + p.tag + "\r\n" +
		"To: <sip:" + strings.SplitN(strings.TrimPrefix(target, "sip:"), "@", 2)[0] +
		"@" + p.domain + ">;tag=" + toTag + "\r\n" +
		"Call-ID: " + p.callID + "\r\n" +
		"CSeq: " + strconv.Itoa(p.cseq) + " ACK\r\n" +
		"Content-Length: 0\r\n\r\n"
	p.send(req)
}

// sendBye sends the BYE that ends a call from this end. The answer to it is
// waited for separately, because the other telephone has to be driven in
// between and both of them are the test's own goroutine.
func (p *testPhone) sendBye(peer string) {
	p.mu.Lock()
	target, toTag := p.target, p.toTag
	p.mu.Unlock()
	p.cseq++
	req := "BYE " + target + " SIP/2.0\r\n" +
		"Via: SIP/2.0/UDP 127.0.0.1:" + strconv.Itoa(p.port()) +
		";rport;branch=z9hG4bKbye" + p.callID + strconv.Itoa(p.cseq) + "\r\n" +
		"Max-Forwards: 70\r\n" +
		p.routeHeaders() +
		`From: "` + p.name + `" <sip:` + p.ext + "@" + p.domain + ">;tag=" + p.tag + "\r\n" +
		"To: <sip:" + peer + "@" + p.domain + ">;tag=" + toTag + "\r\n" +
		"Call-ID: " + p.callID + "\r\n" +
		"CSeq: " + strconv.Itoa(p.cseq) + " BYE\r\n" +
		"Content-Length: 0\r\n\r\n"
	p.send(req)
}

// cancel gives up on a call that has not been answered.
func (p *testPhone) cancel(callee string) {
	req := "CANCEL sip:" + callee + "@" + p.domain + " SIP/2.0\r\n" +
		"Via: SIP/2.0/UDP 127.0.0.1:" + strconv.Itoa(p.port()) +
		";branch=z9hG4bKinv" + p.callID + "\r\n" +
		"Max-Forwards: 70\r\n" +
		`From: "` + p.name + `" <sip:` + p.ext + "@" + p.domain + ">;tag=" + p.tag + "\r\n" +
		"To: <sip:" + callee + "@" + p.domain + ">\r\n" +
		"Call-ID: " + p.callID + "\r\n" +
		"CSeq: " + strconv.Itoa(p.cseq) + " CANCEL\r\n" +
		"Content-Length: 0\r\n\r\n"
	p.send(req)
}

// ackForgottenCall sends the ACK that confirms a call this server has no
// record of, which is what a restart in the middle of a conversation leaves
// behind. It is addressed the way an end to end ACK is, at the extension that
// answered rather than at the one that was dialled.
func (p *testPhone) ackForgottenCall(callee string) {
	req := "ACK sip:" + callee + "@" + p.domain + " SIP/2.0\r\n" +
		"Via: SIP/2.0/UDP 127.0.0.1:" + strconv.Itoa(p.port()) +
		";branch=z9hG4bKack-forgotten\r\n" +
		"Max-Forwards: 70\r\n" +
		`From: "` + p.name + `" <sip:` + p.ext + "@" + p.domain + ">;tag=" + p.tag + "\r\n" +
		"To: <sip:" + callee + "@" + p.domain + ">;tag=far-end\r\n" +
		"Call-ID: forgotten-" + p.callID + "\r\n" +
		"CSeq: 1 ACK\r\n" +
		"Content-Length: 0\r\n\r\n"
	p.send(req)
}

// ---- being called -----------------------------------------------------------

// answerSDP replies naming only what was offered, keeping the far end's own
// payload numbers, which are the only ones it will recognise.
func (p *testPhone) answerSDP(offer string) string {
	pt := "111"
	for _, line := range strings.Split(offer, "\r\n") {
		if strings.HasPrefix(line, "a=rtpmap:") && strings.Contains(strings.ToLower(line), "opus") {
			pt = strings.TrimPrefix(strings.Fields(line)[0], "a=rtpmap:")
		}
	}
	return "v=0\r\no=- 2 2 IN IP4 127.0.0.1\r\ns=-\r\n" +
		"c=IN IP4 127.0.0.1\r\nt=0 0\r\n" +
		"m=audio " + strconv.Itoa(p.port()+1) + " RTP/AVP " + pt + "\r\n" +
		"a=rtpmap:" + pt + " opus/48000/2\r\n" +
		"a=fmtp:" + pt + " useinbandfec=1;stereo=0;sprop-stereo=0\r\n" +
		"a=ptime:20\r\na=sendrecv\r\n"
}

// respond replies to a request that arrived, echoing the headers that identify
// the transaction.
func (p *testPhone) respond(m sipMsg, status, reason string, extra, body string) {
	to := m.get("to")
	if !strings.Contains(to, "tag=") {
		to += ";tag=uas-" + p.ext
	}
	out := "SIP/2.0 " + status + " " + reason + "\r\n"
	for _, v := range m.all("via") {
		out += "Via: " + v + "\r\n"
	}
	for _, v := range m.all("record-route") {
		out += "Record-Route: " + v + "\r\n"
	}
	out += "From: " + m.get("from") + "\r\n" +
		"To: " + to + "\r\n" +
		"Call-ID: " + m.get("call-id") + "\r\n" +
		"CSeq: " + m.get("cseq") + "\r\n" +
		"Contact: <" + p.contact() + ">\r\n"
	if extra != "" {
		out += extra
	}
	if body != "" {
		out += "Content-Type: application/sdp\r\n"
	}
	out += "Content-Length: " + strconv.Itoa(len(body)) + "\r\n\r\n" + body
	p.send(out)
}

// noteCall remembers what a call arriving says about where the rest of it goes.
func (p *testPhone) noteCall(invite sipMsg) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.callID = invite.get("call-id")
	p.target = uriIn(invite.get("contact"))
	p.toTag = "uas-" + p.ext
	// A UAS reads the route set off the request in the order it arrives:
	// RFC 3261 12.1.1.
	p.routes = append(p.routes[:0], invite.all("record-route")...)
	p.offered = invite.body
}

// answerNextCall waits to be rung, rings, and answers, on a goroutine of its
// own so that the telephone placing the call can be driven at the same time.
// The channel carries the INVITE as it arrived, which is what a test looks at
// to see what the server did to the offer on the way through; a call that
// never came closes it empty.
func (p *testPhone) answerNextCall(d time.Duration) <-chan sipMsg {
	seen := make(chan sipMsg, 1)
	go func() {
		defer close(seen)
		invite, ok := p.awaitRequest(d, "INVITE")
		if !ok {
			return
		}
		p.noteCall(invite)
		p.respond(invite, "180", "Ringing", "", "")
		p.respond(invite, "200", "OK", "", p.answerSDP(invite.body))
		seen <- invite
	}()
	return seen
}

// refuseNextCall rings and then says no, which is what a declined call does.
func (p *testPhone) refuseNextCall(d time.Duration, status, reason string) <-chan sipMsg {
	seen := make(chan sipMsg, 1)
	go func() {
		defer close(seen)
		invite, ok := p.awaitRequest(d, "INVITE")
		if !ok {
			return
		}
		p.noteCall(invite)
		p.respond(invite, status, reason, "", "")
		seen <- invite
	}()
	return seen
}

// ringNextCall rings and leaves it ringing, which is the call a caller gives
// up on.
func (p *testPhone) ringNextCall(d time.Duration) <-chan sipMsg {
	seen := make(chan sipMsg, 1)
	go func() {
		defer close(seen)
		invite, ok := p.awaitRequest(d, "INVITE")
		if !ok {
			return
		}
		p.noteCall(invite)
		p.respond(invite, "180", "Ringing", "", "")
		seen <- invite
	}()
	return seen
}

// expect waits for one request and says yes to it, which is all a telephone
// does with a BYE.
func (p *testPhone) expect(d time.Duration, method string) <-chan sipMsg {
	seen := make(chan sipMsg, 1)
	go func() {
		defer close(seen)
		m, ok := p.awaitRequest(d, method)
		if !ok {
			return
		}
		p.respond(m, "200", "OK", "", "")
		seen <- m
	}()
	return seen
}

package phone

import (
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// testPBX is a telephone system in about two hundred lines: enough SIP to
// challenge a registration, ring a phone and carry a call.
//
// It is written from the RFC rather than built on internal/sip on purpose.
// A stack tested against itself agrees with itself and proves nothing, so this
// parses and formats its own messages, the same way the WebSocket tests drive
// the server with a client of their own.
type testPBX struct {
	t    *testing.T
	conn *net.UDPConn
	rtp  *net.UDPConn

	realm string
	user  string
	pass  string

	// refuse makes every INVITE fail with this status instead of being
	// answered, which is what a wrong number or a busy extension does. It is
	// set from the test and read on the switch's own goroutine.
	refuse atomic.Int32

	// regs counts the REGISTERs that got as far as being answered, which is
	// how a test sees whether a reconnecting page dropped its registration
	// and made a new one.
	regs atomic.Int32

	// seen counts every REGISTER that arrived, answered or not, which is what
	// a registrar being hammered would be counting.
	seen atomic.Int32

	// stonewall makes every REGISTER get a 401 carrying a nonce it has never
	// used before, which is what a registrar does to a phone whose password is
	// wrong. Answering each one as it arrives is an endless loop at network
	// speed, and the phone must not.
	stonewall atomic.Bool
	nonces    atomic.Int32

	// contacts is every distinct binding this switch was asked to hold. A
	// registrar that keeps only the newest is what makes a second device steal
	// the first one's calls, so a test needs to see how many there are.
	contacts map[string]bool

	mu         sync.Mutex
	contact    string       // where the phone said it can be reached
	contactUDP *net.UDPAddr // and where its packets actually came from
	registered chan struct{}
	invited    chan map[string]string // headers of an INVITE the phone sent us
	answered   chan string            // the SDP the phone answered with
	byes       chan struct{}
	statuses   chan int // every response the phone sent to one of our INVITEs
	rtpFrom    chan int // payload sizes as they arrive
	regOnce    sync.Once
}

func newTestPBX(t *testing.T, user, pass string) *testPBX {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("pbx: listen: %v", err)
	}
	rtpConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("pbx: rtp listen: %v", err)
	}
	p := &testPBX{
		t: t, conn: conn, rtp: rtpConn,
		realm: "test.invalid", user: user, pass: pass,
		registered: make(chan struct{}, 4),
		invited:    make(chan map[string]string, 4),
		answered:   make(chan string, 4),
		byes:       make(chan struct{}, 4),
		statuses:   make(chan int, 16),
		contacts:   map[string]bool{},
		rtpFrom:    make(chan int, 4096),
	}
	go p.serve()
	go p.readRTP()
	t.Cleanup(func() { conn.Close(); rtpConn.Close() })
	return p
}

func (p *testPBX) addr() string {
	a := p.conn.LocalAddr().(*net.UDPAddr)
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(a.Port))
}

func (p *testPBX) rtpPort() int { return p.rtp.LocalAddr().(*net.UDPAddr).Port }

// ---- the smallest SIP parser that can run a switchboard --------------------

type sipMsg struct {
	start  string
	header map[string]string // last value wins, which is all this needs
	order  []string
	body   string
}

func parseSIP(raw string) sipMsg {
	m := sipMsg{header: map[string]string{}}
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
		m.header[key] = strings.TrimSpace(value)
		m.order = append(m.order, key)
	}
	return m
}

func (m sipMsg) method() string { return strings.Fields(m.start)[0] }

// uriIn pulls the URI out of a header that may be a name-addr. Trimming angle
// brackets is not enough: the parameters after the closing one belong to the
// header rather than to the URI, and a URI carrying them is not a URI.
func uriIn(header string) string {
	if open := strings.IndexByte(header, '<'); open >= 0 {
		if close := strings.IndexByte(header[open:], '>'); close >= 0 {
			return header[open+1 : open+close]
		}
	}
	return strings.TrimSpace(strings.Split(header, ";")[0])
}

func (p *testPBX) serve() {
	buf := make([]byte, 65535)
	for {
		n, from, err := p.conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		raw := string(buf[:n])
		if strings.TrimSpace(raw) == "" {
			continue // a keepalive
		}
		m := parseSIP(raw)
		if strings.HasPrefix(m.start, "SIP/2.0") {
			p.onResponse(m)
			continue
		}
		p.onRequest(m, from)
	}
}

// reply builds a response echoing the headers that identify the transaction.
func (p *testPBX) reply(m sipMsg, to *net.UDPAddr, status, extra, body string) {
	toHdr := m.header["to"]
	if status >= "200" && !strings.Contains(toHdr, "tag=") {
		toHdr += ";tag=pbxtag"
	}
	out := "SIP/2.0 " + status + "\r\n" +
		"Via: " + m.header["via"] + ";received=127.0.0.1\r\n" +
		"From: " + m.header["from"] + "\r\n" +
		"To: " + toHdr + "\r\n" +
		"Call-ID: " + m.header["call-id"] + "\r\n" +
		"CSeq: " + m.header["cseq"] + "\r\n"
	if extra != "" {
		out += extra
	}
	if body != "" {
		out += "Content-Type: application/sdp\r\n"
	}
	out += "Content-Length: " + strconv.Itoa(len(body)) + "\r\n\r\n" + body
	p.conn.WriteToUDP([]byte(out), to)
}

func (p *testPBX) onRequest(m sipMsg, from *net.UDPAddr) {
	switch m.method() {
	case "REGISTER":
		p.onRegister(m, from)
	case "INVITE":
		// The phone is calling us.
		p.mu.Lock()
		p.contactUDP = from
		p.mu.Unlock()
		p.reply(m, from, "100 Trying", "", "")
		select {
		case p.invited <- m.header:
		default:
		}
		if code := int(p.refuse.Load()); code != 0 {
			// Straight to a final response, with no ringing in between: the
			// switch already knows this call is not happening.
			p.reply(m, from, strconv.Itoa(code)+" "+refusalPhrase(code), "", "")
			return
		}
		p.reply(m, from, "180 Ringing", "Contact: <sip:pbx@"+p.addr()+">\r\n", "")
		go func() {
			time.Sleep(150 * time.Millisecond)
			p.startRTPTo(m.body)
			p.reply(m, from, "200 OK",
				"Contact: <sip:pbx@"+p.addr()+">\r\n", p.sdp())
		}()
	case "ACK":
		// Nothing to do; the call is up.
	case "BYE":
		p.reply(m, from, "200 OK", "", "")
		select {
		case p.byes <- struct{}{}:
		default:
		}
	case "CANCEL":
		p.reply(m, from, "200 OK", "", "")
	default:
		p.reply(m, from, "200 OK", "", "")
	}
}

func (p *testPBX) onResponse(m sipMsg) {
	status := strings.Fields(m.start)[1]
	if strings.Contains(strings.ToUpper(m.header["cseq"]), "INVITE") {
		if code, err := strconv.Atoi(status); err == nil {
			select {
			case p.statuses <- code:
			default:
			}
		}
	}
	if status == "200" && strings.Contains(strings.ToUpper(m.header["cseq"]), "INVITE") {
		select {
		case p.answered <- m.body:
		default:
		}
		p.startRTPTo(m.body)
		// A 2xx to an INVITE is acknowledged in a transaction of its own.
		contact := uriIn(m.header["contact"])
		p.mu.Lock()
		to := p.contactUDP
		p.mu.Unlock()
		if to != nil {
			seq := strings.Fields(m.header["cseq"])[0]
			ack := "ACK " + contact + " SIP/2.0\r\n" +
				"Via: SIP/2.0/UDP " + p.addr() + ";branch=z9hG4bKack" + seq + "\r\n" +
				"From: " + m.header["from"] + "\r\n" +
				"To: " + m.header["to"] + "\r\n" +
				"Call-ID: " + m.header["call-id"] + "\r\n" +
				"CSeq: " + seq + " ACK\r\nContent-Length: 0\r\n\r\n"
			p.conn.WriteToUDP([]byte(ack), to)
		}
	}
}

func (p *testPBX) onRegister(m sipMsg, from *net.UDPAddr) {
	p.seen.Add(1)
	auth := m.header["authorization"]
	if p.stonewall.Load() {
		// A fresh nonce every time, so "have I answered this one already" is
		// no defence at all.
		nonce := "nonce-" + strconv.Itoa(int(p.nonces.Add(1)))
		p.reply(m, from, "401 Unauthorized",
			`WWW-Authenticate: Digest realm="`+p.realm+
				`", nonce="`+nonce+`", algorithm=MD5, qop="auth"`+"\r\n", "")
		return
	}
	if auth == "" {
		p.reply(m, from, "401 Unauthorized",
			`WWW-Authenticate: Digest realm="`+p.realm+
				`", nonce="testnonce", algorithm=MD5, qop="auth"`+"\r\n", "")
		return
	}
	if !p.digestOK(auth, "REGISTER") {
		p.t.Errorf("pbx: the phone's credentials did not check out: %s", auth)
		p.reply(m, from, "403 Forbidden", "", "")
		return
	}
	p.mu.Lock()
	p.contact = uriIn(m.header["contact"])
	p.contacts[p.contact] = true
	p.contactUDP = from
	p.mu.Unlock()

	expires := m.header["expires"]
	if expires == "0" {
		p.reply(m, from, "200 OK", "Expires: 0\r\n", "")
		return
	}
	p.reply(m, from, "200 OK",
		"Contact: <"+p.contact+">;expires=300\r\nExpires: 300\r\n", "")
	p.regs.Add(1)
	p.regOnce.Do(func() { close(p.registered) })
}

// digestOK recomputes the response the way a registrar would.
func (p *testPBX) digestOK(auth, method string) bool {
	get := func(name string) string {
		for _, part := range strings.Split(auth, ",") {
			k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
			if ok && strings.EqualFold(strings.TrimPrefix(k, "Digest "), name) {
				return strings.Trim(strings.TrimSpace(v), `"`)
			}
		}
		return ""
	}
	sum := func(s string) string { h := md5.Sum([]byte(s)); return hex.EncodeToString(h[:]) }
	ha1 := sum(p.user + ":" + p.realm + ":" + p.pass)
	ha2 := sum(method + ":" + get("uri"))
	var want string
	if qop := get("qop"); qop != "" {
		want = sum(ha1 + ":" + get("nonce") + ":" + get("nc") + ":" +
			get("cnonce") + ":" + qop + ":" + ha2)
	} else {
		want = sum(ha1 + ":" + get("nonce") + ":" + ha2)
	}
	return want == get("response")
}

// ---- calling the phone ------------------------------------------------------

func (p *testPBX) sdp() string {
	return "v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=-\r\nc=IN IP4 127.0.0.1\r\nt=0 0\r\n" +
		"m=audio " + strconv.Itoa(p.rtpPort()) + " RTP/AVP 8 0 101\r\n" +
		"a=rtpmap:8 PCMA/8000\r\na=rtpmap:0 PCMU/8000\r\n" +
		"a=rtpmap:101 telephone-event/8000\r\na=fmtp:101 0-16\r\n" +
		"a=ptime:20\r\na=sendrecv\r\n"
}

// ring places a call at the phone, using the contact it registered.
func (p *testPBX) ring(callID, fromNumber string) {
	p.mu.Lock()
	contact, to := p.contact, p.contactUDP
	p.mu.Unlock()
	if to == nil {
		p.t.Fatal("pbx: the phone has not registered, so there is nowhere to ring")
	}
	body := p.sdp()
	invite := "INVITE " + contact + " SIP/2.0\r\n" +
		"Via: SIP/2.0/UDP " + p.addr() + ";branch=z9hG4bK" + callID + "\r\n" +
		"Max-Forwards: 70\r\n" +
		`From: "Test Caller" <sip:` + fromNumber + "@" + p.realm + ">;tag=pbxcaller\r\n" +
		"To: <" + contact + ">\r\n" +
		"Call-ID: " + callID + "\r\n" +
		"CSeq: 1 INVITE\r\n" +
		"Contact: <sip:pbx@" + p.addr() + ">\r\n" +
		"Content-Type: application/sdp\r\n" +
		"Content-Length: " + strconv.Itoa(len(body)) + "\r\n\r\n" + body
	p.conn.WriteToUDP([]byte(invite), to)
}

// refusalPhrase is the text a switch puts next to a refusal.
func refusalPhrase(code int) string {
	switch code {
	case 404:
		return "Not Found"
	case 486:
		return "Busy Here"
	case 603:
		return "Decline"
	}
	return "Refused"
}

// bye ends a call from the switch's side, which is the other way a call ends.
func (p *testPBX) bye(callID, contact string) {
	p.mu.Lock()
	to := p.contactUDP
	p.mu.Unlock()
	if to == nil {
		return
	}
	req := "BYE " + contact + " SIP/2.0\r\n" +
		"Via: SIP/2.0/UDP " + p.addr() + ";branch=z9hG4bKbye" + callID + "\r\n" +
		"Max-Forwards: 70\r\n" +
		"From: <sip:pbx@" + p.realm + ">;tag=pbxcaller\r\n" +
		"To: <" + contact + ">;tag=whatever\r\n" +
		"Call-ID: " + callID + "\r\n" +
		"CSeq: 2 BYE\r\nContent-Length: 0\r\n\r\n"
	p.conn.WriteToUDP([]byte(req), to)
}

// ---- the audio --------------------------------------------------------------

func (p *testPBX) readRTP() {
	buf := make([]byte, 2048)
	for {
		n, _, err := p.rtp.ReadFromUDP(buf)
		if err != nil {
			return
		}
		if n > 12 {
			select {
			case p.rtpFrom <- n - 12:
			default:
			}
		}
	}
}

// startRTPTo begins sending A-law silence to the address in a description,
// which is what gives the browser something to receive.
func (p *testPBX) startRTPTo(body string) {
	host, port := "", 0
	for _, line := range strings.Split(body, "\r\n") {
		if strings.HasPrefix(line, "c=IN IP4 ") {
			host = strings.TrimSpace(strings.TrimPrefix(line, "c=IN IP4 "))
		}
		if strings.HasPrefix(line, "m=audio ") {
			fmt.Sscanf(line, "m=audio %d", &port)
		}
	}
	if host == "" || port == 0 {
		p.t.Errorf("pbx: no address in the description: %q", body)
		return
	}
	dst := &net.UDPAddr{IP: net.ParseIP(host), Port: port}
	go func() {
		payload := make([]byte, 160)
		for i := range payload {
			payload[i] = 0xd5 // A-law silence
		}
		pkt := make([]byte, 12+len(payload))
		pkt[0], pkt[1] = 0x80, 8 // version 2, payload type 8 (PCMA)
		copy(pkt[12:], payload)
		var seq uint16
		var ts uint32
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
		for i := 0; i < 250; i++ { // five seconds is plenty for any test
			<-tick.C
			pkt[2], pkt[3] = byte(seq>>8), byte(seq)
			pkt[4], pkt[5], pkt[6], pkt[7] = byte(ts>>24), byte(ts>>16), byte(ts>>8), byte(ts)
			if _, err := p.rtp.WriteToUDP(pkt, dst); err != nil {
				return
			}
			seq++
			ts += 160
		}
	}()
}

package outside

import (
	"bytes"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mevdschee/websip-server/internal/audio"
	"github.com/mevdschee/websip-server/internal/core"
)

// provider is the other end of a line: enough SIP to test with, written here
// rather than with internal/sip, which would only agree with itself.
type provider struct {
	t        *testing.T
	conn     *net.UDPConn
	rtp      *net.UDPConn
	password string

	mu      sync.Mutex
	client  *net.UDPAddr
	contact string
	got     []string // the first line of everything, and the body after it
	// onInvite answers a call of the client.
	onInvite func(m message)
	packets  [][]byte
}

type message struct {
	first, body string
	header      map[string]string
}

func read(raw string) message {
	head, body, _ := strings.Cut(raw, "\r\n\r\n")
	lines := strings.Split(head, "\r\n")
	m := message{first: lines[0], body: body, header: map[string]string{}}
	for _, l := range lines[1:] {
		k, v, _ := strings.Cut(l, ":")
		m.header[strings.ToLower(k)] = strings.TrimSpace(v)
	}
	return m
}

func local(t *testing.T) *net.UDPConn {
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func newProvider(t *testing.T) *provider {
	return &provider{t: t, conn: local(t), rtp: local(t)}
}

// serve begins once a test has said how it is to behave.
func (p *provider) serve() {
	go func() {
		buf := make([]byte, 65535)
		for {
			n, from, err := p.conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if n > 4 {
				p.heard(read(string(buf[:n])), from)
			}
		}
	}()
	go func() {
		buf := make([]byte, 2048)
		for {
			n, err := p.rtp.Read(buf)
			if err != nil {
				return
			}
			p.mu.Lock()
			p.packets = append(p.packets, bytes.Clone(buf[:n]))
			p.mu.Unlock()
		}
	}()
}

func port(c *net.UDPConn) int { return c.LocalAddr().(*net.UDPAddr).Port }

func (p *provider) heard(m message, from *net.UDPAddr) {
	p.mu.Lock()
	p.client = from
	p.got = append(p.got, m.first+"\n"+m.body)
	onInvite := p.onInvite
	p.mu.Unlock()
	switch method, _, _ := strings.Cut(m.first, " "); method {
	case "REGISTER":
		if !strings.Contains(m.header["authorization"], "response=") {
			p.reply(m, "401 Unauthorized", `WWW-Authenticate: Digest realm="r", nonce="n"`, "")
			return
		}
		if p.password == "wrong" {
			p.reply(m, "403 Forbidden", "", "")
			return
		}
		p.mu.Lock()
		p.contact = strings.Trim(strings.Split(m.header["contact"], ";")[0], "<>")
		p.mu.Unlock()
		p.reply(m, "200 OK", "Expires: 300", "")
	case "INVITE":
		onInvite(m)
	case "BYE", "CANCEL":
		p.reply(m, "200 OK", "", "")
	case "SIP/2.0":
		if strings.Contains(m.first, " 200") && strings.Contains(m.header["cseq"], "INVITE") {
			p.request("ACK", "in1", "")
		}
	}
}

func (p *provider) send(s string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.conn.WriteToUDP([]byte(s), p.client)
}

func (p *provider) reply(m message, status, extra, body string) {
	if extra != "" {
		extra += "\r\n"
	}
	if body != "" {
		extra += "Content-Type: application/sdp\r\n"
	}
	p.send(fmt.Sprintf("SIP/2.0 %s\r\nVia: %s\r\nFrom: %s\r\nTo: %s;tag=p\r\nCall-ID: %s\r\nCSeq: %s\r\nContact: <sip:p@127.0.0.1:%d>\r\n%sContent-Length: %d\r\n\r\n%s",
		status, m.header["via"], m.header["from"], m.header["to"], m.header["call-id"], m.header["cseq"], port(p.conn), extra, len(body), body))
}

func (p *provider) request(method, id, body string) {
	seq := 1
	if method == "BYE" {
		seq = 2
	}
	p.mu.Lock()
	contact := p.contact
	p.mu.Unlock()
	p.send(fmt.Sprintf("%s %s SIP/2.0\r\nVia: SIP/2.0/UDP 127.0.0.1:%d;branch=z9hG4bK%s%s\r\nFrom: \"Jan\" <sip:+31612345678@x>;tag=c\r\nTo: <%s>\r\nCall-ID: %s\r\nCSeq: %d %s\r\nContact: <sip:p@127.0.0.1:%d>\r\nContent-Type: application/sdp\r\nContent-Length: %d\r\n\r\n%s",
		method, contact, port(p.conn), id, map[bool]string{true: "ack"}[method == "ACK"], contact, id, seq, method, port(p.conn), len(body), body))
}

func (p *provider) sdp(host string) string {
	return fmt.Sprintf("v=0\r\nc=IN IP4 %s\r\nm=audio %d RTP/AVP 8 101\r\na=rtpmap:101 telephone-event/8000\r\n", host, port(p.rtp))
}

func (p *provider) saw(part string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, s := range p.got {
		if strings.Contains(s, part) {
			return true
		}
	}
	return false
}

// owner writes down what it hears.
type owner struct {
	mu     sync.Mutex
	events []string
	last   core.Outside
	frames [][]byte
}

func (o *owner) note(c core.Outside, format string, a ...any) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.events = append(o.events, strings.TrimSpace(fmt.Sprintf(format, a...)))
	if c != nil {
		o.last = c
	}
}
func (o *owner) LineState(s, d string) { o.note(nil, "%s %s", s, d) }
func (o *owner) LineIncoming(c core.Outside, from, name, codec string) {
	o.note(c, "incoming %s %s %s", from, name, codec)
}
func (o *owner) LineEarly(c core.Outside, codec string)  { o.note(c, "early %s", codec) }
func (o *owner) LineUp(c core.Outside, codec string)     { o.note(c, "up %s", codec) }
func (o *owner) LineEnded(c core.Outside, why, d string) { o.note(c, "ended %s %s", why, d) }
func (o *owner) LineAudio(_ core.Outside, f []byte) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.frames = append(o.frames, f)
}
func (o *owner) call() core.Outside { o.mu.Lock(); defer o.mu.Unlock(); return o.last }
func (o *owner) heard(what string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, e := range o.events {
		if e == what {
			return true
		}
	}
	return false
}

func until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("waited in vain for %s", what)
		}
	}
}

func (o *owner) expect(t *testing.T, what string) {
	t.Helper()
	defer func() {
		if t.Failed() {
			o.mu.Lock()
			t.Logf("heard %q", o.events)
			o.mu.Unlock()
		}
	}()
	until(t, what, func() bool { return o.heard(what) })
}

func connect(t *testing.T, p *provider, extra string) (*Lines, core.Line, *owner) {
	t.Helper()
	p.serve()
	l := New(Config{AllowLocal: true, RTPLow: 41000, RTPHigh: 41100, PublicHost: "127.0.0.1"})
	o := &owner{}
	n, err := l.Open(fmt.Sprintf("<sip:1001@127.0.0.1:%d>%s", port(p.conn), extra), `s;"e`, o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { n.Close(); l.Wait(5 * time.Second) })
	return l, n, o
}

func TestALineRegistersAndSignsOff(t *testing.T) {
	p := newProvider(t)
	l, n, o := connect(t, p, "")
	o.expect(t, "registered")
	n.Close()
	l.Wait(5 * time.Second)
	p.mu.Lock()
	defer p.mu.Unlock()
	if last := p.got[len(p.got)-1]; !strings.HasPrefix(last, "REGISTER") || len(p.got) < 3 {
		t.Errorf("the last thing said was %q", last)
	}
}

func TestAProviderThatRefuses(t *testing.T) {
	p := newProvider(t)
	p.password = "wrong"
	_, _, o := connect(t, p, "")
	o.expect(t, "failed 403 Forbidden")
}

func TestCallingOut(t *testing.T) {
	p := newProvider(t)
	p.onInvite = func(m message) {
		p.reply(m, "183 Session Progress", "", p.sdp("127.0.0.1"))
		time.Sleep(100 * time.Millisecond)
		p.reply(m, "200 OK", "", p.sdp("127.0.0.1"))
	}
	_, n, o := connect(t, p, ";regint=0")
	o.expect(t, "outbound")
	c := n.Dial("+31201234567")
	o.expect(t, "early pcma")
	o.expect(t, "up pcma")
	if !p.saw("INVITE sip:+31201234567@127.0.0.1") {
		t.Error("another number was dialled")
	}

	speech := bytes.Repeat([]byte{0x55}, 160)
	c.Audio(audio.Frame(audio.TypePCMU, 1, speech)) // not what was agreed
	c.Audio(audio.Frame(audio.TypePCMA, 7, speech))
	c.Audio(audio.Frame(audio.TypePCMA, 9, speech)) // 8 was lost
	until(t, "the audio", func() bool { p.mu.Lock(); defer p.mu.Unlock(); return len(p.packets) == 2 })
	p.mu.Lock()
	a, b := p.packets[0], p.packets[1]
	client := p.packets[0]
	p.mu.Unlock()
	if !bytes.Equal(a[12:], speech) || client[1]&0x7f != 8 {
		t.Errorf("sent %v", a[:12])
	}
	if passed := int(b[6])<<8 | int(b[7]) - (int(a[6])<<8 | int(a[7])); passed&0xffff != 320 {
		t.Errorf("the clock moved by %d", passed&0xffff)
	}

	c.Hangup("hangup")
	until(t, "the goodbye", func() bool { return p.saw("BYE ") })
}

func TestHowCallsOutEnd(t *testing.T) {
	for status, want := range map[string]string{
		"486 Busy Here": "ended busy", "603 Decline": "ended declined", "480 Gone": "ended no-answer",
		"404 Not Found": "ended failed 404 Not Found",
	} {
		p := newProvider(t)
		p.onInvite = func(m message) { p.reply(m, status, "", "") }
		_, n, o := connect(t, p, "")
		o.expect(t, "registered")
		n.Dial("123")
		o.expect(t, want)
	}
}

// Somebody can pick up at the moment the call is given up on. It costs money
// until it is ended.
func TestACallThatIsAnsweredWhileItIsCancelled(t *testing.T) {
	p := newProvider(t)
	ringing := make(chan message, 1)
	p.onInvite = func(m message) { p.reply(m, "180 Ringing", "", ""); ringing <- m }
	_, n, o := connect(t, p, "")
	o.expect(t, "registered")
	c := n.Dial("123")
	m := <-ringing
	time.Sleep(50 * time.Millisecond)
	c.Hangup("hangup")
	until(t, "the cancel", func() bool { return p.saw("CANCEL ") })
	time.Sleep(50 * time.Millisecond)
	if p.saw("BYE ") || p.saw("ACK ") {
		t.Fatal("the answer to the cancel was taken for somebody picking up")
	}
	p.reply(m, "200 OK", "", p.sdp("127.0.0.1"))
	until(t, "the goodbye", func() bool { return p.saw("ACK ") && p.saw("BYE ") })
}

func TestBeingCalled(t *testing.T) {
	p := newProvider(t)
	_, _, o := connect(t, p, "")
	o.expect(t, "registered")
	p.request("INVITE", "in1", p.sdp("127.0.0.1"))
	o.expect(t, "incoming +31612345678 Jan pcma")
	until(t, "the ringing", func() bool { return p.saw("180 ") })
	o.call().Answer()
	until(t, "the answer", func() bool { return p.saw("200 OK\nv=0") })

	var to int
	p.mu.Lock()
	for _, s := range p.got {
		if i := strings.Index(s, "m=audio "); i >= 0 {
			fmt.Sscanf(s[i:], "m=audio %d", &to)
		}
	}
	p.mu.Unlock()
	packet := append([]byte{0x80, 8, 0xff, 0xff, 0, 0, 0, 0, 0, 0, 0, 1}, bytes.Repeat([]byte{1}, 160)...)
	for i := 0; i < 2; i++ {
		p.rtp.WriteToUDP(packet, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: to})
		packet[2], packet[3] = 0, 0 // 65535 is followed by 0
	}
	until(t, "the audio", func() bool { o.mu.Lock(); defer o.mu.Unlock(); return len(o.frames) == 2 })
	o.mu.Lock()
	defer o.mu.Unlock()
	if f := o.frames[1]; !bytes.Equal(f[:5], []byte{audio.TypePCMA, 0, 1, 0, 0}) {
		t.Errorf("the second frame began with %v", f[:5])
	}
}

func TestTheOtherSideHangsUp(t *testing.T) {
	p := newProvider(t)
	_, _, o := connect(t, p, "")
	o.expect(t, "registered")
	p.request("INVITE", "in1", p.sdp("127.0.0.1"))
	o.expect(t, "incoming +31612345678 Jan pcma")
	p.request("BYE", "in1", "")
	o.expect(t, "ended hangup")
}

func TestDeclining(t *testing.T) {
	for reason, want := range map[string]string{"busy": "486 ", "declined": "603 ", "no-answer": "480 "} {
		p := newProvider(t)
		_, _, o := connect(t, p, "")
		o.expect(t, "registered")
		p.request("INVITE", "in1", p.sdp("127.0.0.1"))
		o.expect(t, "incoming +31612345678 Jan pcma")
		o.call().Hangup(reason)
		until(t, want, func() bool { return p.saw("SIP/2.0 " + want) })
	}
}

func TestThisNetworkIsOutOfReach(t *testing.T) {
	l := New(Config{RTPLow: 41000, RTPHigh: 41100})
	for _, host := range []string{"127.0.0.1", "192.168.1.1:5070", "[::1]", "169.254.169.254"} {
		if _, err := l.Check("sip:a@"+host, "x"); err == nil {
			t.Errorf("%s was accepted", host)
		}
	}
	if _, err := l.Check("<sip:a@8.8.8.8>;outbound=\"sip:10.0.0.1\"", "x"); err == nil {
		t.Error("a proxy on this network was accepted")
	}
	// A name says nothing until it is looked up.
	for _, transport := range []string{"udp", "tcp"} {
		o := &owner{}
		n, err := l.Open("<sip:a@localhost;transport="+transport+">", "x", o)
		if err != nil {
			t.Fatal(err)
		}
		o.expect(t, "failed that server is not on the public internet")
		n.Dial("123")
		o.expect(t, "ended failed the line cannot be used now")
		n.Close()
	}
	l.Wait(5 * time.Second)
}

func TestAudioOnlyGoesToThePublicInternet(t *testing.T) {
	n := &line{lines: New(Config{})}
	p := &provider{rtp: local(t)}
	for _, host := range []string{"127.0.0.1", "10.0.0.1", "localhost", "example.com"} {
		if _, _, err := n.choose([]byte(p.sdp(host))); err == nil {
			t.Errorf("audio would be sent to %s", host)
		}
	}
	if _, _, err := n.choose([]byte(p.sdp("8.8.8.8"))); err != nil {
		t.Error(err)
	}
}

func TestWhatIsWrongWithAnAccount(t *testing.T) {
	l := New(Config{})
	for _, bad := range []string{"", "1001", "sip:pbx.example", "<sip:a@b.example;transport=tls>", "\"a\x01\" <sip:a@b.example>"} {
		if _, err := l.Check(bad, ""); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
	got, err := l.Check("<sip:1001:old@pbx.example:5070;transport=tcp>;regint=0;auth_user=login", "new")
	want := core.LineInfo{Address: "sip:1001@pbx.example", Server: "pbx.example", Port: 5070, User: "1001", Login: "login", Transport: "tcp"}
	if err != nil || got != want {
		t.Errorf("%+v %v", got, err)
	}
}

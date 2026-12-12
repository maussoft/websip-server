package sip

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Addr is one end of the wire: which protocol, and where.
//
// A proxy is not a phone. A phone talks to one place and can keep a single
// connection to it; this talks to every telephone registered on it, so where a
// message goes has to travel with the message.
type Addr struct {
	Proto string // "UDP" or "TCP"
	Host  string
	Port  int
}

func (a Addr) String() string {
	return a.Proto + " " + net.JoinHostPort(a.Host, strconv.Itoa(a.Port))
}

// HostPort is the address without the protocol in front of it.
func (a Addr) HostPort() string { return net.JoinHostPort(a.Host, strconv.Itoa(a.Port)) }

// Zero reports an address that names nowhere.
func (a Addr) Zero() bool { return a.Host == "" || a.Port == 0 }

// AddrOf turns what a listener reports into one of these.
func AddrOf(proto string, a net.Addr) Addr {
	switch v := a.(type) {
	case *net.UDPAddr:
		return Addr{Proto: "UDP", Host: v.IP.String(), Port: v.Port}
	case *net.TCPAddr:
		return Addr{Proto: "TCP", Host: v.IP.String(), Port: v.Port}
	}
	host, port, _ := splitHostPort(a.String())
	return Addr{Proto: strings.ToUpper(proto), Host: host, Port: port}
}

// maxDatagram bounds a UDP message. Anything larger is a fragmented mess that
// no telephone has any business sending.
const maxDatagram = 65535

// tcpIdle is how long a connection with nothing on it is kept. A registered
// phone refreshes well inside this, so what it actually closes is the sockets
// of things that connected once and went away.
const tcpIdle = 10 * time.Minute

// Transport carries messages over UDP and TCP at the same address.
//
// Both are always on. Which one a message goes out over is whichever one it
// arrived on, or whichever the registration was made on: a phone that
// registered over TCP is reachable on that connection and nowhere else, since
// nothing can dial back into a socket it did not open.
type Transport struct {
	log     *slog.Logger
	handle  func(*Message, Addr)
	udp     *net.UDPConn
	tcp     net.Listener
	advert  Addr // what to put in a Via, a Contact and a Record-Route
	mu      sync.Mutex
	conns   map[string]net.Conn
	closing bool
	wg      sync.WaitGroup
}

// Listen binds UDP and TCP on one address. The handler is called on the
// reading goroutine, one per connection and one for all of UDP, so it must not
// block on anything that needs another message to arrive first.
func Listen(addr string, host string, log *slog.Logger, handle func(*Message, Addr)) (*Transport, error) {
	udpAddr, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		return nil, fmt.Errorf("sip: resolve %s: %w", addr, err)
	}
	uc, err := net.ListenUDP("udp", udpAddr)
	if err != nil {
		return nil, fmt.Errorf("sip: listen udp %s: %w", addr, err)
	}
	local := uc.LocalAddr().(*net.UDPAddr)
	// TCP follows the port UDP actually got rather than the one that was
	// asked for. They are the same number in the ordinary case and are not
	// when the port asked for was zero, where letting each pick its own would
	// give a server that advertises one address and answers on another.
	bindHost, _, err := net.SplitHostPort(addr)
	if err != nil {
		uc.Close()
		return nil, fmt.Errorf("sip: %s: %w", addr, err)
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(bindHost, strconv.Itoa(local.Port)))
	if err != nil {
		uc.Close()
		return nil, fmt.Errorf("sip: listen tcp %s: %w", addr, err)
	}
	if host == "" {
		host = advertisable(local.IP)
	}
	t := &Transport{
		log: log, handle: handle, udp: uc, tcp: ln,
		advert: Addr{Proto: "UDP", Host: host, Port: local.Port},
		conns:  map[string]net.Conn{},
	}
	t.wg.Add(2)
	go t.readUDP()
	go t.acceptTCP()
	return t, nil
}

// advertisable turns the address actually bound into one worth putting in a
// header. A wildcard bind says nothing about where anybody can reach us, so it
// becomes the loopback: this program is meant to run beside the telephone it
// serves, and a guess that is wrong in a header is worse than a default that
// is at least true on the machine it is running on.
func advertisable(ip net.IP) string {
	if ip == nil || ip.IsUnspecified() {
		return "127.0.0.1"
	}
	return ip.String()
}

// Advertise is the address to write into a Via, a Record-Route and the
// registrar's own Contact.
func (t *Transport) Advertise() Addr { return t.advert }

// Send writes one message to one place.
func (t *Transport) Send(m *Message, to Addr) error {
	if to.Zero() {
		return errors.New("sip: nowhere to send")
	}
	raw := m.Encode()
	if strings.EqualFold(to.Proto, "TCP") {
		return t.sendTCP(raw, to)
	}
	if len(raw) > maxDatagram {
		return fmt.Errorf("sip: message of %d bytes is too big for a datagram", len(raw))
	}
	ip := net.ParseIP(to.Host)
	if ip == nil {
		resolved, err := net.ResolveUDPAddr("udp", to.HostPort())
		if err != nil {
			return fmt.Errorf("sip: resolve %s: %w", to.HostPort(), err)
		}
		_, err = t.udp.WriteToUDP(raw, resolved)
		return err
	}
	_, err := t.udp.WriteToUDP(raw, &net.UDPAddr{IP: ip, Port: to.Port})
	return err
}

// sendTCP writes over the connection the far end opened, and opens one only if
// there is none. Reusing it is not an optimisation: a phone behind anything at
// all is reachable on the socket it made and on no other.
func (t *Transport) sendTCP(raw []byte, to Addr) error {
	key := to.HostPort()
	t.mu.Lock()
	conn, ok := t.conns[key]
	t.mu.Unlock()
	if !ok {
		dialed, err := net.DialTimeout("tcp", key, 5*time.Second)
		if err != nil {
			return fmt.Errorf("sip: dial %s: %w", key, err)
		}
		conn = dialed
		t.keep(key, conn)
		t.wg.Add(1)
		go t.readTCP(key, conn)
	}
	conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if _, err := conn.Write(raw); err != nil {
		t.drop(key, conn)
		conn.Close()
		return err
	}
	return nil
}

func (t *Transport) keep(key string, conn net.Conn) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closing {
		conn.Close()
		return
	}
	if old, ok := t.conns[key]; ok && old != conn {
		old.Close()
	}
	t.conns[key] = conn
}

func (t *Transport) drop(key string, conn net.Conn) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if cur, ok := t.conns[key]; ok && cur == conn {
		delete(t.conns, key)
	}
}

func (t *Transport) readUDP() {
	defer t.wg.Done()
	buf := make([]byte, maxDatagram)
	for {
		n, from, err := t.udp.ReadFromUDP(buf)
		if err != nil {
			return
		}
		if strings.TrimSpace(string(buf[:n])) == "" {
			continue // a keepalive, which is two bytes and means nothing
		}
		m, err := Parse(buf[:n])
		if err != nil {
			t.log.Debug("unparseable datagram", "from", from, "err", err)
			continue
		}
		t.deliver(m, Addr{Proto: "UDP", Host: from.IP.String(), Port: from.Port})
	}
}

func (t *Transport) acceptTCP() {
	defer t.wg.Done()
	for {
		conn, err := t.tcp.Accept()
		if err != nil {
			return
		}
		key := AddrOf("TCP", conn.RemoteAddr()).HostPort()
		t.keep(key, conn)
		t.wg.Add(1)
		go t.readTCP(key, conn)
	}
}

func (t *Transport) readTCP(key string, conn net.Conn) {
	defer t.wg.Done()
	defer func() {
		t.drop(key, conn)
		conn.Close()
	}()
	from := AddrOf("TCP", conn.RemoteAddr())
	r := bufio.NewReaderSize(conn, 8192)
	for {
		conn.SetReadDeadline(time.Now().Add(tcpIdle))
		m, err := readMessage(r)
		if err != nil {
			if !errors.Is(err, io.EOF) && !t.shuttingDown() {
				t.log.Debug("connection ended", "from", from, "err", err)
			}
			return
		}
		if m == nil {
			continue // a keepalive
		}
		t.deliver(m, from)
	}
}

func (t *Transport) shuttingDown() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.closing
}

func (t *Transport) deliver(m *Message, from Addr) {
	defer func() {
		// One malformed message must not take the listener down with it, and
		// on UDP that listener is every call on the machine.
		if r := recover(); r != nil {
			t.log.Error("panic handling a message", "from", from, "message", m.String(), "panic", r)
		}
	}()
	t.handle(m, from)
}

// readMessage frames one message off a stream: the head to the blank line, then
// exactly as many bytes as Content-Length says. Getting this wrong does not
// lose one message, it desynchronises every message after it, so the length is
// believed exactly and a missing one is taken as zero.
//
// A nil message with a nil error is a keepalive: RFC 5626 sends a bare CRLF to
// hold a connection open, and it is not a parse failure.
func readMessage(r *bufio.Reader) (*Message, error) {
	var head strings.Builder
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(line) == "" {
			if head.Len() == 0 {
				return nil, nil // a keepalive before anything else arrived
			}
			break
		}
		head.WriteString(line)
	}
	m, err := parseHead(head.String())
	if err != nil {
		return nil, err
	}
	length := 0
	if v := m.Header.Get("Content-Length"); v != "" {
		length, err = strconv.Atoi(strings.TrimSpace(v))
		if err != nil || length < 0 {
			return nil, fmt.Errorf("%w: content-length %q", ErrMalformed, v)
		}
	}
	if length > maxDatagram {
		return nil, fmt.Errorf("%w: body of %d bytes", ErrMalformed, length)
	}
	if length > 0 {
		body := make([]byte, length)
		if _, err := io.ReadFull(r, body); err != nil {
			return nil, err
		}
		m.Body = body
	}
	return m, nil
}

// Close stops listening and drops every connection.
func (t *Transport) Close() error {
	t.mu.Lock()
	if t.closing {
		t.mu.Unlock()
		return nil
	}
	t.closing = true
	conns := make([]net.Conn, 0, len(t.conns))
	for _, c := range t.conns {
		conns = append(conns, c)
	}
	t.conns = map[string]net.Conn{}
	t.mu.Unlock()

	t.udp.Close()
	t.tcp.Close()
	for _, c := range conns {
		c.Close()
	}
	t.wg.Wait()
	return nil
}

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
	"syscall"
	"time"
)

// Transport carries messages between this phone and the one place it talks to.
//
// A phone is not a proxy: everything it sends goes to its registrar, and
// everything it receives comes back from there. That makes the transport a
// single channel rather than a routing table, which is the whole reason the
// two implementations below fit in one file.
type Transport interface {
	// Send writes a message. For UDP, to is where the reply must go, and nil
	// means the registrar; for TCP it is ignored, because there is exactly one
	// connection and both directions use it.
	Send(m *Message, to net.Addr) error

	// Protocol is the name that goes in a Via, "UDP" or "TCP".
	Protocol() string

	// Reliable reports whether the transport retransmits for us. It does not
	// on UDP, which is what all the timers in the user agent are for.
	Reliable() bool

	// Local is the address to advertise, before NAT has had its say.
	Local() *net.TCPAddr

	Close() error
}

// Events reports what happens underneath a phone.
type Events struct {
	// Message is called for each message that arrives, on the transport's own
	// goroutine.
	Message func(m *Message, from net.Addr)
	// Up is called when the transport is usable, which for TCP means each time
	// it has reconnected and so each time the registration must be renewed.
	Up func()
	// Down is called when it stops being usable.
	Down func(err error)
}

// maxDatagram bounds a UDP message. Anything larger is a fragmented mess that
// a phone has no business reassembling.
const maxDatagram = 65535

// keepalive is how often an idle connection is poked. RFC 5626 uses a bare
// CRLF for exactly this: it keeps a NAT binding open and costs two bytes.
const keepalive = 30 * time.Second

// Dial opens a transport to addr, which is a host:port.
func Dial(protocol, addr string, localPort int, ev Events, log *slog.Logger) (Transport, error) {
	return dialPermitted(protocol, addr, localPort, nil, ev, log)
}

// dialPermitted is Dial to an address that permit agrees with, each time it is
// looked up.
func dialPermitted(protocol, addr string, localPort int, permit func(net.IP) error, ev Events, log *slog.Logger) (Transport, error) {
	switch strings.ToUpper(protocol) {
	case "", "UDP":
		return dialUDP(addr, localPort, permit, ev, log)
	case "TCP":
		return dialTCP(addr, permit, ev, log)
	}
	return nil, fmt.Errorf("sip: unsupported transport %q", protocol)
}

// ------------------------------------------------------------------- udp ---

type udpTransport struct {
	conn   *net.UDPConn
	remote *net.UDPAddr
	log    *slog.Logger

	closeOnce sync.Once
	closed    chan struct{}
}

func dialUDP(addr string, localPort int, permit func(net.IP) error, ev Events, log *slog.Logger) (Transport, error) {
	remote, err := net.ResolveUDPAddr("udp4", addr)
	if err != nil {
		return nil, fmt.Errorf("sip: resolving %s: %w", addr, err)
	}
	if permit != nil && permit(remote.IP) != nil {
		return nil, ErrNotPermitted
	}
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{Port: localPort})
	if err != nil {
		return nil, fmt.Errorf("sip: binding udp port %d: %w", localPort, err)
	}
	t := &udpTransport{conn: conn, remote: remote, log: log, closed: make(chan struct{})}
	go t.read(ev)
	go t.ping()
	// A datagram socket is usable the moment it exists; there is nothing to
	// connect and so nothing to wait for.
	if ev.Up != nil {
		go ev.Up()
	}
	return t, nil
}

func (t *udpTransport) read(ev Events) {
	buf := make([]byte, maxDatagram)
	for {
		n, from, err := t.conn.ReadFromUDP(buf)
		if err != nil {
			select {
			case <-t.closed:
			default:
				if ev.Down != nil {
					ev.Down(err)
				}
			}
			return
		}
		// A keepalive is a bare CRLF and parses as nothing at all.
		if n <= 4 {
			continue
		}
		m, err := ParseMessage(buf[:n])
		if err != nil {
			t.log.Debug("sip: dropped an unparseable datagram", "from", from, "err", err)
			continue
		}
		if ev.Message != nil {
			ev.Message(m, from)
		}
	}
}

func (t *udpTransport) ping() {
	tick := time.NewTicker(keepalive)
	defer tick.Stop()
	for {
		select {
		case <-t.closed:
			return
		case <-tick.C:
			t.conn.WriteToUDP([]byte("\r\n\r\n"), t.remote)
		}
	}
}

func (t *udpTransport) Send(m *Message, to net.Addr) error {
	dst := t.remote
	if a, ok := to.(*net.UDPAddr); ok && a != nil {
		dst = a
	}
	_, err := t.conn.WriteToUDP(m.Bytes(), dst)
	return err
}

func (t *udpTransport) Protocol() string { return "UDP" }
func (t *udpTransport) Reliable() bool   { return false }

func (t *udpTransport) Local() *net.TCPAddr {
	a, _ := t.conn.LocalAddr().(*net.UDPAddr)
	if a == nil {
		return &net.TCPAddr{}
	}
	return &net.TCPAddr{IP: a.IP, Port: a.Port}
}

func (t *udpTransport) Close() error {
	t.closeOnce.Do(func() { close(t.closed); t.conn.Close() })
	return nil
}

// ------------------------------------------------------------------- tcp ---

// tcpTransport keeps one connection to the registrar open and redials when it
// drops. A phone that registers over TCP is reached over that same connection,
// so the connection is the registration: losing it means registering again,
// which is what the Up callback is for.
type tcpTransport struct {
	addr   string
	dialer *net.Dialer
	log    *slog.Logger
	ev     Events

	mu    sync.Mutex
	conn  net.Conn
	local *net.TCPAddr

	closeOnce sync.Once
	closed    chan struct{}
}

// tcp4 rather than tcp, because everything else about a call here is IPv4:
// the UDP transport resolves udp4, the RTP sockets bind udp4, and the session
// description says "c=IN IP4". A name with a AAAA record would otherwise put
// the signalling on IPv6 and leave the audio with a local address it cannot
// bind and cannot advertise, so every call would fail at the media port with
// nothing on screen to connect it to the address family. Falling back to IPv4
// also happens sooner than the dual stack dial's own timer does.
const sipTCP = "tcp4"

func dialTCP(addr string, permit func(net.IP) error, ev Events, log *slog.Logger) (Transport, error) {
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	if permit != nil {
		// After the name was looked up and before anything is sent.
		dialer.Control = func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil || permit(net.ParseIP(host)) != nil {
				return ErrNotPermitted
			}
			return nil
		}
	}
	t := &tcpTransport{addr: addr, dialer: dialer, log: log, ev: ev, closed: make(chan struct{})}
	conn, err := dialer.Dial(sipTCP, addr)
	if err != nil {
		return nil, fmt.Errorf("sip: connecting to %s: %w", addr, err)
	}
	t.adopt(conn)
	go t.run()
	go t.ping()
	return t, nil
}

func (t *tcpTransport) adopt(conn net.Conn) {
	t.mu.Lock()
	t.conn = conn
	t.local, _ = conn.LocalAddr().(*net.TCPAddr)
	t.mu.Unlock()
}

// run reads the current connection and redials whenever it ends, so a dropped
// carrier costs a re-registration rather than a dead phone.
func (t *tcpTransport) run() {
	backoff := time.Second
	for {
		t.mu.Lock()
		conn := t.conn
		t.mu.Unlock()

		if conn == nil {
			select {
			case <-t.closed:
				return
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, 30*time.Second)
			next, err := t.dialer.Dial(sipTCP, t.addr)
			if err != nil {
				t.log.Info("sip: reconnect failed", "addr", t.addr, "err", err)
				continue
			}
			t.log.Info("sip: reconnected", "addr", t.addr)
			t.adopt(next)
			conn = next
		}

		backoff = time.Second
		if t.ev.Up != nil {
			t.ev.Up()
		}
		err := t.readFrom(conn)

		t.mu.Lock()
		t.conn = nil
		t.mu.Unlock()
		conn.Close()

		select {
		case <-t.closed:
			return
		default:
		}
		if t.ev.Down != nil {
			t.ev.Down(err)
		}
	}
}

// readFrom pulls messages off one connection until it ends. Unlike a datagram,
// a stream has to be told where each message stops, which is what the blank
// line and Content-Length are for.
func (t *tcpTransport) readFrom(conn net.Conn) error {
	r := bufio.NewReaderSize(conn, 8192)
	for {
		m, err := readStreamMessage(r)
		if err != nil {
			return err
		}
		if m == nil {
			continue // a keepalive, which is a bare CRLF and carries nothing
		}
		if t.ev.Message != nil {
			t.ev.Message(m, conn.RemoteAddr())
		}
	}
}

// readStreamMessage reads one message, returning nil for a keepalive.
func readStreamMessage(r *bufio.Reader) (*Message, error) {
	var head []byte
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(line) == "" {
			if len(head) == 0 {
				return nil, nil // a bare CRLF between messages
			}
			break
		}
		head = append(head, line...)
		if len(head) > 64<<10 {
			return nil, errors.New("sip: header block too large")
		}
	}

	m, err := ParseMessage(head)
	if err != nil {
		return nil, err
	}
	n := 0
	if v := m.Header.Get("Content-Length"); v != "" {
		if n, err = strconv.Atoi(strings.TrimSpace(v)); err != nil || n < 0 || n > 1<<20 {
			return nil, fmt.Errorf("%w: implausible content-length %q", ErrMalformed, v)
		}
	}
	if n > 0 {
		body := make([]byte, n)
		if _, err := io.ReadFull(r, body); err != nil {
			return nil, err
		}
		m.Body = body
	}
	return m, nil
}

func (t *tcpTransport) ping() {
	tick := time.NewTicker(keepalive)
	defer tick.Stop()
	for {
		select {
		case <-t.closed:
			return
		case <-tick.C:
			t.mu.Lock()
			conn := t.conn
			t.mu.Unlock()
			if conn != nil {
				conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
				conn.Write([]byte("\r\n\r\n"))
			}
		}
	}
}

func (t *tcpTransport) Send(m *Message, _ net.Addr) error {
	t.mu.Lock()
	conn := t.conn
	t.mu.Unlock()
	if conn == nil {
		return errors.New("sip: not connected")
	}
	conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	_, err := conn.Write(m.Bytes())
	return err
}

func (t *tcpTransport) Protocol() string { return "TCP" }
func (t *tcpTransport) Reliable() bool   { return true }

func (t *tcpTransport) Local() *net.TCPAddr {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.local == nil {
		return &net.TCPAddr{}
	}
	return t.local
}

func (t *tcpTransport) Close() error {
	t.closeOnce.Do(func() {
		close(t.closed)
		t.mu.Lock()
		if t.conn != nil {
			t.conn.Close()
		}
		t.mu.Unlock()
	})
	return nil
}

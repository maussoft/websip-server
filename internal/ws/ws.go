// Package ws implements the server half of the WebSocket protocol (RFC 6455)
// on top of the standard library only: no third party code, no cgo.
//
// It supports exactly what this project needs and nothing more: version 13,
// no extensions, no subprotocols, server side masking rules, fragmentation,
// and the control frames (ping, pong, close).
package ws

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// guid is the magic value from RFC 6455 section 1.3 used to derive the
// Sec-WebSocket-Accept response header.
const guid = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// Frame opcodes. Only text and binary are meaningful to callers.
const (
	opContinuation = 0x0
	OpText         = 0x1
	OpBinary       = 0x2
	opClose        = 0x8
	opPing         = 0x9
	opPong         = 0xa
)

// Close status codes. The 4000-4999 range is reserved for applications; this
// project uses CloseTaken out of it, for the one case a browser has to tell
// apart from a network that dropped: another connection took this phone.
const (
	CloseNormal        = 1000
	CloseGoingAway     = 1001
	CloseProtocolError = 1002
	CloseUnsupported   = 1003
	CloseNoStatus      = 1005
	CloseAbnormal      = 1006
	CloseInvalidData   = 1007
	ClosePolicy        = 1008
	CloseTooLarge      = 1009
	CloseInternal      = 1011
	CloseTaken         = 4001
)

var errProtocol = errors.New("ws: protocol error")

// CloseError is returned by ReadMessage when the peer closed the connection
// with a close frame.
type CloseError struct {
	Code   uint16
	Reason string
}

func (e *CloseError) Error() string {
	if e.Reason == "" {
		return fmt.Sprintf("ws: closed with status %d", e.Code)
	}
	return fmt.Sprintf("ws: closed with status %d: %s", e.Code, e.Reason)
}

// IsClean reports whether err is a close that needs no operator attention: the
// peer navigated away, reloaded, or hung up.
func IsClean(err error) bool {
	var ce *CloseError
	if errors.As(err, &ce) {
		return ce.Code == CloseNormal || ce.Code == CloseGoingAway || ce.Code == CloseNoStatus
	}
	return errors.Is(err, io.EOF)
}

// Upgrader turns an HTTP request into a Conn.
type Upgrader struct {
	// MaxMessageSize caps a single (possibly fragmented) message. Zero means 1 MiB.
	MaxMessageSize int64
	// ReadTimeout is how long a connection may stay silent before it is torn
	// down. Any frame, a pong included, resets it. Zero disables the timeout.
	ReadTimeout time.Duration
	// WriteTimeout bounds a single write. Zero disables it.
	WriteTimeout time.Duration
	// CheckOrigin decides whether to accept a cross-origin handshake. The
	// default accepts requests with no Origin header, and those whose Origin
	// host matches the request host.
	CheckOrigin func(r *http.Request) bool
}

func sameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true // non-browser client
	}
	// Compare hosts without pulling in net/url error handling for a value we
	// only ever use for this one comparison.
	host := origin
	if i := strings.Index(host, "://"); i >= 0 {
		host = host[i+3:]
	}
	if i := strings.IndexAny(host, "/?#"); i >= 0 {
		host = host[:i]
	}
	return strings.EqualFold(host, r.Host)
}

// headerHasToken reports whether a comma separated header contains a token,
// case insensitively. "Connection: keep-alive, Upgrade" is legal, so a plain
// string compare is not enough.
func headerHasToken(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for _, part := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

// Upgrade performs the handshake and takes ownership of the connection. On
// failure it has already written an HTTP error response.
func (u *Upgrader) Upgrade(w http.ResponseWriter, r *http.Request) (*Conn, error) {
	if r.Method != http.MethodGet {
		http.Error(w, "method must be GET", http.StatusMethodNotAllowed)
		return nil, errors.New("ws: method must be GET")
	}
	if !headerHasToken(r.Header, "Connection", "upgrade") || !headerHasToken(r.Header, "Upgrade", "websocket") {
		http.Error(w, "not a websocket handshake", http.StatusBadRequest)
		return nil, errors.New("ws: not a websocket handshake")
	}
	if r.Header.Get("Sec-WebSocket-Version") != "13" {
		w.Header().Set("Sec-WebSocket-Version", "13")
		http.Error(w, "unsupported websocket version", http.StatusUpgradeRequired)
		return nil, errors.New("ws: unsupported version")
	}
	key := r.Header.Get("Sec-WebSocket-Key")
	if raw, err := base64.StdEncoding.DecodeString(key); err != nil || len(raw) != 16 {
		http.Error(w, "bad Sec-WebSocket-Key", http.StatusBadRequest)
		return nil, errors.New("ws: bad Sec-WebSocket-Key")
	}
	check := u.CheckOrigin
	if check == nil {
		check = sameOrigin
	}
	if !check(r) {
		http.Error(w, "origin not allowed", http.StatusForbidden)
		return nil, errors.New("ws: origin not allowed")
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "connection cannot be hijacked", http.StatusInternalServerError)
		return nil, errors.New("ws: response writer does not support hijacking")
	}
	netConn, brw, err := hj.Hijack()
	if err != nil {
		http.Error(w, "hijack failed", http.StatusInternalServerError)
		return nil, fmt.Errorf("ws: hijack: %w", err)
	}

	sum := sha1.Sum([]byte(key + guid))
	var resp strings.Builder
	resp.WriteString("HTTP/1.1 101 Switching Protocols\r\n")
	resp.WriteString("Upgrade: websocket\r\n")
	resp.WriteString("Connection: Upgrade\r\n")
	resp.WriteString("Sec-WebSocket-Accept: ")
	resp.WriteString(base64.StdEncoding.EncodeToString(sum[:]))
	resp.WriteString("\r\n\r\n")

	if u.WriteTimeout > 0 {
		_ = netConn.SetWriteDeadline(time.Now().Add(u.WriteTimeout))
	}
	if _, err := io.WriteString(netConn, resp.String()); err != nil {
		netConn.Close()
		return nil, fmt.Errorf("ws: write handshake: %w", err)
	}
	_ = netConn.SetWriteDeadline(time.Time{})

	// Audio frames are tiny and latency sensitive; Nagle would batch them.
	setNoDelay(netConn)

	max := u.MaxMessageSize
	if max <= 0 {
		max = 1 << 20
	}
	return &Conn{
		conn:         netConn,
		br:           brw.Reader,
		maxMessage:   max,
		readTimeout:  u.ReadTimeout,
		writeTimeout: u.WriteTimeout,
	}, nil
}

// setNoDelay disables Nagle's algorithm, unwrapping a TLS connection if needed.
func setNoDelay(c net.Conn) {
	for i := 0; i < 4; i++ {
		if tcp, ok := c.(*net.TCPConn); ok {
			_ = tcp.SetNoDelay(true)
			return
		}
		inner, ok := c.(interface{ NetConn() net.Conn })
		if !ok {
			return
		}
		c = inner.NetConn()
	}
}

// Conn is a WebSocket connection. One goroutine may read and one may write
// concurrently; writes are internally serialised so a reader may also send
// control frames.
type Conn struct {
	conn net.Conn
	br   *bufio.Reader

	maxMessage   int64
	readTimeout  time.Duration
	writeTimeout time.Duration

	// read state, owned by the reading goroutine
	fragOp  byte
	fragBuf []byte
	inFrag  bool

	wmu       sync.Mutex
	wbuf      []byte
	closeSent bool
}

// RemoteAddr returns the address of the peer.
func (c *Conn) RemoteAddr() net.Addr { return c.conn.RemoteAddr() }

type frame struct {
	fin     bool
	opcode  byte
	payload []byte
}

func (c *Conn) readFrame() (frame, error) {
	if c.readTimeout > 0 {
		if err := c.conn.SetReadDeadline(time.Now().Add(c.readTimeout)); err != nil {
			return frame{}, err
		}
	}
	var hdr [2]byte
	if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
		return frame{}, err
	}
	fin := hdr[0]&0x80 != 0
	if hdr[0]&0x70 != 0 {
		return frame{}, fmt.Errorf("%w: reserved bits set", errProtocol)
	}
	opcode := hdr[0] & 0x0f
	masked := hdr[1]&0x80 != 0
	length := int64(hdr[1] & 0x7f)

	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return frame{}, err
		}
		length = int64(binary.BigEndian.Uint16(ext[:]))
		if length < 126 {
			return frame{}, fmt.Errorf("%w: non-minimal length", errProtocol)
		}
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return frame{}, err
		}
		u := binary.BigEndian.Uint64(ext[:])
		if u>>63 != 0 || u <= 0xffff {
			return frame{}, fmt.Errorf("%w: non-minimal length", errProtocol)
		}
		length = int64(u)
	}

	// RFC 6455 section 5.1: every client to server frame must be masked.
	if !masked {
		return frame{}, fmt.Errorf("%w: unmasked client frame", errProtocol)
	}
	if opcode >= 0x8 {
		if !fin {
			return frame{}, fmt.Errorf("%w: fragmented control frame", errProtocol)
		}
		if length > 125 {
			return frame{}, fmt.Errorf("%w: oversized control frame", errProtocol)
		}
	}
	if length > c.maxMessage {
		return frame{}, &CloseError{Code: CloseTooLarge, Reason: "message too large"}
	}

	var mask [4]byte
	if _, err := io.ReadFull(c.br, mask[:]); err != nil {
		return frame{}, err
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(c.br, payload); err != nil {
		return frame{}, err
	}
	for i := range payload {
		payload[i] ^= mask[i&3]
	}
	return frame{fin: fin, opcode: opcode, payload: payload}, nil
}

// ReadMessage returns the next complete data message, reassembling
// fragments and answering pings along the way. The returned opcode is
// OpText or OpBinary.
func (c *Conn) ReadMessage() (byte, []byte, error) {
	for {
		f, err := c.readFrame()
		if err != nil {
			var ce *CloseError
			if errors.As(err, &ce) {
				c.writeClose(ce.Code, ce.Reason)
			} else if errors.Is(err, errProtocol) {
				c.writeClose(CloseProtocolError, "")
			}
			return 0, nil, err
		}
		switch f.opcode {
		case opPing:
			if err := c.writeFrame(opPong, f.payload); err != nil {
				return 0, nil, err
			}
		case opPong:
			// Nothing to do: reading it already refreshed the read deadline.
		case opClose:
			code, reason, err := parseClose(f.payload)
			if err != nil {
				c.writeClose(CloseProtocolError, "")
				return 0, nil, err
			}
			echo := code
			if echo == CloseNoStatus {
				echo = CloseNormal
			}
			c.writeClose(echo, "")
			return 0, nil, &CloseError{Code: code, Reason: reason}
		case OpText, OpBinary:
			if c.inFrag {
				c.writeClose(CloseProtocolError, "")
				return 0, nil, fmt.Errorf("%w: data frame inside fragmented message", errProtocol)
			}
			if f.fin {
				if f.opcode == OpText && !utf8.Valid(f.payload) {
					c.writeClose(CloseInvalidData, "")
					return 0, nil, fmt.Errorf("%w: invalid utf-8 in text message", errProtocol)
				}
				return f.opcode, f.payload, nil
			}
			c.inFrag = true
			c.fragOp = f.opcode
			c.fragBuf = f.payload
		case opContinuation:
			if !c.inFrag {
				c.writeClose(CloseProtocolError, "")
				return 0, nil, fmt.Errorf("%w: continuation without start", errProtocol)
			}
			if int64(len(c.fragBuf)+len(f.payload)) > c.maxMessage {
				c.writeClose(CloseTooLarge, "message too large")
				return 0, nil, &CloseError{Code: CloseTooLarge, Reason: "message too large"}
			}
			c.fragBuf = append(c.fragBuf, f.payload...)
			if f.fin {
				op, msg := c.fragOp, c.fragBuf
				c.inFrag, c.fragBuf = false, nil
				if op == OpText && !utf8.Valid(msg) {
					c.writeClose(CloseInvalidData, "")
					return 0, nil, fmt.Errorf("%w: invalid utf-8 in text message", errProtocol)
				}
				return op, msg, nil
			}
		default:
			c.writeClose(CloseProtocolError, "")
			return 0, nil, fmt.Errorf("%w: unknown opcode %#x", errProtocol, f.opcode)
		}
	}
}

func parseClose(p []byte) (uint16, string, error) {
	if len(p) == 0 {
		return CloseNoStatus, "", nil
	}
	if len(p) == 1 {
		return 0, "", fmt.Errorf("%w: truncated close payload", errProtocol)
	}
	code := binary.BigEndian.Uint16(p)
	valid := (code >= 3000 && code <= 4999) ||
		(code >= 1000 && code <= 1014 && code != 1004 && code != CloseNoStatus && code != CloseAbnormal)
	if !valid {
		return 0, "", fmt.Errorf("%w: invalid close code %d", errProtocol, code)
	}
	reason := string(p[2:])
	if !utf8.ValidString(reason) {
		return 0, "", fmt.Errorf("%w: invalid utf-8 in close reason", errProtocol)
	}
	return code, reason, nil
}

// writeFrame writes one unfragmented, unmasked frame. Server to client frames
// are never masked.
func (c *Conn) writeFrame(opcode byte, payload []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return c.writeFrameLocked(opcode, payload)
}

func (c *Conn) writeFrameLocked(opcode byte, payload []byte) error {
	n := len(payload)
	c.wbuf = c.wbuf[:0]
	switch {
	case n < 126:
		c.wbuf = append(c.wbuf, 0x80|opcode, byte(n))
	case n <= 0xffff:
		c.wbuf = append(c.wbuf, 0x80|opcode, 126, byte(n>>8), byte(n))
	default:
		c.wbuf = append(c.wbuf, 0x80|opcode, 127)
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		c.wbuf = append(c.wbuf, ext[:]...)
	}
	// One write keeps a small audio frame in a single TCP segment.
	c.wbuf = append(c.wbuf, payload...)
	if c.writeTimeout > 0 {
		if err := c.conn.SetWriteDeadline(time.Now().Add(c.writeTimeout)); err != nil {
			return err
		}
	}
	_, err := c.conn.Write(c.wbuf)
	return err
}

// WriteMessage sends a complete data message. opcode must be OpText or OpBinary.
func (c *Conn) WriteMessage(opcode byte, payload []byte) error {
	if opcode != OpText && opcode != OpBinary {
		return errors.New("ws: opcode must be text or binary")
	}
	return c.writeFrame(opcode, payload)
}

// Ping sends a ping frame. The peer's pong refreshes the read deadline.
func (c *Conn) Ping() error { return c.writeFrame(opPing, nil) }

func (c *Conn) writeClose(code uint16, reason string) {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.closeSent {
		return
	}
	c.closeSent = true
	var payload []byte
	if code != CloseNoStatus {
		if len(reason) > 123 {
			reason = reason[:123]
		}
		payload = make([]byte, 2+len(reason))
		binary.BigEndian.PutUint16(payload, code)
		copy(payload[2:], reason)
	}
	_ = c.writeFrameLocked(opClose, payload)
}

// Close sends a close frame with the given status and shuts the connection
// down. It is safe to call more than once.
func (c *Conn) Close(code uint16, reason string) error {
	c.writeClose(code, reason)
	return c.conn.Close()
}

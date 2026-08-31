package phone

import (
	"net"

	"github.com/mevdschee/websocket-audio-server/internal/ws"
)

// OverWebSocket carries a phone on a WebSocket, which is the transport this
// program has always used and the only one it has.
//
// Everything that knows a WebSocket is here: the opcodes, the status codes,
// and the fact that one connection carries both kinds of traffic in one
// ordered stream. The telephone above it is written to Conn and has no
// opinion, which is the point of this file being separate and short.
func OverWebSocket(c *ws.Conn) Conn { return wsConn{c} }

type wsConn struct{ c *ws.Conn }

// Read maps the two data opcodes onto the two kinds of traffic. Nothing else
// reaches here: pings, pongs and the close frame are answered further down.
func (w wsConn) Read() (Kind, []byte, error) {
	for {
		op, data, err := w.c.ReadMessage()
		if err != nil {
			return 0, nil, err
		}
		switch op {
		case ws.OpText:
			return KindControl, data, nil
		case ws.OpBinary:
			return KindAudio, data, nil
		}
	}
}

func (w wsConn) SendControl(payload []byte) error { return w.c.WriteMessage(ws.OpText, payload) }
func (w wsConn) SendAudio(payload []byte) error   { return w.c.WriteMessage(ws.OpBinary, payload) }

// Ping is what keeps a proxy from timing the tunnel out, and what notices a
// peer that has gone away without saying so.
func (w wsConn) Ping() error { return w.c.Ping() }

func (w wsConn) Close(code CloseCode, reason string) error {
	return w.c.Close(wsClose(code), reason)
}

func (w wsConn) RemoteAddr() net.Addr { return w.c.RemoteAddr() }

// wsClose says one of this program's reasons in RFC 6455's numbering. The page
// reads 4001 to know it has been opened elsewhere, and 1000 to know the close
// was ordinary, so these are the numbers that were already going out and they
// stay exactly as they were.
func wsClose(code CloseCode) uint16 {
	switch code {
	case CloseGone:
		return ws.CloseAbnormal
	case CloseTaken:
		return ws.CloseTaken
	case CloseFull:
		return ws.ClosePolicy
	case CloseStalled:
		return ws.CloseInternal
	}
	return ws.CloseNormal
}

package core

import (
	"encoding/json"
	"errors"
	"sync"
	"time"
)

// session is one connection, and once it has logged in the number on it.
type session struct {
	hub  *Hub
	conn Conn
	from string // the address as the limits count it

	// number is set once, on the reading goroutine and under hub.mu.
	number string

	out       chan outgoing
	closed    chan struct{}
	closeOnce sync.Once
}

// outgoing is a message on its way out, or the end of the connection.
type outgoing struct {
	data   []byte
	last   bool
	reason string
}

// send queues a message. A client that is so far behind that the queue is full
// is let go, and can come back for the current state.
func (s *session) send(v any) {
	data, err := json.Marshal(v)
	if err != nil {
		s.hub.log.Error("could not write a message", "err", err)
		return
	}
	s.queue(outgoing{data: data})
}

// finish ends the connection once everything queued has been sent.
func (s *session) finish(reason string) { s.queue(outgoing{last: true, reason: reason}) }

func (s *session) queue(o outgoing) {
	select {
	case <-s.closed:
	case s.out <- o:
	default:
		s.close("not keeping up")
	}
}

func (s *session) close(reason string) {
	s.closeOnce.Do(func() {
		close(s.closed)
		s.conn.Close(reason)
	})
}

// answer replies to a request: ok with whatever goes with it, or an error.
func (s *session) answer(id int64, with map[string]any, err error) {
	if err == nil {
		m := map[string]any{"type": "ok", "re": id}
		for k, v := range with {
			m[k] = v
		}
		s.send(m)
		return
	}
	var p *protocolError
	if !errors.As(err, &p) {
		// What exactly went wrong is for the log and not for a stranger.
		s.hub.log.Error("a request failed", "number", s.number, "err", err)
		p = errFailed
	}
	s.send(map[string]any{"type": "error", "re": id, "code": p.code, "text": p.text})
}

// write is the only thing that writes to the connection.
func (s *session) write(ping time.Duration) {
	t := time.NewTicker(ping)
	defer t.Stop()
	for {
		var err error
		select {
		case o := <-s.out:
			if o.last {
				s.close(o.reason)
				return
			}
			err = s.conn.Write(o.data)
		case <-t.C:
			err = s.conn.Ping()
		case <-s.closed:
			return
		}
		if err != nil {
			s.close("")
			return
		}
	}
}

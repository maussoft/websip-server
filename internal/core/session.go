package core

import (
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"
)

// session is one connection, and once it has logged in the account and the
// device on it.
type session struct {
	hub  *Hub
	conn Conn
	from string // the address as the limits count it

	// number is the account. Both are set once, on the reading goroutine and
	// under hub.mu.
	number, device string

	// late ends the connection if nobody logs in on it. Only the reading
	// goroutine touches it.
	late *time.Timer

	// watch is the contact list, and shown who in it this client was last told
	// is online. Both are under hub.mu.
	watch map[string]bool
	shown map[string]bool

	// unconfirmed is the messages that were passed on to this client and that
	// nobody on its account has said were received. The value is the device
	// they came from. It is under hub.mu.
	unconfirmed map[passed]string

	// vouched is the signatures of the lists of people that were looked at on this
	// connection. Only the reading goroutine touches it.
	vouched map[string]bool

	out       chan outgoing
	audio     *audioQueue
	closed    chan struct{}
	closeOnce sync.Once
}

// passed is a message, known by who it is from and the id they gave it.
type passed struct{ from, msg string }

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

// close does not wait for the connection to be closed. It may be called with
// the hub locked, and a client that has stopped reading can hold up a write for
// seconds.
func (s *session) close(reason string) {
	s.closeOnce.Do(func() {
		close(s.closed)
		go s.conn.Close(reason)
	})
}

// sendAudio queues a frame of one of the voices in a call.
func (s *session) sendAudio(voice byte, frame []byte) { s.audio.push(voice, frame) }

// audioQueue is the audio on its way to a client. When it is full the oldest frame
// goes: audio that is late is worth less than audio that is not, and waiting would
// put delay into the call that never leaves it again. What is full is counted for
// each voice, or somebody who goes on and on would cost the others their words.
type audioQueue struct {
	mu     sync.Mutex
	most   int // for each voice
	frames []voiced
	ready  chan struct{} // has something in it while there are frames
}

type voiced struct {
	voice byte
	frame []byte
}

func newAudioQueue(most int) *audioQueue {
	return &audioQueue{most: most, ready: make(chan struct{}, 1)}
}

func (q *audioQueue) push(voice byte, frame []byte) {
	q.mu.Lock()
	defer q.mu.Unlock()
	n, oldest := 0, -1
	for i, f := range q.frames {
		if f.voice == voice {
			n++
			if oldest < 0 {
				oldest = i
			}
		}
	}
	if n >= q.most {
		q.frames = slices.Delete(q.frames, oldest, oldest+1)
	}
	q.frames = append(q.frames, voiced{voice, frame})
	q.wake()
}

// pop takes the oldest frame, or nothing if there is none.
func (q *audioQueue) pop() []byte {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.frames) == 0 {
		return nil
	}
	frame := q.frames[0].frame
	q.frames = slices.Delete(q.frames, 0, 1)
	if len(q.frames) > 0 {
		q.wake()
	}
	return frame
}

func (q *audioQueue) wake() {
	select {
	case q.ready <- struct{}{}:
	default:
	}
}

// answer replies to a request: ok with whatever goes with it, or an error. Who
// gave no id is not waiting for an ok.
func (s *session) answer(id int64, with map[string]any, err error) {
	if err == nil && id == 0 {
		return
	}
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
	m := map[string]any{"type": "error", "re": id, "code": p.code, "text": p.text}
	for k, v := range p.with {
		m[k] = v
	}
	s.send(m)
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
			err = s.conn.Write(false, o.data)
		case <-s.audio.ready:
			if frame := s.audio.pop(); frame != nil {
				err = s.conn.Write(true, frame)
			}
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

package phone

import (
	"strings"
	"sync"
	"time"

	"github.com/mevdschee/websocket-audio-server/internal/sip"
)

// traceKeep is how much of the SIP log is held for a page that is not open.
// It has to reach back past the last registration refresh, or a phone whose
// account went red an hour ago shows nothing that says why.
const traceKeep = 300

// traceMax caps one entry. A SIP message runs to a couple of kilobytes; past
// four it is not one, and the log is not the place to find out.
const traceMax = 4096

// traceLog is the SIP log of one phone: every message every account sent and
// received, in the order it happened, tagged with the account it belongs to.
//
// One log for all the accounts rather than one each. What a person opens this
// for is nearly always a question about order: the registration that failed
// just as the call came in, the account that took the call the other one was
// expected to. Four logs make that the reader's problem.
type traceLog struct {
	notify func(TraceLine)

	mu    sync.Mutex
	seq   int64
	lines []TraceLine
}

func newTraceLog(notify func(TraceLine)) *traceLog {
	return &traceLog{notify: notify}
}

// message records a SIP message going one way or the other.
func (t *traceLog) message(account string, out bool, m *sip.Message) {
	dir := "rx"
	if out {
		dir = "tx"
	}
	t.add(TraceLine{Account: account, Dir: dir, Text: string(m.Bytes())})
}

// event records something that happened rather than something that was sent.
func (t *traceLog) event(account, text string) {
	t.add(TraceLine{Account: account, Text: text})
}

func (t *traceLog) add(l TraceLine) {
	if len(l.Text) > traceMax {
		l.Text = l.Text[:traceMax] + "\n[...]"
	}
	l.Text = strings.TrimRight(l.Text, "\r\n")

	t.mu.Lock()
	t.seq++
	l.Seq = t.seq
	l.At = time.Now().UnixMilli()
	t.lines = append(t.lines, l)
	if n := len(t.lines) - traceKeep; n > 0 {
		t.lines = append(t.lines[:0], t.lines[n:]...)
	}
	notify := t.notify
	t.mu.Unlock()

	if notify != nil {
		notify(l)
	}
}

// backlog is everything kept, which a page that has just opened is given so
// that what happened while it was closed is on the screen too.
func (t *traceLog) backlog() []TraceLine {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]TraceLine(nil), t.lines...)
}

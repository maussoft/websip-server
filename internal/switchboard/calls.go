package switchboard

import (
	"errors"
	"sync"
	"time"

	"github.com/mevdschee/websip-server/internal/switchboard/sip"
)

// ErrBusy reports one of the two ends already being on a call.
var ErrBusy = errors.New("already on a call")

// State is how far a call has got.
type State string

const (
	Ringing  State = "ringing"
	Up       State = "up"
	Finished State = "finished"
)

// Call is one conversation between two extensions.
//
// What is not in here is the audio. The two telephones send their RTP straight
// to each other, which on one machine is a loopback socket at each end and
// nothing in the middle; this server never sees a packet of it, and there is
// no relay to fall over. What it keeps is what it needs to route the rest of
// the signalling and to know that both parties are occupied.
type Call struct {
	ID       string // the Call-ID, which is what everything else is filed under
	FromTag  string
	Caller   string // extension
	Callee   string // extension
	CallerAt sip.Addr
	CalleeAt sip.Addr
	Target   sip.URI // the callee's contact, for a CANCEL that has to go the same way
	// CallerMedia and CalleeMedia are where each end said it would be
	// listening for the audio, off its own description: the offer for the one
	// and the answer for the other.
	//
	// The audio itself never comes through here, so these are the only record
	// there is of it. One of them on its own is worse than none, because a
	// call with sound going one way looks exactly like a call with sound going
	// both ways if only one direction was ever written down.
	CallerMedia string
	CalleeMedia string
	// Invite is the INVITE as the callee was sent it and ToTag is the tag the
	// callee put on its answer. Between them they are the dialog as both
	// telephones see it, which is what it takes to write a request on either
	// one's behalf: the CANCEL that gives up on a call nobody answers, and the
	// two BYEs that end one this server has stopped believing in.
	Invite *sip.Message
	ToTag  string
	// CSeq is the highest sequence number seen in this call, either way round.
	// A request this server writes has to number itself above everything both
	// telephones have already sent, or the one it arrives at rejects it as out
	// of order.
	CSeq int
	// Session is the interval the two telephones agreed to refresh inside,
	// which is nothing unless the answer carried one. Where there is one it is
	// how long this call may go quiet, in place of the idle timeout, because a
	// refresh that did not arrive is a call that is over rather than a call
	// that is merely not saying anything.
	Session  time.Duration
	State    State
	Started  time.Time
	Answered time.Time
	Touched  time.Time
}

// Calls is every conversation in progress, and the rule that there is at most
// one per person.
//
// One at a time is the whole shape of this server. A second call arriving for
// somebody already talking gets 486 Busy Here, which is a caller who hears the
// tone and rings back, rather than a call answered by nobody.
type Calls struct {
	mu   sync.Mutex
	byID map[string]*Call
	busy map[string]string // extension -> the call it is on
}

// NewCalls makes an empty one.
func NewCalls() *Calls {
	return &Calls{byID: map[string]*Call{}, busy: map[string]string{}}
}

// Begin books a call, or reports which end was already busy.
func (c *Calls) Begin(call *Call) (busyEnd string, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, ok := c.byID[call.ID]; ok && existing.State != Finished {
		// A retransmitted INVITE is not a second call. Answering it as one
		// would refuse the very call it is trying to set up.
		*call = *existing
		return "", nil
	}
	if id, ok := c.busy[call.Callee]; ok && id != call.ID {
		return call.Callee, ErrBusy
	}
	if id, ok := c.busy[call.Caller]; ok && id != call.ID {
		return call.Caller, ErrBusy
	}
	now := time.Now()
	call.State, call.Started, call.Touched = Ringing, now, now
	c.byID[call.ID] = call
	c.busy[call.Caller] = call.ID
	c.busy[call.Callee] = call.ID
	return "", nil
}

// Get finds a call.
func (c *Calls) Get(id string) (Call, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	call, ok := c.byID[id]
	if !ok {
		return Call{}, false
	}
	return *call, true
}

// Answer is what the callee's 200 said: the tag it is filing the dialog under,
// the session interval it agreed to, and where it will be listening.
type Answer struct {
	Tag     string
	Session time.Duration
	Media   string
}

// Answered marks a call as up, and reports whether that was news.
//
// A call that was given up on can still be answered: the telephone was picked
// up while the CANCEL was on its way to it and won the race, and the two of
// them are talking whatever this server had decided. So the record is taken
// back rather than left finished, and both ends are booked again. The one
// thing that stops it is an end that has since gone on to another call, which
// is a conversation this server can no longer account for but must not lie
// about.
func (c *Calls) Answered(id string, a Answer) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	call, ok := c.byID[id]
	if !ok || call.State == Up {
		return false
	}
	if call.State == Finished && (!c.free(call.Caller, id) || !c.free(call.Callee, id)) {
		return false
	}
	call.State, call.Answered, call.Touched = Up, time.Now(), time.Now()
	call.ToTag, call.Session = a.Tag, a.Session
	if a.Media != "" {
		call.CalleeMedia = a.Media
	}
	c.busy[call.Caller] = id
	c.busy[call.Callee] = id
	return true
}

// Touch records that something was heard about a call and how it was numbered,
// which is what keeps a long conversation from being reaped out from under
// itself, and what a request written here has to number itself above.
func (c *Calls) Touch(id string, cseq int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	call, ok := c.byID[id]
	if !ok {
		return
	}
	call.Touched = time.Now()
	if cseq > call.CSeq {
		call.CSeq = cseq
	}
}

// Finish frees both ends but keeps the record for a little while. It reports
// the call as it was, so the log can say how long it lasted.
//
// Keeping it is what makes the last message of a call routable. An ACK for a
// refusal, or a BYE that crossed with the other end's, arrives after there is
// nothing left to talk about, and a proxy that has already forgotten where the
// call went answers it with 481 instead of delivering it. Both ends are freed
// at once all the same: being busy is about the conversation, which is over.
func (c *Calls) Finish(id string) (Call, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	call, ok := c.byID[id]
	if !ok || call.State == Finished {
		return Call{}, false
	}
	c.release(call.Caller, id)
	c.release(call.Callee, id)
	call.State = Finished
	call.Touched = time.Now()
	return *call, true
}

// free reports an extension being on nothing, or on this call already.
func (c *Calls) free(extension, id string) bool {
	on, ok := c.busy[extension]
	return !ok || on == id
}

// release frees an extension, but only from the call it is actually on: a late
// BYE for a call that already ended must not unbook the one after it.
func (c *Calls) release(extension, id string) {
	if on, ok := c.busy[extension]; ok && on == id {
		delete(c.busy, extension)
	}
}

// All lists the live ones, for the stats. A finished call is bookkeeping
// waiting to be swept up, not something anybody is on.
func (c *Calls) All() []Call {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]Call, 0, len(c.byID))
	for _, call := range c.byID {
		if call.State != Finished {
			out = append(out, *call)
		}
	}
	return out
}

// Count is how many conversations are going on.
func (c *Calls) Count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, call := range c.byID {
		if call.State != Finished {
			n++
		}
	}
	return n
}

// Linger is how long a finished call is kept so that the last message of it
// still has somewhere to go. Thirty two seconds is what RFC 3261 gives an
// INVITE transaction to stop retransmitting, which is the longest anything can
// still be arriving about a call that is over.
const Linger = 32 * time.Second

// Unanswered ends the calls that have been ringing longer than the limit and
// hands them back, so that the caller and the callee can be told rather than
// left at it.
//
// They are finished rather than dropped because giving up on a call is still a
// conversation: the callee has to be sent a CANCEL, and answers it by
// finishing its INVITE with a 487 that has to find its way back through a
// record that is still here.
func (c *Calls) Unanswered(limit time.Duration, now time.Time) []Call {
	c.mu.Lock()
	defer c.mu.Unlock()
	var gone []Call
	for id, call := range c.byID {
		if call.State != Ringing || now.Sub(call.Touched) < limit {
			continue
		}
		c.release(call.Caller, id)
		c.release(call.Callee, id)
		call.State, call.Touched = Finished, now
		gone = append(gone, *call)
	}
	return gone
}

// Reap drops calls nothing has been heard about for too long, and reports the
// ones that were still live. Signalling can be lost: a telephone that vanishes
// mid-call sends no BYE, and without this its extension would be busy until
// the process restarted.
//
// A call that is still ringing is not its business. That one has somebody
// waiting at each end of it who is owed an answer, which is Unanswered's job;
// this only takes away what is already over, either because a conversation
// went silent or because a finished call has waited out its linger.
func (c *Calls) Reap(idle time.Duration, now time.Time) []Call {
	c.mu.Lock()
	defer c.mu.Unlock()
	var gone []Call
	for id, call := range c.byID {
		limit := idle
		switch {
		case call.State == Finished:
			limit = Linger
		case call.Session > 0:
			// The two ends agreed to speak up inside this, so silence for a
			// whole one of them is not a quiet call, it is a call that ended
			// without anybody being able to say so.
			limit = call.Session
		}
		if call.State == Ringing || now.Sub(call.Touched) < limit {
			continue
		}
		delete(c.byID, id)
		c.release(call.Caller, id)
		c.release(call.Callee, id)
		if call.State != Finished {
			gone = append(gone, *call)
		}
	}
	return gone
}

package switchboard

import (
	"sync"
	"time"
)

// refusals is the INVITEs this server turned down itself, which is what tells
// the two kinds of ACK apart.
//
// They are the same method and they belong in different places. An ACK for a
// refusal this server made up - a challenge, a busy tone, a number nobody is
// registered on - travels no further than here: there is nobody downstream who
// was ever told about the call, and passing it on would send it to a telephone
// that was never rung. An ACK for an answer has to reach the telephone that
// answered, or that telephone repeats its 200 for half a minute and then tears
// down a call the caller believes is up.
//
// What separates them is the transaction rather than the bookkeeping. RFC 3261
// gives the ACK for a failure the same branch as the INVITE it acknowledges,
// and the ACK for an answer a branch of its own, so the ones to swallow are
// exactly the ones whose transaction this server answered. Everything else is
// routed, including an ACK for a call this server no longer has a record of:
// the telephone picked up after the ring timeout gave up on it, or the process
// was restarted while the two of them were still talking.
type refusals struct {
	mu   sync.Mutex
	when map[string]time.Time
}

func newRefusals() *refusals { return &refusals{when: map[string]time.Time{}} }

// record writes down a transaction this server answered itself.
func (r *refusals) record(transaction string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	for t, at := range r.when {
		if now.Sub(at) > Linger {
			delete(r.when, t)
		}
	}
	r.when[transaction] = now
}

// swallows reports an ACK for one of them. The record is kept rather than
// spent: a caller that did not hear the refusal repeats the INVITE, is refused
// again, and acknowledges it again.
func (r *refusals) swallows(transaction string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	at, ok := r.when[transaction]
	if !ok {
		return false
	}
	if time.Since(at) > Linger {
		delete(r.when, transaction)
		return false
	}
	return true
}

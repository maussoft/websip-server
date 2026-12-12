package switchboard

import (
	"strconv"
	"strings"
	"time"

	"github.com/mevdschee/websip-server/internal/switchboard/sip"
)

// Session timers, RFC 4028.
//
// This server cannot see whether a call is still happening. The audio goes
// straight between the two telephones, so a conversation and an abandoned line
// look exactly alike from here: both are silence. The idle timeout had to be
// set to hours because of it, and hours is a long time to hold an extension
// for somebody who has gone.
//
// A session timer fixes that by making the telephones say so. The two ends
// agree an interval, and whichever of them is the refresher re-sends the
// INVITE, or an UPDATE, inside every one of them. Those come through here like
// everything else in a call, so silence for a whole interval stops being
// ambiguous: it means the call is over, and the two ends are hung up rather
// than left booked.
//
// What this server does with it is the proxy half of the RFC. It puts an
// interval on a call that asked for none, shortens one that asked for longer
// than it will believe, and refuses with 422 one that asked for less than it
// will accept. It never touches the refresher parameter, which is between the
// two telephones and nothing to do with the hop in the middle.
//
// The interval only counts once both ends have agreed to it, which is the
// Session-Expires coming back on the answer. A callee that says nothing about
// timers is not going to refresh anything, and holding that call to a short
// interval would hang up a conversation for the crime of being quiet.

// MinSEFloor is the shortest interval RFC 4028 allows anybody to insist on.
// Ninety seconds is in the RFC rather than chosen here: below it the refreshes
// cost more than the state they are keeping.
const MinSEFloor = 90 * time.Second

// sessionInterval works out the interval to put on a call being set up, and
// reports false when the call has to be refused with 422 instead.
//
// The floor is the higher of what this server insists on and what the caller
// said it would accept, because a proxy may shorten an interval but never
// below the minimum the request carries.
func (s *Switchboard) sessionInterval(m *sip.Message) (time.Duration, bool) {
	asked := deltaSeconds(m.Header.Get("Session-Expires"))
	if asked > 0 && asked < s.cfg.MinSE {
		// Too short to agree to. The 422 carries the minimum, which is what
		// the caller needs to ask again with.
		return 0, false
	}
	floor := s.cfg.MinSE
	if callerFloor := deltaSeconds(m.Header.Get("Min-SE")); callerFloor > floor {
		floor = callerFloor
	}
	interval := s.cfg.SessionExpires
	if asked > 0 && asked < interval {
		// The caller wants to hear from the far end more often than this
		// server would have asked for, which is its business.
		interval = asked
	}
	if interval < floor {
		interval = floor
	}
	return interval, true
}

// offerSession writes the agreed terms onto the INVITE the callee is sent.
//
// The refresher parameter is carried across untouched. Which end refreshes is
// settled between the two telephones, and a proxy that put its own opinion in
// would be answering a question it was not asked.
func offerSession(out *sip.Message, interval, floor time.Duration) {
	value := strconv.Itoa(int(interval.Seconds()))
	if refresher := paramOf(out.Header.Get("Session-Expires"), "refresher"); refresher != "" {
		value += ";refresher=" + refresher
	}
	out.Header.Set("Session-Expires", value)
	out.Header.Set("Min-SE", strconv.Itoa(int(floor.Seconds())))
}

// agreedSession is the interval off an answer, which is the only one that
// counts. A 200 with no Session-Expires on it is a telephone that will not be
// refreshing anything, and a call between two of those is held to the ordinary
// idle timeout instead.
func agreedSession(m *sip.Message) time.Duration {
	return deltaSeconds(m.Header.Get("Session-Expires"))
}

// deltaSeconds reads the number off the front of a header, ignoring whatever
// parameters follow it. A header that is not there or not a number is no
// interval at all rather than an error: this is a call being set up, and the
// answer to a Session-Expires nobody can read is to carry on without one.
func deltaSeconds(v string) time.Duration {
	head, _, _ := strings.Cut(v, ";")
	n, err := strconv.Atoi(strings.TrimSpace(head))
	if err != nil || n <= 0 {
		return 0
	}
	return time.Duration(n) * time.Second
}

// paramOf reads one parameter off a header value.
func paramOf(v, name string) string {
	parts := strings.Split(v, ";")
	for _, p := range parts[1:] {
		k, value, ok := strings.Cut(strings.TrimSpace(p), "=")
		if ok && strings.EqualFold(strings.TrimSpace(k), name) {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

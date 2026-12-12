package switchboard

import (
	"log/slog"
	"sync"
	"time"

	"github.com/mevdschee/websip-server/internal/switchboard/sip"
)

// Binding is where one extension can be reached, and until when.
//
// There is one per extension rather than one per device, which is a decision
// and not a simplification. Two telephones registering the same account is two
// bindings on one address, and a call then either rings one of them or rings
// both and races; holding the newest is what almost every registrar does, and
// doing it deliberately means the log can say so when it happens instead of a
// telephone quietly stopping taking calls.
type Binding struct {
	Extension  string
	Contact    sip.URI  // where the telephone says it can be reached
	Source     sip.Addr // where its packets actually came from
	CallID     string
	CSeq       int
	Registered time.Time
	Expires    time.Time
	UserAgent  string
}

// Expired reports a binding whose time is up.
func (b *Binding) Expired(now time.Time) bool { return !now.Before(b.Expires) }

// Registrar is the list of who is reachable and where.
type Registrar struct {
	log   *slog.Logger
	mu    sync.RWMutex
	by    map[string]*Binding
	dirty bool
}

// NewRegistrar makes an empty one. What was in the last one is put back by
// Restore, which the caller does once it has read the file.
func NewRegistrar(log *slog.Logger) *Registrar {
	return &Registrar{log: log, by: map[string]*Binding{}}
}

// Set records or replaces a binding.
func (r *Registrar) Set(b *Binding) (replaced bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	old, existed := r.by[b.Extension]
	r.by[b.Extension] = b
	r.dirty = true
	return existed && old.Source != b.Source
}

// Remove drops one, which is what a REGISTER with no expiry asks for.
func (r *Registrar) Remove(extension string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.by[extension]; !ok {
		return false
	}
	delete(r.by, extension)
	r.dirty = true
	return true
}

// Lookup finds where an extension is, if it is anywhere.
func (r *Registrar) Lookup(extension string) (Binding, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	b, ok := r.by[extension]
	if !ok || b.Expired(time.Now()) {
		return Binding{}, false
	}
	return *b, true
}

// Count is how many telephones are reachable.
func (r *Registrar) Count() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	now := time.Now()
	n := 0
	for _, b := range r.by {
		if !b.Expired(now) {
			n++
		}
	}
	return n
}

// Reap forgets the bindings that have run out, and reports which. A
// registration that is not refreshed is a telephone that went away without
// saying so, which is the ordinary way a laptop is closed.
func (r *Registrar) Reap(now time.Time) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var gone []string
	for ext, b := range r.by {
		if b.Expired(now) {
			delete(r.by, ext)
			gone = append(gone, ext)
		}
	}
	if len(gone) > 0 {
		r.dirty = true
	}
	return gone
}

// ---------------------------------------------------------- across a stop ---

// SavedBinding is a binding as it goes on disk. The two addresses are written
// out as text because that is what they are on the wire, and a URI carries
// parameters that a struct of fields would quietly drop.
type SavedBinding struct {
	Extension  string    `json:"extension"`
	Contact    string    `json:"contact"`
	Source     sip.Addr  `json:"source"`
	CallID     string    `json:"call_id,omitempty"`
	CSeq       int       `json:"cseq,omitempty"`
	Registered time.Time `json:"registered"`
	Expires    time.Time `json:"expires"`
	UserAgent  string    `json:"user_agent,omitempty"`
}

// Snapshot is every binding still standing, for the state file.
func (r *Registrar) Snapshot() []SavedBinding {
	r.mu.RLock()
	defer r.mu.RUnlock()
	now := time.Now()
	out := make([]SavedBinding, 0, len(r.by))
	for _, b := range r.by {
		if b.Expired(now) {
			continue
		}
		out = append(out, SavedBinding{
			Extension: b.Extension, Contact: b.Contact.String(), Source: b.Source,
			CallID: b.CallID, CSeq: b.CSeq,
			Registered: b.Registered, Expires: b.Expires, UserAgent: b.UserAgent,
		})
	}
	return out
}

// Restore puts back what was written down, and reports how many came back.
//
// A restart is not a reason to give a telephone longer than it asked for, so a
// binding whose time was up while the process was away does not come back
// merely because it was on disk. What does come back has whatever is left of
// the expiry it was granted, and the ordinary sweep takes it away on time if
// the telephone has gone.
//
// This is worth being plain about, because the argument against doing it at
// all is a good one: a registration says a telephone is there, and coming back
// believing one is there sends calls into a void. But that is what the expiry
// is for, and the alternative is worse. Without this, a restart is every
// telephone unreachable until it happens to refresh, which is up to the whole
// registration interval of a system that is running and answering and simply
// will not put a call through. Over UDP there is no connection to have lost
// either: the binding is an address, and the address is as good as it was.
// Over TCP the socket really has gone, and a call to one of those gets a
// refused dial and a 480, which is the same answer a stale binding has always
// given.
func (r *Registrar) Restore(saved []SavedBinding, now time.Time) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	back := 0
	for _, s := range saved {
		if !now.Before(s.Expires) {
			continue
		}
		contact, err := sip.ParseURI(s.Contact)
		if err != nil {
			r.log.Warn("dropping a saved registration with an unreadable contact",
				"extension", s.Extension, "contact", s.Contact, "err", err)
			continue
		}
		r.by[s.Extension] = &Binding{
			Extension: s.Extension, Contact: contact, Source: s.Source,
			CallID: s.CallID, CSeq: s.CSeq,
			Registered: s.Registered, Expires: s.Expires, UserAgent: s.UserAgent,
		}
		back++
	}
	return back
}

// Dirty reports a registrar that has changed since it was last written, and
// Clean marks it written.
func (r *Registrar) Dirty() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.dirty
}

func (r *Registrar) Clean() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dirty = false
}

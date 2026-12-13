package push

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/url"
	"sort"
	"sync"
	"time"
)

// Store holds the subscriptions the browsers of a phone have handed over.
//
// A browser re-sends its subscription every time it opens the page, so losing
// one costs the notifications between now and that visit. On a machine that
// gets deployed to that is a real cost, so All hands them to the state file
// with everything else.
type Store struct {
	mu        sync.Mutex
	phones    map[string]*phoneSubs
	maxPhones int
	perPhone  int
	empty     func(phone string)
}

// WhenEmpty says what to do when a phone loses its last subscription, which is
// the moment it stops being reachable at all: it turned its notifications off,
// or the push service answered that the browser behind them is gone.
//
// The store does not know what that costs, and should not. What it costs is a
// registration standing for a telephone that can no longer be made to ring,
// and the thing that holds registrations is the one that gets told.
func (s *Store) WhenEmpty(f func(phone string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.empty = f
}

type phoneSubs struct {
	seen time.Time
	subs []Subscription
}

// NewStore caps both how many phones are remembered and how many browsers may
// subscribe to one, because everything in here arrives from outside.
//
// This is the one place in the program that is still bounded by a number
// somebody picked. A phone costs a WebSocket, which the operating system
// already limits; a subscription costs an unauthenticated POST, which nothing
// limits, so this store keeps its ceiling.
func NewStore(maxPhones, perPhone int) *Store {
	if maxPhones <= 0 {
		maxPhones = 4096
	}
	if perPhone <= 0 {
		perPhone = 8
	}
	return &Store{phones: map[string]*phoneSubs{}, maxPhones: maxPhones, perPhone: perPhone}
}

// Add records a subscription, replacing any earlier one with the same
// endpoint. A browser sends the same subscription on every page load, so this
// is nearly always a no-op that only moves the phone up the queue.
func (s *Store) Add(phone string, sub Subscription) {
	s.mu.Lock()
	defer s.mu.Unlock()

	r := s.phones[phone]
	if r == nil {
		s.evict()
		r = &phoneSubs{}
		s.phones[phone] = r
	}
	r.seen = time.Now()
	for i, existing := range r.subs {
		if existing.Endpoint == sub.Endpoint {
			r.subs[i] = sub
			return
		}
	}
	r.subs = append(r.subs, sub)
	if len(r.subs) > s.perPhone {
		// The oldest goes. A phone is two parties and a handful of devices
		// between them; past that it is somebody collecting endpoints.
		r.subs = r.subs[len(r.subs)-s.perPhone:]
	}
}

// Remove forgets one endpoint, and the phone with it once it is the last.
func (s *Store) Remove(phone, endpoint string) {
	s.mu.Lock()
	r := s.phones[phone]
	if r == nil {
		s.mu.Unlock()
		return
	}
	kept := r.subs[:0]
	for _, sub := range r.subs {
		if sub.Endpoint != endpoint {
			kept = append(kept, sub)
		}
	}
	r.subs = kept
	last := len(r.subs) == 0
	if last {
		delete(s.phones, phone)
	}
	empty := s.empty
	s.mu.Unlock()

	// Outside the lock. What this ends up doing is taking a telephone's
	// registrations down, which is a good deal more than a subscription store
	// should be doing while holding its own lock.
	if last && empty != nil {
		empty(phone)
	}
}

// Forget drops everything about a phone.
func (s *Store) Forget(phone string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.phones, phone)
}

// List returns a copy of a phone's subscriptions, so the caller can take its
// time over the network without holding the lock.
func (s *Store) List(phone string) []Subscription {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.phones[phone]
	if r == nil {
		return nil
	}
	return append([]Subscription(nil), r.subs...)
}

// Has reports whether anybody has asked to be told about a phone.
func (s *Store) Has(phone string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.phones[phone]
	return r != nil && len(r.subs) > 0
}

// Count reports what is being held, for the stats endpoint.
func (s *Store) Count() (phones, subs int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.phones {
		subs += len(r.subs)
	}
	return len(s.phones), subs
}

// evict makes phone for a new phone by dropping the ones nobody has opened for
// longest. The caller holds the lock.
func (s *Store) evict() {
	if len(s.phones) < s.maxPhones {
		return
	}
	ids := make([]string, 0, len(s.phones))
	for id := range s.phones {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		return s.phones[ids[i]].seen.Before(s.phones[ids[j]].seen)
	})
	for _, id := range ids[:len(s.phones)-s.maxPhones+1] {
		delete(s.phones, id)
	}
}

// ------------------------------------------------------------- the ringer --

// Notice is what a service worker is handed. It is small on purpose: a push
// message is encrypted but it still travels through somebody else's service,
// so it carries the caller id and the phone and not one thing more.
type Notice struct {
	Phone string `json:"phone"`
	// Call is the call that is coming in. A push service may take its time, and
	// a page can tell from this that the call was answered meanwhile.
	Call string `json:"call,omitempty"`
	// Name and Number are who this is from. Name is their username if they have
	// an account here. Number is the telephone number of a caller from outside,
	// or with Message the account, which is there to tell people apart and is
	// not shown.
	Name   string `json:"name,omitempty"`
	Number string `json:"number,omitempty"`
	// To is the account the call came in on: which of this telephone's lines
	// is ringing. A person with several of them needs it before they decide
	// whether to answer, and the notification is often all they will see.
	To  string `json:"to,omitempty"`
	URL string `json:"url"`
	// Test marks the one somebody asked for from the settings screen, so the
	// worker can say what it is rather than announcing a call that is not
	// coming.
	Test bool `json:"test,omitempty"`
	// Message marks one that is not about a call: Name has written.
	// What they wrote is not in it, because the operating system may keep it.
	Message bool `json:"message,omitempty"`
}

// messageTTL is how long a push service holds on to the news that somebody has
// written. Unlike a call that is still worth knowing hours later.
const messageTTL = 24 * time.Hour

// Attempt is what one push service made of one message. It is what the
// settings screen shows when somebody asks why their telephone is quiet, so
// the error is the push service's own words and not a summary of them.
type Attempt struct {
	Service string `json:"service"`
	Error   string `json:"error,omitempty"`
}

// Ringer is what the telephone line reaches for when a call arrives and the
// page that ought to ring is asleep, backgrounded, or not open at all.
type Ringer struct {
	sender *Sender
	store  *Store
	log    *slog.Logger
	ttl    time.Duration
}

// NewRinger ties a sender to a store. The TTL is how long a push service
// should hold a message for a handset that is offline: short, because a
// telephone that rings a minute after the caller gave up is worse than one
// that does not ring at all.
func NewRinger(sender *Sender, store *Store, ttl time.Duration, log *slog.Logger) *Ringer {
	if log == nil {
		log = slog.Default()
	}
	if ttl <= 0 {
		ttl = 30 * time.Second
	}
	return &Ringer{sender: sender, store: store, log: log, ttl: ttl}
}

// Store is where the subscriptions live, so the HTTP routes and the ringer can
// share one.
func (r *Ringer) Store() *Store { return r.store }

// PublicKey is the application server key a browser needs to subscribe.
func (r *Ringer) PublicKey() string { return r.sender.Key().Public() }

// Subscribed reports whether a phone has anybody listening for it.
func (r *Ringer) Subscribed(phone string) bool { return r.store.Has(phone) }

// Reachable is the same question, the way the core asks it.
func (r *Ringer) Reachable(device string) bool { return r.Subscribed(device) }

// Forget stops a phone from being notified, because it is not somebody's phone
// any more.
func (r *Ringer) Forget(phone string) { r.store.Forget(phone) }

// Ring notifies every browser subscribed to a phone and reports how many it
// went to. Zero means there is nothing out there to wake, which is what tells
// an arriving call not to bother holding on.
//
// The sends run in the background: a push service is somebody else's server on
// the far side of the internet, and a telephone call cannot wait on it.
func (r *Ringer) Ring(phone, call, name, number, to string) int {
	subs := r.store.List(phone)
	if len(subs) == 0 {
		return 0
	}
	r.background(phone, Notice{Phone: phone, Call: call, Name: name, Number: number, To: to, URL: "/"}, subs)
	return len(subs)
}

// Message notifies a phone that somebody has written, and not what.
func (r *Ringer) Message(phone, number, username string) int {
	subs := r.store.List(phone)
	if len(subs) == 0 {
		return 0
	}
	r.background(phone, Notice{Phone: phone, Name: username, Number: number, URL: "/", Message: true}, subs)
	return len(subs)
}

func (r *Ringer) background(phone string, notice Notice, subs []Subscription) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		r.deliver(ctx, phone, notice, subs)
	}()
}

// Test sends a notification now and waits for the answers.
//
// Ring cannot wait: a telephone call is happening and somebody else's server
// is not going to be allowed to hold it up. This one waits, because a person
// is standing in front of the settings screen wondering why their telephone is
// silent, and the answer is nearly always a sentence the push service already
// said out loud.
func (r *Ringer) Test(ctx context.Context, phone string) []Attempt {
	subs := r.store.List(phone)
	if len(subs) == 0 {
		return nil
	}
	return r.deliver(ctx, phone, Notice{Phone: phone, URL: "/", Test: true}, subs)
}

// deliver posts one notice to every subscription and reports how each went.
func (r *Ringer) deliver(ctx context.Context, phone string, notice Notice, subs []Subscription) []Attempt {
	body, err := json.Marshal(notice)
	if err != nil {
		return nil
	}
	opt := Options{
		TTL:     r.ttl,
		Urgency: "high",
		// One ring per phone replaces the last, so a handset that was off does
		// not come back to a stack of calls that have all long since ended.
		Topic: topicFor(phone),
	}
	if notice.Message {
		// One per sender, and never in the place of a call.
		opt = Options{TTL: messageTTL, Urgency: "high", Topic: "message" + notice.Number}
	}

	var mu sync.Mutex
	out := make([]Attempt, 0, len(subs))
	var wg sync.WaitGroup
	for _, sub := range subs {
		wg.Add(1)
		go func(sub Subscription) {
			defer wg.Done()
			service := serviceOf(sub.Endpoint)
			attempt := Attempt{Service: service}
			switch err := r.sender.Send(ctx, sub, body, opt); {
			case err == nil:
				r.log.Info("push: notified a browser", "phone", phone, "service", service)
			case errors.Is(err, ErrGone):
				r.store.Remove(phone, sub.Endpoint)
				attempt.Error = "the browser dropped this subscription"
				r.log.Info("push: the subscription is gone, forgetting it",
					"phone", phone, "service", service)
			default:
				attempt.Error = err.Error()
				r.log.Error("push: could not notify a browser",
					"phone", phone, "service", service, "err", err)
			}
			mu.Lock()
			out = append(out, attempt)
			mu.Unlock()
		}(sub)
	}
	wg.Wait()
	return out
}

// topicFor turns a phone id into something RFC 8030 will accept as a Topic:
// up to 32 characters of the base64url alphabet, which the id already is once
// the dashes that make it readable over the phone come out.
func topicFor(phone string) string {
	out := make([]byte, 0, len(phone))
	for i := 0; i < len(phone) && len(out) < 32; i++ {
		c := phone[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' {
			out = append(out, c)
		}
	}
	return string(out)
}

// serviceOf is the host of an endpoint, which is the only part of it worth
// putting in a log. The rest of the URL is the capability to send that browser
// a notification, and a log is not the place for one.
func serviceOf(endpoint string) string {
	if u, err := url.Parse(endpoint); err == nil && u.Host != "" {
		return u.Host
	}
	return "unknown"
}

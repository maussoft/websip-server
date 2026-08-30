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

// Store holds the subscriptions the browsers of a room have handed over.
//
// It is memory, like everything else here. A browser re-sends its subscription
// every time it opens the page, so a restart costs at most the notifications
// that would have arrived before somebody next opened the call; there is
// nothing here worth the trouble of a file, and nothing here that should
// outlive the process that was told it.
type Store struct {
	mu       sync.Mutex
	rooms    map[string]*roomSubs
	maxRooms int
	perRoom  int
}

type roomSubs struct {
	seen time.Time
	subs []Subscription
}

// NewStore caps both how many rooms are remembered and how many browsers may
// subscribe to one, because everything in here arrives from outside.
func NewStore(maxRooms, perRoom int) *Store {
	if maxRooms <= 0 {
		maxRooms = 4096
	}
	if perRoom <= 0 {
		perRoom = 8
	}
	return &Store{rooms: map[string]*roomSubs{}, maxRooms: maxRooms, perRoom: perRoom}
}

// Add records a subscription, replacing any earlier one with the same
// endpoint. A browser sends the same subscription on every page load, so this
// is nearly always a no-op that only moves the room up the queue.
func (s *Store) Add(room string, sub Subscription) {
	s.mu.Lock()
	defer s.mu.Unlock()

	r := s.rooms[room]
	if r == nil {
		s.evict()
		r = &roomSubs{}
		s.rooms[room] = r
	}
	r.seen = time.Now()
	for i, existing := range r.subs {
		if existing.Endpoint == sub.Endpoint {
			r.subs[i] = sub
			return
		}
	}
	r.subs = append(r.subs, sub)
	if len(r.subs) > s.perRoom {
		// The oldest goes. A room is two parties and a handful of devices
		// between them; past that it is somebody collecting endpoints.
		r.subs = r.subs[len(r.subs)-s.perRoom:]
	}
}

// Remove forgets one endpoint, and the room with it once it is the last.
func (s *Store) Remove(room, endpoint string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.rooms[room]
	if r == nil {
		return
	}
	kept := r.subs[:0]
	for _, sub := range r.subs {
		if sub.Endpoint != endpoint {
			kept = append(kept, sub)
		}
	}
	r.subs = kept
	if len(r.subs) == 0 {
		delete(s.rooms, room)
	}
}

// List returns a copy of a room's subscriptions, so the caller can take its
// time over the network without holding the lock.
func (s *Store) List(room string) []Subscription {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.rooms[room]
	if r == nil {
		return nil
	}
	return append([]Subscription(nil), r.subs...)
}

// Has reports whether anybody has asked to be told about a room.
func (s *Store) Has(room string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.rooms[room]
	return r != nil && len(r.subs) > 0
}

// Count reports what is being held, for the stats endpoint.
func (s *Store) Count() (rooms, subs int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.rooms {
		subs += len(r.subs)
	}
	return len(s.rooms), subs
}

// evict makes room for a new room by dropping the ones nobody has opened for
// longest. The caller holds the lock.
func (s *Store) evict() {
	if len(s.rooms) < s.maxRooms {
		return
	}
	ids := make([]string, 0, len(s.rooms))
	for id := range s.rooms {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		return s.rooms[ids[i]].seen.Before(s.rooms[ids[j]].seen)
	})
	for _, id := range ids[:len(s.rooms)-s.maxRooms+1] {
		delete(s.rooms, id)
	}
}

// ------------------------------------------------------------- the ringer --

// Notice is what a service worker is handed. It is small on purpose: a push
// message is encrypted but it still travels through somebody else's service,
// so it carries the caller id and the room and not one thing more.
type Notice struct {
	Room   string `json:"room"`
	Name   string `json:"name,omitempty"`
	Number string `json:"number,omitempty"`
	URL    string `json:"url"`
	// Test marks the one somebody asked for from the settings screen, so the
	// worker can say what it is rather than announcing a call that is not
	// coming.
	Test bool `json:"test,omitempty"`
}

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

// Subscribed reports whether a room has anybody listening for it.
func (r *Ringer) Subscribed(room string) bool { return r.store.Has(room) }

// Ring notifies every browser subscribed to a room and reports how many were
// reached for. Zero means there is nothing out there to wake, which is what
// tells a telephone line not to bother holding the call.
//
// The sends run in the background: a push service is somebody else's server on
// the far side of the internet, and a telephone call cannot wait on it.
func (r *Ringer) Ring(room, name, number string) int {
	return r.RingExcept(room, name, number, "")
}

// RingExcept is Ring with one subscription left out: the one belonging to
// whoever is placing the call. A browser calling the other party in its own
// room is subscribed to that room like everybody else, and a telephone that
// notifies you about the call you are making is worse than one that says
// nothing at all.
func (r *Ringer) RingExcept(room, name, number, except string) int {
	subs := r.store.List(room)
	if except != "" {
		// List already handed back a copy, so this filters in place.
		kept := subs[:0]
		for _, sub := range subs {
			if sub.Endpoint != except {
				kept = append(kept, sub)
			}
		}
		subs = kept
	}
	if len(subs) == 0 {
		return 0
	}
	notice := Notice{Room: room, Name: name, Number: number, URL: "/c/" + room}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		r.deliver(ctx, room, notice, subs)
	}()
	return len(subs)
}

// Test sends a notification now and waits for the answers.
//
// Ring cannot wait: a telephone call is happening and somebody else's server
// is not going to be allowed to hold it up. This one waits, because a person
// is standing in front of the settings screen wondering why their telephone is
// silent, and the answer is nearly always a sentence the push service already
// said out loud.
func (r *Ringer) Test(ctx context.Context, room string) []Attempt {
	subs := r.store.List(room)
	if len(subs) == 0 {
		return nil
	}
	return r.deliver(ctx, room, Notice{Room: room, URL: "/c/" + room, Test: true}, subs)
}

// deliver posts one notice to every subscription and reports how each went.
func (r *Ringer) deliver(ctx context.Context, room string, notice Notice, subs []Subscription) []Attempt {
	body, err := json.Marshal(notice)
	if err != nil {
		return nil
	}
	opt := Options{
		TTL:     r.ttl,
		Urgency: "high",
		// One ring per room replaces the last, so a handset that was off does
		// not come back to a stack of calls that have all long since ended.
		Topic: topicFor(room),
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
				r.log.Info("push: rang a browser", "room", room, "service", service)
			case errors.Is(err, ErrGone):
				r.store.Remove(room, sub.Endpoint)
				attempt.Error = "the browser dropped this subscription"
				r.log.Info("push: the subscription is gone, forgetting it",
					"room", room, "service", service)
			default:
				attempt.Error = err.Error()
				r.log.Error("push: could not ring a browser",
					"room", room, "service", service, "err", err)
			}
			mu.Lock()
			out = append(out, attempt)
			mu.Unlock()
		}(sub)
	}
	wg.Wait()
	return out
}

// topicFor turns a room id into something RFC 8030 will accept as a Topic:
// up to 32 characters of the base64url alphabet, which the id already is once
// the dashes that make it readable over the phone come out.
func topicFor(room string) string {
	out := make([]byte, 0, len(room))
	for i := 0; i < len(room) && len(out) < 32; i++ {
		c := room[i]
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

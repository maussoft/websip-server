// Package accounts gives a browser that has no SIP account one on the
// switchboard, as a baresip line, which is the form the rest of this program
// reads.
package accounts

import (
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"sync"
	"time"

	"github.com/mevdschee/websip-server/internal/users"
)

// ErrTooFast reports an address that is asking for accounts faster than it is
// allowed to.
var ErrTooFast = errors.New("accounts are being handed out too fast to this address, try again in a minute")

// ErrNotSaved reports an account that was made and could not be kept.
var ErrNotSaved = errors.New("the new account could not be saved")

// Config is what goes into an account line, and how fast one address may
// have them.
type Config struct {
	Domain    string
	Transport string
	Outbound  string
	Regint    int
	// PerMinute is how many accounts one address may have in a minute. Nobody
	// is asked who they are, so this and the limit on how many there can be
	// are all that stands between a stranger and every number there is.
	PerMinute int
	// Save writes the accounts down. One is only handed out once it has been,
	// because the browser keeps what it is given and never asks again: a crash
	// before the next write would leave it with a number that does not exist.
	Save func() error
	Log  *slog.Logger
}

// Minter hands out accounts.
type Minter struct {
	users  *users.Store
	cfg    Config
	limits *limiter
}

// New makes one on the given users.
func New(store *users.Store, cfg Config) *Minter {
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.PerMinute <= 0 {
		cfg.PerMinute = 10
	}
	if cfg.Regint <= 0 {
		cfg.Regint = 300
	}
	return &Minter{users: store, cfg: cfg, limits: newLimiter(cfg.PerMinute)}
}

// Mint makes one account and returns it as a baresip line. This is the only
// place a password is ever given out.
func (m *Minter) Mint(_ context.Context, name, from string) (string, error) {
	if !m.limits.allow(limitKey(from)) {
		return "", ErrTooFast
	}
	u, err := m.users.Mint(name)
	if err != nil {
		return "", err
	}
	if m.cfg.Save != nil {
		if err := m.cfg.Save(); err != nil {
			m.users.Delete(u.Extension)
			m.cfg.Log.Error("an account could not be written down, so it was not handed out", "err", err)
			return "", ErrNotSaved
		}
	}
	// Who it went to is left out on purpose. The address of somebody's browser
	// beside their number is not something a log needs to hold.
	m.cfg.Log.Info("account minted", "extension", u.Extension)
	return u.AccountLine(m.cfg.Domain, m.cfg.Transport, m.cfg.Outbound, m.cfg.Regint), nil
}

// limitKey is what an address is counted as. An IPv6 customer is given at
// least a /64, so counting single addresses there would be counting nothing.
func limitKey(from string) string {
	a, err := netip.ParseAddr(from)
	if err != nil {
		return from
	}
	a = a.Unmap().WithZone("")
	if a.Is4() {
		return a.String()
	}
	p, err := a.Prefix(64)
	if err != nil {
		return from
	}
	return p.String()
}

// ---------------------------------------------------------------- limiting ---

// limiter is a bucket per address that refills over a minute.
type limiter struct {
	perMinute int
	mu        sync.Mutex
	buckets   map[string]*bucket
	swept     time.Time
}

type bucket struct {
	tokens float64
	seen   time.Time
}

func newLimiter(perMinute int) *limiter {
	return &limiter{perMinute: perMinute, buckets: map[string]*bucket{}, swept: time.Now()}
}

func (l *limiter) allow(source string) bool {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sweep(now)
	b, ok := l.buckets[source]
	if !ok {
		b = &bucket{tokens: float64(l.perMinute), seen: now}
		l.buckets[source] = b
	}
	refill := now.Sub(b.seen).Minutes() * float64(l.perMinute)
	b.tokens = min(b.tokens+refill, float64(l.perMinute))
	b.seen = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// sweep forgets the addresses that have gone quiet, so the map is bounded by
// how many are asking now rather than by how many ever have.
func (l *limiter) sweep(now time.Time) {
	if now.Sub(l.swept) < 5*time.Minute {
		return
	}
	l.swept = now
	for source, b := range l.buckets {
		if now.Sub(b.seen) > 5*time.Minute {
			delete(l.buckets, source)
		}
	}
}

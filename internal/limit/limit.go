// Package limit rations what one address may do in a minute.
package limit

import (
	"net/netip"
	"sync"
	"time"
)

// Limiter is a bucket per key that refills over a minute.
type Limiter struct {
	perMinute int
	mu        sync.Mutex
	buckets   map[string]*bucket
	swept     time.Time
}

type bucket struct {
	tokens float64
	seen   time.Time
}

// New makes one that allows perMinute of something per key.
func New(perMinute int) *Limiter {
	return &Limiter{perMinute: perMinute, buckets: map[string]*bucket{}, swept: time.Now()}
}

// Allow takes one, and reports whether there was one to take.
func (l *Limiter) Allow(key string) bool {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sweep(now)
	b, ok := l.buckets[key]
	if !ok {
		b = &bucket{tokens: float64(l.perMinute), seen: now}
		l.buckets[key] = b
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

// Refund gives one back, for a limit that only counts what went wrong. Taking
// it first and returning it is what stops many tries at once from all looking
// before any of them has been counted.
func (l *Limiter) Refund(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if b, ok := l.buckets[key]; ok {
		b.tokens = min(b.tokens+1, float64(l.perMinute))
	}
}

// sweep forgets the keys that have gone quiet, so the map is bounded by how
// many are asking now rather than by how many ever have.
func (l *Limiter) sweep(now time.Time) {
	if now.Sub(l.swept) < 5*time.Minute {
		return
	}
	l.swept = now
	for key, b := range l.buckets {
		if now.Sub(b.seen) > 5*time.Minute {
			delete(l.buckets, key)
		}
	}
}

// Address is what an IP address is counted as. An IPv6 customer is given at
// least a /64, so counting single addresses there would be counting nothing.
func Address(from string) string {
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

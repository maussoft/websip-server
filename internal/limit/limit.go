// Package limit rations what one address may do in some time.
package limit

import (
	"net/netip"
	"sync"
	"time"
)

// Limiter is a bucket per key that refills over a window.
type Limiter struct {
	count   float64
	window  time.Duration
	mu      sync.Mutex
	buckets map[string]*bucket
	swept   time.Time
}

type bucket struct {
	tokens float64
	seen   time.Time
}

// New makes one that allows perMinute of something per key.
func New(perMinute int) *Limiter { return Per(perMinute, time.Minute) }

// Per makes one that allows count of something per key in every window.
func Per(count int, window time.Duration) *Limiter {
	return &Limiter{count: float64(count), window: window, buckets: map[string]*bucket{}, swept: time.Now()}
}

// Allow takes one, and reports whether there was one to take.
func (l *Limiter) Allow(key string) bool {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sweep(now)
	b, ok := l.buckets[key]
	if !ok {
		b = &bucket{tokens: l.count, seen: now}
		l.buckets[key] = b
	}
	refill := float64(now.Sub(b.seen)) / float64(l.window) * l.count
	b.tokens = min(b.tokens+refill, l.count)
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
		b.tokens = min(b.tokens+1, l.count)
	}
}

// sweep forgets the keys that have gone quiet, so the map is bounded by how
// many are asking now rather than by how many ever have. A bucket that has been
// left alone for a whole window is full again, so nothing is lost with it.
func (l *Limiter) sweep(now time.Time) {
	quiet := max(l.window, 5*time.Minute)
	if now.Sub(l.swept) < quiet {
		return
	}
	l.swept = now
	for key, b := range l.buckets {
		if now.Sub(b.seen) > quiet {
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

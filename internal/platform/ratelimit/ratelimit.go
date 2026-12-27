// Package ratelimit counts requests by key and says when one has sent too
// many. The counts are in this process's memory: a restart clears them, and
// each copy of the server counts what it sees.
package ratelimit

import (
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// Limiter allows each key n requests at once, then one more every per/n.
type Limiter struct {
	n   int
	per time.Duration

	mu        sync.Mutex
	keys      map[string]*rate.Limiter
	lastSweep time.Time
}

// New returns a Limiter that allows each key n requests in each period per.
func New(n int, per time.Duration) *Limiter {
	return &Limiter{n: n, per: per, keys: make(map[string]*rate.Limiter)}
}

// Allow counts one request of key. When the key has none left, ok is false,
// the request is not counted, and wait is how long until one is allowed.
func (l *Limiter) Allow(key string) (wait time.Duration, ok bool) {
	return l.allowAt(key, time.Now())
}

// allowAt is Allow at the time now.
func (l *Limiter) allowAt(key string, now time.Time) (wait time.Duration, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if now.Sub(l.lastSweep) >= l.per {
		l.sweep(now)
	}
	k := l.keys[key]
	if k == nil {
		k = rate.NewLimiter(rate.Every(l.per/time.Duration(l.n)), l.n)
		l.keys[key] = k
	}
	r := k.ReserveN(now, 1)
	if wait = r.DelayFrom(now); wait > 0 {
		r.CancelAt(now)
		return wait, false
	}
	return 0, true
}

// sweep forgets every key that has its n requests back. Such a key is
// answered as a new one is, so forgetting it changes no answer, and the
// memory holds only the keys seen in about the last two periods.
func (l *Limiter) sweep(now time.Time) {
	for key, k := range l.keys {
		if k.TokensAt(now) >= float64(l.n) {
			delete(l.keys, key)
		}
	}
	l.lastSweep = now
}

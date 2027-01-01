// Package clock gives the current time. One piece of work has one time, which
// ctx carries: the API sets it for a request (api.bindRequestTime), and a job
// sets it for each row (EnsureEffectiveNow). Without one, the real time is
// used.
//
// One exception: what a charge writes is dated when Stripe's answer arrives
// (AtArrival).
package clock

import (
	"context"
	"sync"
	"time"
)

// Clock gives the current time: ctx's, or the real time when ctx has none.
// Code that always needs the real time, such as the audit log, calls
// time.Now().UTC() itself.
type Clock interface {
	// Now returns ctx's time, or the real time in UTC when ctx has none.
	Now(ctx context.Context) time.Time
}

// Real returns the clock of the server.
func Real() Clock { return realClock{} }

type realClock struct{}

func (realClock) Now(ctx context.Context) time.Time {
	if t, ok := EffectiveNow(ctx); ok {
		return t
	}
	return time.Now().UTC()
}

// Fake is a clock for tests. A time in ctx still goes first, as with Real.
type Fake struct {
	mu      sync.Mutex
	current time.Time
}

// NewFake creates a fake clock fixed at the given time.
func NewFake(t time.Time) *Fake {
	return &Fake{current: t.UTC()}
}

// Now implements Clock.
func (c *Fake) Now(ctx context.Context) time.Time {
	if t, ok := EffectiveNow(ctx); ok {
		return t
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.current
}

// Set changes the clock to a specific time.
func (c *Fake) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.current = t.UTC()
}

// Advance moves the clock forward by the given duration.
func (c *Fake) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.current = c.current.Add(d)
}

// instantKeyType is unexported, so other packages bind an instant only
// through this package.
type instantKeyType struct{}

// instantKey is the ctx key for the bound instant; a zero time means none.
var instantKey = instantKeyType{}

// WithEffectiveNow returns ctx with t as its time.
func WithEffectiveNow(ctx context.Context, t time.Time) context.Context {
	return context.WithValue(ctx, instantKey, t.UTC())
}

// EnsureEffectiveNow returns ctx with a time: its own, or c's when it has
// none. Everything a piece of work writes then has the same date.
func EnsureEffectiveNow(ctx context.Context, c Clock) context.Context {
	if _, ok := EffectiveNow(ctx); ok {
		return ctx
	}
	return WithEffectiveNow(ctx, c.Now(ctx))
}

// AtArrival returns ctx with the time of c, in place of its own. Use it for
// what follows from Stripe's answer to a charge, so that it is dated when the
// answer came.
func AtArrival(ctx context.Context, c Clock) context.Context {
	return WithEffectiveNow(ctx, c.Now(WithoutInstant(ctx)))
}

// EffectiveNow returns ctx's time, and false when it has none.
func EffectiveNow(ctx context.Context) (time.Time, bool) {
	if ctx == nil {
		return time.Time{}, false
	}
	t, ok := ctx.Value(instantKey).(time.Time)
	if !ok || t.IsZero() {
		return time.Time{}, false
	}
	return t, true
}

// Now returns ctx's time, or the real time when it has none. Stores use it. A
// service uses its own Clock, so that a test can set a Fake.
func Now(ctx context.Context) time.Time {
	if t, ok := EffectiveNow(ctx); ok {
		return t
	}
	return time.Now().UTC()
}

// WithoutInstant returns ctx without its time. A job starts this way, and so
// does work that goes on after its request, so that each row gets its own
// time.
func WithoutInstant(ctx context.Context) context.Context {
	return context.WithValue(ctx, instantKey, time.Time{})
}

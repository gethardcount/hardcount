package ratelimit

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Two requests a minute: two at once, then one every 30 seconds. A refusal
// says how long is left and does not lengthen it.
func TestLimiter_AllowsNThenOneEveryPerOverN(t *testing.T) {
	l := New(2, time.Minute)
	start := time.Date(2026, 12, 27, 9, 0, 0, 0, time.UTC)
	for _, step := range []struct {
		after time.Duration
		wait  time.Duration
		ok    bool
	}{
		{0, 0, true},
		{0, 0, true},
		{0, 30 * time.Second, false},
		{10 * time.Second, 20 * time.Second, false},
		{30 * time.Second, 0, true},
		{30 * time.Second, 30 * time.Second, false},
		{90 * time.Second, 0, true},
	} {
		wait, ok := l.allowAt("a", start.Add(step.after))
		if ok != step.ok || wait != step.wait {
			t.Errorf("at +%s: wait %s, ok %v; want %s, %v", step.after, wait, ok, step.wait, step.ok)
		}
	}
}

func TestLimiter_CountsEachKeyOnItsOwn(t *testing.T) {
	l := New(1, time.Minute)
	if _, ok := l.Allow("a"); !ok {
		t.Fatal("the first request of a was refused")
	}
	if _, ok := l.Allow("b"); !ok {
		t.Error("b was refused for a's request")
	}
	if wait, ok := l.Allow("a"); ok || wait <= 0 || wait > time.Minute {
		t.Errorf("a's second request: wait %s, ok %v; want a refusal of at most a minute", wait, ok)
	}
}

// Requests of one key that arrive together share its count.
func TestLimiter_ConcurrentRequestsShareOneCount(t *testing.T) {
	l := New(50, time.Minute)
	now := time.Date(2026, 12, 27, 9, 0, 0, 0, time.UTC)
	var allowed atomic.Int64
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			for range 10 {
				if _, ok := l.allowAt("a", now); ok {
					allowed.Add(1)
				}
			}
		})
	}
	wg.Wait()
	if got := allowed.Load(); got != 50 {
		t.Errorf("%d of 200 requests at one instant were allowed, want 50", got)
	}
}

// Keys that have their requests back are forgotten, so a flood of addresses
// does not stay in memory. A key that still owes is kept.
func TestLimiter_ForgetsQuietKeys(t *testing.T) {
	l := New(2, time.Minute)
	start := time.Date(2026, 12, 27, 9, 0, 0, 0, time.UTC)
	l.allowAt("quiet", start)
	l.allowAt("busy", start.Add(59*time.Second))
	l.allowAt("busy", start.Add(59*time.Second))
	if _, ok := l.allowAt("busy", start.Add(61*time.Second)); ok {
		t.Error("a sweep forgot a key with no requests left, and let it through")
	}
	if l.keys["quiet"] != nil || len(l.keys) != 1 {
		t.Errorf("%d keys held after the sweep, quiet among them: %v; want busy only", len(l.keys), l.keys["quiet"] != nil)
	}
}

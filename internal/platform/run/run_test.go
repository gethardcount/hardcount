package run

import (
	"context"
	"testing"
	"time"
)

type key struct{}

// left is how long ctx has until its deadline.
func left(t *testing.T, ctx context.Context) time.Duration {
	t.Helper()
	end, ok := ctx.Deadline()
	if !ok {
		t.Fatal("no deadline")
	}
	return time.Until(end)
}

// A run started by a request outlives it, with the request's values, and has
// the limit it was given, not the request's.
func TestDetach_OutlivesTheRequest(t *testing.T) {
	request, cancel := context.WithTimeout(context.WithValue(context.Background(), key{}, "kept"), time.Minute)
	ctx, stop := Detach(request, time.Hour)
	defer stop()
	cancel()
	if ctx.Err() != nil || ctx.Value(key{}) != "kept" {
		t.Errorf("after the request ended: err %v, value %v; want none, kept", ctx.Err(), ctx.Value(key{}))
	}
	if d := left(t, ctx); d < 59*time.Minute || d > time.Hour {
		t.Errorf("%s left, want an hour", d)
	}
}

// A run inside a detached run ends with it: its own limit can only shorten it.
// The caller's own timeout in between is dropped, as any caller's is.
func TestDetach_InsideARunNeverAdds(t *testing.T) {
	outer, stop := Detach(context.Background(), time.Minute)
	defer stop()
	step, stopStep := context.WithTimeout(outer, time.Second)
	defer stopStep()
	for _, tc := range []struct {
		name      string
		limit     time.Duration
		low, high time.Duration
	}{
		{"longer than the run", time.Hour, 50 * time.Second, time.Minute},
		{"shorter than the run", 10 * time.Second, 9 * time.Second, 10 * time.Second},
	} {
		inner, stopInner := Detach(step, tc.limit)
		if d := left(t, inner); d < tc.low || d > tc.high {
			t.Errorf("%s: %s left, want %s to %s", tc.name, d, tc.low, tc.high)
		}
		third, stopThird := Detach(inner, time.Hour)
		a, _ := third.Deadline()
		if b, _ := inner.Deadline(); a.After(b) {
			t.Errorf("%s: a third run ends at %s, after the second's %s", tc.name, a, b)
		}
		stopThird()
		stopInner()
	}
}

// A run that has ended starts no other: Detach inside it is already over.
// Record still works.
func TestRecord_AfterTheRunEnded(t *testing.T) {
	ended, stop := Detach(context.WithValue(context.Background(), key{}, "kept"), -time.Second)
	defer stop()
	if again, stopAgain := Detach(ended, time.Hour); again.Err() == nil {
		t.Error("a run inside an ended one is live")
	} else {
		stopAgain()
	}
	ctx, stopRecord := Record(ended)
	defer stopRecord()
	if ctx.Err() != nil || ctx.Value(key{}) != "kept" {
		t.Errorf("record: err %v, value %v; want none, kept", ctx.Err(), ctx.Value(key{}))
	}
	if d := left(t, ctx); d < 9*time.Second || d > RecordLimit {
		t.Errorf("record has %s, want %s", d, RecordLimit)
	}
	inner, stopInner := Detach(ctx, time.Hour)
	defer stopInner()
	a, _ := inner.Deadline()
	if b, _ := ctx.Deadline(); inner.Err() != nil || !a.Equal(b) {
		t.Errorf("a run inside the record: err %v, ends %s; want it live until the record ends, %s", inner.Err(), a, b)
	}
}

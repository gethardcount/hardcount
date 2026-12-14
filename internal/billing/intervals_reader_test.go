package billing

import (
	"testing"
)

func TestSetIntervalReader_Validation(t *testing.T) {
	e := &Engine{}
	mustPanic := func(fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic")
			}
		}()
		fn()
	}
	// billing_intervals is the ONLY segment source (Phase 4) — a nil
	// snapshotter can never be a legitimate configuration.
	mustPanic(func() { e.SetIntervalReader(nil) })
}

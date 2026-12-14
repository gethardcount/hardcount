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
	// billing_intervals is the only record of a subscription's coverage, so
	// a nil reader is never a valid configuration.
	mustPanic(func() { e.SetIntervalReader(nil) })
}

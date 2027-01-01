package leader

import (
	"context"
	"time"
)

// AlwaysLead is a Gate for tests that always runs the work.
type AlwaysLead struct{}

// Lead implements Gate.
func (AlwaysLead) Lead(ctx context.Context, _ Role, _ time.Duration, work func(context.Context)) (bool, error) {
	work(ctx)
	return true, nil
}

// NeverLead is a Gate for tests that never runs the work.
type NeverLead struct{}

// Lead implements Gate.
func (NeverLead) Lead(context.Context, Role, time.Duration, func(context.Context)) (bool, error) {
	return false, nil
}

// ErrGate is a Gate for tests that always fails with Err.
type ErrGate struct{ Err error }

// Lead implements Gate.
func (g ErrGate) Lead(context.Context, Role, time.Duration, func(context.Context)) (bool, error) {
	return false, g.Err
}

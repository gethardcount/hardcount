package api

import (
	"context"
)

// stripeConnectedForTest answers a Stripe-connected check with connected, or
// with err.
type stripeConnectedForTest struct {
	connected bool
	err       error
}

func (s stripeConnectedForTest) HasFor(context.Context, string, bool) (bool, error) {
	return s.connected, s.err
}

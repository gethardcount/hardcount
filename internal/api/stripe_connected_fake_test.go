package api

import (
	"context"

	"github.com/gethardcount/hardcount/internal/domain"
)

// stripeConnectedForTest answers a Stripe-connected check with connected, or
// with err.
type stripeConnectedForTest struct {
	connected bool
	err       error
}

func (s stripeConnectedForTest) KeyStateFor(context.Context, string, bool) (domain.StripeKeyState, error) {
	if s.connected {
		return domain.StripeKeyConnected, s.err
	}
	return domain.StripeKeyNone, s.err
}

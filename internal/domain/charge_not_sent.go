package domain

import "errors"

// ErrChargeNotSent marks a charge that stopped before its first request to
// Stripe: the hold's re-check failed, the circuit breaker was open, or the
// Stripe credentials could not be read. Nothing can have been charged, so
// Collect answers 503 and the client may send the request again.
var ErrChargeNotSent = errors.New("charge not sent to Stripe")

package domain

import "errors"

// ErrChargeNotSent marks a charge that stopped before Hardcount sent Stripe
// any request for it. One of these stopped it:
//
//   - the charge's hold on the invoice was gone, the invoice had changed, or
//     reading them failed (ConfirmChargeHold);
//   - the circuit breaker was open;
//   - the Stripe credentials could not be read.
//
// No card can have been charged, so Collect answers 503 and the client may
// send the request again.
var ErrChargeNotSent = errors.New("charge not sent to Stripe")

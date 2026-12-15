package domain

import "errors"

// ErrChargeNotConfirmed marks a charge that stopped before it asked Stripe to
// take money. One of these stopped it:
//
//   - the charge's hold on the invoice, which lets one charge run at a time,
//     had ended or was about to end;
//   - the invoice had changed since the charge took its hold;
//   - reading the hold or the invoice failed;
//   - the circuit breaker was open;
//   - the tenant's Stripe credentials could not be read from the database;
//   - Stripe answered the request that creates the payment with a 429;
//   - Stripe's answer to that request did not say whether it made the
//     payment: a 5xx, a 409, a timeout or a network error, for example;
//   - the PaymentIntent could not be recorded (stamped) on the invoice before
//     its confirm.
//
// The create may have reached Stripe, but no confirm did, so no card can have
// been charged. Collect payment (POST /v1/invoices/{id}/collect) answers 503.
// A 503 is not stored under the request's Idempotency-Key, so the client may
// send the same request with the same key.
var ErrChargeNotConfirmed = errors.New("the charge stopped before it asked Stripe to take money: no confirm was sent, so no card can have been charged")

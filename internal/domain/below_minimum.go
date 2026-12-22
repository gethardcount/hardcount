package domain

import "github.com/gethardcount/hardcount/internal/errs"

// ErrBelowMinimumCharge is Stripe refusing to charge an invoice because its
// amount is below Stripe's minimum charge: $0.50 for USD, and a per-currency
// amount for the rest
// (https://docs.stripe.com/currencies#minimum-and-maximum-charge-amounts).
// Stripe's own code for it is amount_too_small. Collect payment and the hosted
// page's Pay answer it as a 409. payment.BelowMinimumError wraps it with
// Stripe's sentence.
//
// Nothing was charged and no bank was asked. A charge refused so marks the
// invoice failed, as for any charge Stripe refuses, and the customer gets no
// email.
//
// Hardcount learns the minimum from Stripe's answer, never from a table of its
// own. Stripe applies the minimum of the account's settlement currency when
// the charge needs converting. So a fixed table is exact only when the charge
// currency matches the currency of a bank account.
var ErrBelowMinimumCharge = errs.InvalidState("the amount is below Stripe's minimum charge, so it can't be charged by card").WithCode("amount_below_minimum")

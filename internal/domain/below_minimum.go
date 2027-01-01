package domain

import "github.com/gethardcount/hardcount/internal/errs"

// ErrBelowMinimumCharge means Stripe refused a charge because the amount is
// too small: under $0.50 for USD, and another amount for each other currency
// (https://docs.stripe.com/currencies#minimum-and-maximum-charge-amounts). The
// API answers 409. payment.BelowMinimumError wraps it with Stripe's sentence.
//
// Nothing was charged. The invoice is marked failed, and the customer gets no
// email.
//
// Hardcount has no table of these amounts. Stripe uses the minimum of the
// currency the account is paid out in, so a table could be wrong.
var ErrBelowMinimumCharge = errs.InvalidState("the amount is below Stripe's minimum charge, so it can't be charged by card").WithCode("amount_below_minimum")

# Stripe circuit breaker open

A circuit breaker stops calling a service that keeps failing, until it
recovers. Hardcount has one for two Stripe calls: the one that charges a
card, and the one that reads a charge whose result is not yet known. This
page also covers automatic charges skipped for another reason. Back to the
[runbook index](index.md).

## Symptom

- `hardcount_stripe_breaker_state == 2` (open; 1 = half-open, testing whether
  Stripe has recovered).
- Automatic charges are not made. Nothing is charged, nothing counts as a
  decline and no email is sent: the invoice stays `pending`, and a later run
  charges it. This is the correct behavior while the cause lasts.

## Why

- Those calls got no clear answer 5 times in a row (a 5xx, a timeout or a
  dropped connection), and the breaker tripped, so charges are not sent
  while Stripe is failing.
  Declines and other definite errors do not count, and neither does a
  rejected API key.
- The breaker is one per Hardcount process, shared by every account. One
  account's calls can open it for all of them on that replica.
- Stripe is rate limiting, or an account's Stripe credentials could not be
  read. These skip charges without tripping the breaker.

## Check

Search the logs for `auto-charge: left for the next run`. Each `WARN` line
names the invoice and the error: `the circuit breaker is open`, a rate
limit, or credentials that could not be read.

## Fix

1. Check Stripe's status page (`status.stripe.com`).
2. If only one account's charges are skipped, check its Stripe credentials
   in `Settings → Payments`, and rotate them if needed.
3. The breaker closes on its own: after a 30-second cool-off it lets one
   call through, and a success closes it. Skipped charges go out on the next
   billing run. Normally no manual action is needed.

## Verify

`hardcount_stripe_breaker_state` returns to 0 (closed), and new
`auto-charge: left for the next run` lines stop.

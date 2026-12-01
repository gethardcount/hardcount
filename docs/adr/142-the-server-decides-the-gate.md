# ADR-142: The server decides whether a gateway serves a customer

**Date:** 2026-12-01
**Status:** Accepted

## Summary

A gateway asks `GET /v1/gate` whether to serve a customer, and obeys the
answer. Each customer has a switch, `stop_when_credit_runs_out`: on for a new
customer, off for those from before the upgrade. Each server process holds its
answers in memory and reads a figure again behind an ask, so asking costs
little. Hardcount itself still never refuses usage.

## Context

A gateway read the live credit balance and decided on its own. It needed
Hardcount's ID of each customer, the currency to look at, and a rule for a
customer who holds no credit because they are billed by invoice: their figure is
0 as well. The read scans the customer's events of the period. On one laptop:
0.1 to 0.3 s at 100,000 events, 0.9 to 1.7 s at 1,000,000, once 8.9 s.

## Decision

- **The rule is the server's** (`internal/gate`). Served: credit is left, or
  the switch is off. Refused: credit used up, no active subscription, archived,
  unknown, or no ID. Every one is a `200` with its reason, so an error means
  only that there is no answer.
- **The customer is found as usage ingest finds it,** by external ID. The
  figure is the live balance in the currency the customer is invoiced in, the
  least one if several.
- **One answer is held per customer and process.** It is read again after 10
  times as long as its read took, at least 5 s. A read ends after 30 s, an
  answer is given for at most 5 minutes, and an ask with none waits 2 s, then
  answers `503 gate_unavailable`. Five figures are read at once.
- **A grant, an adjustment, a top-up's payment, an archive and the switch drop
  the answer** on their own process, after the commit. A read from before the
  drop is not held. Usage drops nothing.
- **The gate has a rate limit of its own, open while Redis is down.** Refusing
  would stop the operator's customers.

## Why this design

A rule in each gateway would differ from the server's, and a wrong one refuses
a paying customer or serves one who cannot pay. Who is gated is stored, never
guessed from whether a customer ever held credit.

## Alternatives considered

- **A. A running total kept at ingest.** Exact and cheap to read, but a second
  record of money that must match the close. Left until the limit below is met.
- **B. Read on every ask.** At 1,000,000 events that is a second of database
  time for each call.

## Consequences

### Positive

- A customer's reads take at most a tenth of one connection's time.

### Risks / open items

- **The stated limit is about ten customers of a million events a period.**
- A customer can pass zero by the usage of the answer's age, and the gateway's
  own cache.
- With several processes, a top-up handled by one shows on the others within
  the answer's age.
- The first ask about a customer with much usage, after a restart, can answer
  `503`.
- A usage-only key learns whether an external ID exists and what it has left.

## References

- [ADR-133](133-api-key-types-secret-and-ingest.md): the usage-only key
- Migration 00264
- [Stop usage when credit runs out](../stop-usage-when-credit-runs-out.md)

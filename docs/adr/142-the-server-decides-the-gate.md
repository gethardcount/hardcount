# ADR-142: The server decides whether a gateway serves a customer

**Date:** 2026-12-01
**Status:** Accepted, amended 2026-12-27

## Summary

A gateway asks `GET /v1/gate` whether to serve a customer, and obeys the answer.
Each customer has a switch, `stop_when_credit_runs_out`: on for a new customer,
off for those from before. Each server process holds its figures in memory. An
ask gets the held figure while nothing the answer depends on changed, which one
small read per ask shows. Hardcount itself still never refuses usage.

## Context

A gateway read the live credit balance and decided on its own. It needed
Hardcount's ID of each customer, the currency to look at, and a rule for a
customer who holds no credit because they are billed by invoice: their figure is
0 as well. The read scans the customer's events of the period. On one laptop: 0.1
to 0.3 s at 100,000 events, 0.9 to 1.7 s at 1,000,000, once 8.9 s.

## Decision

- **The rule is the server's** (`internal/gate`). Served: credit is left, or the
  switch is off. Refused: credit used up, no active subscription, archived,
  unknown, or no ID. Every one is a `200` with its reason. `429` and `5xx` mean no
  answer now, and the gateway uses its own last one. Other `4xx` mean the call is
  wrong, and never to serve.
- **The customer is found as usage ingest finds it,** by external ID. The figure
  is the live balance in the currency the customer is invoiced in, less what
  their issued invoices still have to draw
  (`domain.CustomerDrawsPendingSQL`, the rule commit relief uses): between a
  close and its draw, the usage is billed and its credit still in the balance.
- **Every ask reads the customer's marks,** one statement on existing indexes: the
  status and the switch, the newest 20 ledger entries, the active subscriptions
  with their plans and periods, and the invoices still to draw. **The figure is
  read again when any of these changed.** So no write has to tell the gate, and
  every process sees a change on the next ask. Usage and a grant's expiry change
  no mark: they show when the read is due.
- **A read takes the marks before and after its figure,** and starts over, at most
  twice, when they differ. A period that closes between the figure's reads is
  never held.
- **One figure is held per customer asked about in the last 5 minutes, and one
  read of a customer is in flight.** It is read again after 10 times as long as
  its read took, at least 5 s and at most 4 minutes. A read ends after 30 s. A
  figure is given for at most 5 minutes. After a change an ask waits for the new
  figure, then gets the old one; 2 s is the most an ask takes. Failed reads wait 5
  s, then twice as long each time, at most a minute, unless a mark changed.
- **Each process reads 5 figures at once,** all accounts together.
- **The gate has a rate limit of its own, counted in the process while Redis is
  down.**

## Why this design

A rule in each gateway would differ from the server's, and a wrong one refuses a
paying customer or serves one who cannot pay. Who is gated is stored, never
guessed from whether a customer ever held credit. A new customer is gated because
credit is sold first in the market this is for; an existing one is not, so an
upgrade stops no one.

A refusal is a `200`, so that a gateway's error handling never meets it.

## Alternatives considered

- **A. Every write that changes the answer drops it.** Thirteen places in five
  packages, stale on every other process, and wrong the day a writer forgets.
- **B. A running total kept at ingest.** Exact and cheap to read, but a second
  record of money that must match the close. Left until the capacity below is
  met.
- **C. Read the figure on every ask.** At 1,000,000 events that is a second of
  database time for each call.
- **D. Figures shared between processes, in Redis.** One more thing that must be
  up for an answer. The marks make the processes agree on changes without it.
- **E. Count the ledger instead of its newest entries.** 41 ms at 100,000 entries,
  because row-level security keeps the count from being index-only.

## Consequences

### Positive

- A customer's reads take at most a tenth of one connection's time.
- A held figure follows a change of credit at once, on every process.

### Risks / open items

- **Capacity of one process:** 5 figures at once. A customer whose read takes `d`
  uses `d / max(5 s, 10 d)` of one of the five. Past it, figures are read later
  than they are due, and first asks answer `503`, for every account on it.
- **Connections:** an ask takes one twice, for the key and for the marks, about
  1.3 ms in all, so one key at its 200 asks a second keeps about 0.3 of a
  process's 20 connections busy, and the figures at most 5 more.
- A customer can pass zero by the usage of the time to the next read, the read,
  the gateway's own keeping and its reporting.
- An entry dated before the newest 20 changes no mark.
- The billing profile's currency and prices are no mark either.
- The first ask about a customer with much usage, after a restart or 5 idle
  minutes, can answer `503`. One whose read takes over 30 s always does.
- When the database is down the key cannot be checked, so no ask is answered. The
  gateway's last answer covers it.
- A usage-only key learns whether an external ID exists and what it has left.

## Amendment 2026-12-09: one figure for every surface

- **The live balance is the gate's figure.** `billing.Engine.LiveCreditBalance`
  takes the spendable balance and what usage invoices still have to draw in one
  statement (`credit.Service.SpendableCredit`), and `InvoicedCredit` is its entry
  in the invoice currency. The live endpoint, the public cost dashboard and the
  customer page give what the gate gives; the gate alone reads again when its
  marks change during the read.
- **Each entry adds up:** `estimated_remaining_cents` − `past_zero_cents` =
  `balance_cents` − `waiting_for_credit_cents` − `unbilled_usage_cents`. The
  estimate still stops at zero; past zero is a field of its own, on the gate's
  answer too, so a gateway that serves while the estimate is above zero works
  as before.
- **Why.** The live read left out the waiting invoices, so a page could show
  credit the gate refused, from a close or a top-up until the billing run drew
  them.

## References

- [ADR-133](133-api-key-types-secret-and-ingest.md): the usage-only key
- Migration 00264
- [Stop usage when credit runs out](../stop-usage-when-credit-runs-out.md)

## Amendment 2026-12-10: the low warning reads the same figure

- **`credit.balance_low` follows the gate's figure**
  ([ADR-078, amendment 2026-12-10](078-prepaid-commits-phase-1.md#amendment-2026-12-10--creditbalance_low-follows-the-live-figure)).
  The `credit_warning` job reads it between two reads of the marks, as an
  ask does, with five reads of its own beside the gate's five.
- **It does not ride on the gate's reads.** Those cover only gated customers
  a gateway is asking about, on each process apart; the job covers every
  customer who holds credit.

## Amendment 2026-12-27: the gate has no request limit

The gate's own limit, 200 asks a second for each API key, is gone, and
Hardcount no longer uses Redis
([ADR-095](095-login-security-roadmap-and-mfa.md#amendment-2026-12-27-one-limit-before-sign-in-in-memory)).
Each process still reads 5 figures at once.

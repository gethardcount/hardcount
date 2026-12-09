# ADR-088: Customer credit balance applies to every invoice when it is collected, card charged the remainder

**Status:** Accepted (2026-07-11; amended 2026-10-08, 2026-10-19; amended 2026-11-30: no threshold invoice is made, see the [amendment](#amendment-2026-11-30-no-threshold-invoice); amended 2026-12-07: no card is charged for a usage invoice, see the [amendment](#amendment-2026-12-07-a-usage-invoice-is-paid-from-credit-only); amended 2026-12-09: credit pays usage invoices only, see the [amendment](#amendment-2026-12-09-credit-pays-usage-invoices-only))
**Context:** ADR-087 recorded credit-apply presence as a per-site product
decision (census D2, trap R1) rather than a refactor side-effect. This ADR is
that decision, grounded in a 103-agent adversarially-verified survey of
primary vendor docs (Stripe, Chargebee, Lago, Orb, Metronome — all claims
3-0 verified, 2026-07-11).

## Summary

**Amended 2026-12-09:** credit pays only a usage invoice. An invoice the operator makes, and a top-up, are paid in money ([amendment](#amendment-2026-12-09-credit-pays-usage-invoices-only)). The text below, which applies credit to every invoice, is kept as the record of what was decided.

**Amended 2026-12-07:** a usage invoice is paid from credit only: what credit leaves is not charged to a card ([amendment](#amendment-2026-12-07-a-usage-invoice-is-paid-from-credit-only)).

**Amended 2026-11-30:** billing thresholds are removed (migration 00259), so no threshold fire makes an invoice. Credit applies to every invoice that is still made, as below. The rest is kept as the record of what was decided.

A customer's credit balance applies automatically to every invoice: cycle close, threshold fires, a subscription's first invoice, the final invoice on cancel, and one-off manual invoices. The card is charged only what is left, and an invoice the balance fully covers is marked paid with no charge. There is no per-invoice or per-type opt-out, which matches Stripe, and no vendor surveyed skips a subscription's first or final invoice.

The credit is applied when the invoice is collected, not when it is finalized. The invoice is finalized and `invoice.finalized` is sent first; the one collector (`processAutoCharge`, [ADR-116](116-collection-intent-at-finalize-one-collector.md)) then applies credit right before any charge, usually within seconds of finalize. Every later attempt to collect an unpaid invoice applies credit again, so credit granted later can pay an older open invoice. So `amount_due_cents` in `invoice.finalized` is the amount before credit, and the payload carries `credits_applied_cents`. Amended 2026-10-19, see [the amendment](#amendment-2026-10-19-credit-is-applied-when-the-invoice-is-collected). Status: active, amended; prepaid commits ([ADR-078](078-prepaid-commits-phase-1.md)) keep their own rules.

## Decision

*Amended 2026-10-19: credit is applied when the invoice is collected, not at
finalize. See [the amendment](#amendment-2026-10-19-credit-is-applied-when-the-invoice-is-collected).
The text below is the 2026-07-11 decision.*

The customer credit balance auto-applies to **all** invoice types at
finalize-time amount computation — day-1 subscription-create, cancellation
final, and operator-composed manual invoices join the existing cycle-close and
threshold sites. The card is charged only the post-credit remainder; a fully
covered invoice settles paid with no payment attempt. No per-invoice or
per-type opt-out.

## Industry evidence (verified quotes, primary docs)

- **Stripe** applies the balance "to the next invoice finalised for the
  customer" — and its own definition of that population includes "manually
  create a one-off invoice." No per-invoice opt-out exists in GA ("You can't
  choose a specific invoice to apply the credit balance to"); partial coverage
  charges exactly the remainder ("The charge that gets generated for the
  invoice will be for the amount specified in amount_due"); full coverage
  auto-pays with no charge. (docs.stripe.com/billing/customer/balance,
  /invoicing/customer/balance, /api/invoices/object)
- **Chargebee** auto-applies at invoice generation to "all recurring and
  one-time invoices"; it is the only surveyed platform with per-invoice-type
  toggles (Credits Flexibility, Beta).
- **Lago** applies wallet credits to all subscription invoices at generation
  but **categorically excludes one-off invoices** with no override.
- **Orb** applies prepaid credits inside invoice calculation (pre-tax) but
  only to in-arrears charges — its credits are usage-commitment-flavored, a
  different primitive from a general balance.
- **Metronome** applies credits continuously against the draft.

Parity synthesis: **no platform excludes a subscription's first or final
invoice** from automatic application — Hardcount charging full price there was out
of parity with every surveyed vendor. One-off invoices split the industry
(Stripe+Chargebee apply, Lago excludes); Hardcount anchors on Stripe.

## Why apply at manual invoices too (the split call)

Stripe parity is Hardcount's stated anchor, and the two largest platforms agree.
The customer-visible logic is also simpler to explain: "your balance pays your
invoices" with no invoice-type asterisk. Rejected alternative: Lago-style
exclusion (shippable, but creates the support question "why didn't my credit
apply?"); deferred alternative: a Chargebee-style per-type toggle —
over-engineering pre-launch, trigger = the first design partner asking to
reserve balance for subscription charges only.

## Hardcount-specific boundaries

- The **credit ledger** is a general balance (refunds, goodwill,
  cancel-proration credits) — the Stripe model. **Prepaid commits (ADR-078)**
  are a separate line-item primitive and keep their own semantics; Orb's
  in-arrears-only rule applies to *its* commitment credits and is not imported
  here.
- Application happens at finalize-time amount computation (Stripe-exact:
  Hardcount's finalize step is the analogue of Stripe finalization), never at
  payment time, and never retroactively to already-finalized invoices.
  *Superseded 2026-10-19: credit is applied at collection, and again on each
  later collection attempt. See [the amendment](#amendment-2026-10-19-credit-is-applied-when-the-invoice-is-collected).*

## Implementation shape (trap R1 honored)

The new sites reuse the retry sweep's proven sequence — apply → reload →
settle-if-zero → collect — not billOnePeriod's block (whose $0 arm is
entangled with cycle-advance, trap R2):

*Amended 2026-10-08 ([ADR-116](116-collection-intent-at-finalize-one-collector.md)):
the per-site blocks below are gone. Every finalize site collects through one
collector (`processAutoCharge`), which applies credits before any charge on
every invoice. The policy of this ADR is unchanged; the mechanism below is
history.* *Corrected 2026-10-19: the timing changed too. Credit moved from
finalize to collection, see [the amendment](#amendment-2026-10-19-credit-is-applied-when-the-invoice-is-collected).*

- Engine: `applyCreditsAndCollect` wraps `collectAfterFinalize` for the day-1
  (`FinalizeOnCreateInvoice`) and final-on-cancel sites. An apply failure
  **flags for the sweep and returns without charging** — never a pre-credit
  card charge (the 2026-05-30 overcharge class); the sweep already re-applies
  credits atomically before charging, so recovery pre-exists.
- Manual finalize: the handler applies via a consumer-defined `CreditApplier`
  (wired to credit.Service in the composition root), then its existing
  zero-due settle arm handles full coverage; apply failure flags for the
  sweep, same as the engine.
- Cycle-close and threshold keep their existing in-place blocks (deliberate:
  behavior-preserving; billOnePeriod's is cycle-advance-entangled). Collapsing
  them onto `applyCreditsAndCollect` is a later, separate simplification.

## Amendment 2026-10-19: credit is applied when the invoice is collected

**What was wrong.** This ADR said credit applies at finalize, "never at
payment time, and never retroactively to already-finalized invoices". The
2026-10-08 amendment called the policy unchanged. But ADR-116 moved the
credit step into the collector, and the code has worked like this since:

- The invoice is finalized and `invoice.finalized` is sent. Then the
  collector applies credit, right before it settles or charges. The nudge
  after finalize runs it within seconds; the hourly sweep runs it for an
  invoice that is still queued.
- Credit is applied again on every later attempt to collect an unpaid
  invoice: each sweep visit to a queued invoice, each dunning retry, and an
  operator's **Collect payment** (`POST /v1/invoices/{id}/collect`). So
  credit granted later can pay an older open invoice on its next attempt.
  ADR-116 relies on this: the sweep's visit "settles it when credits arrive".

**Decision.** Keep the code's behaviour and fix the record (decided
2026-10-18 on [#1281](https://github.com/gethardcount/hardcount/issues/1281)).
Applying credit at collection means new credit pays what the customer
already owes at the next attempt, before the card is charged again. Stripe
applies its balance "to the next invoice finalised for the customer" (quoted
above); Hardcount differs from Stripe on purpose here.

**What integrators see.** `invoice.finalized` is sent before the credit
step, so its `amount_due_cents` is the amount before credit. Its payload now
carries `credits_applied_cents`, read from the invoice, so the two add up as
they do on the invoice. For an invoice made by the engine it is normally 0.
No event is sent when credit lowers `amount_due_cents` without paying the
invoice in full. `invoice.paid` is sent when credit covers all of it. To
know what is still owed, read the invoice (`GET /v1/invoices/{id}`).

**Considered and rejected: send `invoice.finalized` after the credit step.**
The event would then wait for the collector. The collector may charge the
card in the same run, so `invoice.paid` could arrive before
`invoice.finalized`. Some invoices are not collected right away (a proration
invoice waits for the sweep; another collector may hold the invoice's
lease), so the event would be late or need a second sender. And it would
still miss credit applied on a later attempt. The payload field has none of
these costs. With it, and with the docs saying what `amount_due_cents` means
there, a receiver knows the figure is before credit and reads the invoice for
what is still owed.

## Amendment 2026-11-30: no threshold invoice

Billing thresholds are removed (migration 00259). The threshold fire, one
of the invoice sites named in the Summary and the Decision, and its
in-place credit block are gone. Credit still applies, when the invoice is
collected, to the invoices that remain: the period close, a subscription's
first invoice, the final invoice of a cancel and one-off invoices. A
`threshold` invoice still in your records is collected like any other.

## Amendment 2026-12-07: a usage invoice is paid from credit only

A usage invoice, one a subscription's billing makes
(`domain.Invoice.PaidFromCreditOnly`), is no longer charged to a card for
what credit leaves. Credit still applies first, when it is collected. What
is left stays due, and the invoice stays queued (`auto_charge_pending`):
each visit of the collector applies the customer's credit again, so their
next credit purchase pays it, and the gate and the live balance count it
against their credit until then. The collector emails the customer the
invoice once, **Collect payment** answers `409` `paid_from_credit`, and the
hosted page offers no **Pay**. An invoice the operator makes, and a top-up,
keep this ADR's rule: credit first, then the card for the rest
(*superseded 2026-12-09: credit pays neither, see
[the amendment](#amendment-2026-12-09-credit-pays-usage-invoices-only)*). Migration
00279 put each open usage invoice back in the queue, and stops while a card
payment on one waits for Stripe's answer.

## Amendment 2026-12-09: credit pays usage invoices only

Credit pays only a usage invoice (`domain.Invoice.PaidFromCreditOnly`). An
invoice the operator makes, and a top-up, are paid in money: by card, on the
hosted page, or with a recorded payment. The collector applies no credit to
one. **Collect payment** charges the card for the whole amount, or answers
`409` `no_payment_method` when there is no card. Both read the kind before
they lock the invoice, which is safe because it never changes after the
invoice is created. `ApplyToInvoiceAtomic` refuses any other kind under the
invoice's row lock (`errs.ErrInvalidState`), so a caller that applied credit
to one would fail, not pay it. Only a top-up holds a commit line, so the
refusal also covers the store's old rule that a commit invoice takes no
credit, which is removed.

**Why.** This ADR followed Stripe's customer balance, which pays every
invoice, one-off invoices included. Hardcount's credit is not that balance.
A customer buys it with a top-up to spend on usage, like Lago's wallet and
Stripe's billing credits, and both of those leave one-off invoices out.
Lago excludes them with no override (see Industry evidence). Stripe says
"You can only apply credit grants to subscription items that use metered
prices and report usage through Meters". Its list of what they never pay
includes "One-off invoices that weren't created by a subscription"
(docs.stripe.com/billing/subscriptions/usage-based/billing-credits, read
2026-12-09). Since the 2026-12-07 amendment, credit is the only way Hardcount
collects a usage invoice, so credit spent on an operator's invoice would be taken
from the customer's usage. The support question that
[the split call](#why-apply-at-manual-invoices-too-the-split-call) feared,
"why didn't my credit apply?", now has a one-line answer: credit pays usage.

No migration: credit already applied to an operator's invoice stays applied.
The [upgrade notes](../upgrades.md#credit-pays-usage-invoices-only) list
each unpaid one whose customer holds credit.

From the same day a usage invoice carries no tax, because the credit was
taxed when it was bought ([ADR-078's 2026-12-09
amendment](078-prepaid-commits-phase-1.md#amendment-2026-12-09--the-purchase-carries-the-tax-the-usage-carries-none)).
So credit is the only thing that pays a usage invoice still being
collected: recording a payment on one answers `409` `paid_from_credit`. A
written-off one still takes a payment.

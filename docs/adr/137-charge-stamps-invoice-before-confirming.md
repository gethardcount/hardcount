# ADR-137: A charge puts its PaymentIntent on the invoice before confirming it

**Date:** 2026-11-10
**Status:** Accepted (amended 2026-12-07: void and a recorded payment are the exits of an unclear charge; amended 2026-12-15: an unclear create ends its attempt, and Collect answers a stop before the confirm `503`; amended 2026-12-15, later: an ended hold is free; amended 2026-12-15, last: the stamp checks the hold and the counter only; amended 2026-12-22: the circuit breaker is removed; amended 2026-12-22, later: one rule for every interrupted charge; amended 2026-12-27: why two calls, and Indian cards)
**Supersedes:** [ADR-107](107-unknown-is-terminal-until-a-human.md)'s parked
state and [ADR-127](127-a-lost-charge-result-is-resolved-by-asking-stripe.md)'s customer-list
check, for charges this version makes.
**Amends:** [ADR-001](001-paymentintent-only-stripe.md) (a charge is two
PaymentIntent calls), [ADR-105](105-charge-idempotency-key-seed.md) (the
counter moves only on PaymentIntent stamps and on the clear of a hold whose
charge confirmed nothing),
[ADR-117](117-one-payment-intent-per-invoice-deferred.md) (option C, below).

## Summary

Every off-session charge is three steps: create the PaymentIntent
unconfirmed, put it on the invoice as an unknown outcome, then confirm it.
The second step is one compare-and-set on the invoice row, and nothing is
confirmed unless it applied. So before any money can move the invoice itself
names the payment, and every way a confirm can end without an answer (a
crash, a timeout, a 500, a refused key) leaves a state Hardcount already
resolves: the unknown sweep reads that PaymentIntent by id, records its
payment, or cancels it for good and frees the invoice. Invoices are no longer
parked for 24 hours, the risk that a payment Stripe completes after that wait
is a second charge (ADR-127 R10) is gone. Since 2026-12-15 there is no
stale-hold sweep either: a hold that has ended is free, because an attempt
confirms only a PaymentIntent it stamped while its hold was live (amendment
2026-12-15, later). The charge hold still allows one attempt at a time; this
ADR does not replace it.

## Context

With create and confirm in one call (`confirm=true`), a 500, a 409, a network
error or a timed-out call named no PaymentIntent. Stripe keeps an idempotency
key for at least 24 hours and replays a saved 500 under it, and during incident
recovery it may still complete the request (Stripe,
[advanced error handling](https://docs.stripe.com/error-low-level)). So a
same-key retry returned the same error for a day, and the only other tool was
a scan of the customer's PaymentIntents. Hardcount parked the invoice, kept
its hold, and charged again under a new key once 24 hours of absence had
passed, accepting that a payment Stripe created even later became a duplicate
(R10).

Stripe's one-call recovery is weak among providers. Juspay and PayU answer
"not found" for an id the merchant chose, GoCardless answers a reused key with
the existing payment, and Checkout.com lists payments by the merchant's
reference. Only Square, among eleven other providers checked on 2026-11-10,
offers what Stripe's two calls give: a handle with an id, created before money
moves, that can be canceled into a final "nothing happened" (provider
research report, 2026-11-10).

Verified in Stripe test mode (2026-11-09): a create replays its PaymentIntent
under the same key; confirming a succeeded PaymentIntent returns
`payment_intent_unexpected_state`; a PaymentIntent succeeds once; a canceled
one refuses a confirm; `error_on_requires_action` needs
`payment_method_types=card`; two creates under different keys both charged,
which is why the hold stays.

## Decision

`sendCharge` (internal/payment/stripe.go):

1. `CreateUnconfirmedPaymentIntent` under the attempt's idempotency key. No
   money moves.
2. `StampPendingConfirm` (internal/invoice/postgres.go): one UPDATE that sets
   the invoice to `unknown` on the PaymentIntent and moves the counter, only
   if the hold is still the caller's and not yet ended (`clock_timestamp()`)
   and the counter is the one the key was built from. The attempt row is
   written in the same transaction.
3. `ConfirmPaymentIntent` only if the stamp applied.

A stamp that does not apply ends the attempt (`EndUnstampedAttempt`): the
hold is cleared and the counter moved in one compare-and-set, so the next
charge sends a new key. The PaymentIntent the create made stays unconfirmed
at Stripe.

After the confirm: a success settles the invoice; a decline (a card error)
is reported through the settlement primitive; a confirm request Stripe
refuses outright (an invalid request, told by its type and not by whether
the error names the PaymentIntent) marks the invoice failed with no
PaymentIntent, sends no customer email, and cancels the PaymentIntent.
Anything else needs no write, because the invoice already says `unknown` on
the PaymentIntent. The unknown sweep reads it once the hold has ended:
succeeded is recorded, also when the payment was refunded at Stripe since
(the refund is recorded by its own webhook, ADR-134), so the result does not
depend on whether the sweep or the payment's webhook comes first; processing
is followed; one still awaiting its confirm is canceled, read again, and
ended with no customer email (`EndAttemptWithoutPayment`: back to pending, or
failed for a dunning retry); a decline is recorded as the decline it was. A
payment error with no charge (the payment needs the customer to
authenticate) is a decline too, and the customer is told.

The stale-hold sweep makes no Stripe call. Every claim writes
`invoices.charge_hold_token` equal to the hold. A stale hold carrying its
token on an invoice still pending or failed is a charge that never stamped,
so never confirmed: the hold is cleared and the counter moved, by a
compare-and-set on the same row the stamp writes, so exactly one of the two
wins. On any other invoice the hold is a leftover and is cleared. A hold
without its token, or a park, was left by the one-call version: kept and
reported, never resolved on a guess.

The token is transition code. The upgrade check below is the upgrade path;
the token covers the one case that check cannot see: a copy of the previous
version still running against the new schema (a rolling deploy, where the
old copies are being stopped while they may be mid-charge) takes a hold
after the check passed. Without the token the sweep would clear that hold
and the invoice would be charged again while the old copy's one-call charge
may have taken money. The column, its write in the claim, the sweep's
"earlier version" branch and the parked surface can all be removed in the
release after the one that ships this.

Write-off is allowed on any `unknown` invoice while no charge holds it.
Migration 00225 adds the token column and refuses to run while any open or
written-off invoice has a charge hold or a parked charge from the previous
version. Written-off invoices count because the previous version still
settles those (it records a payment it finds, and ends a park) and this
version does not.

## Why this design

Make the record exist before the irreversible step, and put it where every
reader already looks. Once the invoice names the PaymentIntent, "what did
this charge do?" has one answer to read by id, and "nothing happened" is made
final by a cancel instead of assumed after a wait. Time-based guessing (the
24-hour park) becomes state-based fact.

Putting the record on the invoice row, not beside it, is what keeps this
small. The claim, the stamp, every settle and the stale-hold clear are
compare-and-sets on one row, so there is no second record to keep in step
with the hold, and the existing `unknown` state, its sweep and its action
gate (no void, no offline payment, no second charge, credit notes deferred)
apply to a charge in flight without new code. An offline payment or a credit
note that lands before the stamp makes the stamp fail, so nothing is
confirmed; one attempted after it is refused. The one-call design detected
those as second payments after the fact.

The provider-neutral rule is "save the attempt before moving money; resolve
by reading, never by blind retry; cancel where the provider allows". The
create/confirm split is how the Stripe adapter meets it. Other providers meet
it differently: Razorpay orders cannot be canceled, PayPal's documented
recurring charge is one call, and Checkout.com repeats a payment on a same-key
retry after a 5xx. Those adapters will keep a waiting rule where the provider
gives no cancel.

## Alternatives considered

- **A. Keep one call (main before this ADR).** Simplest client, one Stripe
  call per charge. Rejected: it keeps the parked state, the 24-hour wait and
  R10, because nothing named the payment that might still appear.
- **B. One PaymentIntent per invoice (ADR-117).** Every channel confirms the
  same PaymentIntent. Still deferred: the hosted page would move off Checkout,
  amounts would track credit notes, and Stripe cancels a PaymentIntent after
  10 failed confirms, so it needs replacement anyway. This ADR is its
  off-session half.
- **C. Save the PaymentIntent on the attempt row, tagged with the hold.**
  Built first and reviewed three times (2026-11-10). It left the invoice
  pending during the charge, so a second record had to be kept in step with
  the hold: a token, a stamp on the attempt, a guarded save, a re-stamp on a
  replayed create, a locked clear, and a stale-hold sweep that read Stripe
  beside the unknown sweep. Most of the reviews' serious findings were in
  that bookkeeping, and the production code came out 137 lines larger than
  the one-call design. Stamping the invoice instead came out 164 lines
  smaller.
- **D. A one-release transition that resolves the previous version's holds
  and parks through its customer-list search.** Built and tested, then
  dropped: Hardcount has no production deployments, so the upgrade check
  replaces about 330 lines of code that would protect state that does not
  exist and be deleted a release later. What remains of a transition is the
  hold token (Decision): a column, one write, one list predicate and one
  sweep branch that keeps such a hold for a person.

## Consequences

### Positive
- No parked state, no customer search, no 24-hour wait, no R10.
- An unclear charge resolves at the first billing tick after its hold ends:
  minutes, by one read by id.
- One sweep talks to Stripe about a charge, not two.
- The charge no longer saves anything after an unclear answer, so the rule
  about which contexts may save one (ADR-127, "by cause") is gone.
- An offline payment, a void or a credit note cannot land while a confirm is
  at Stripe.

### Risks / open items
- One more Stripe call per charge.
- For the second or so a charge takes, the invoice shows `unknown` ("Stripe
  hasn't confirmed this charge yet"), and the counter moves at the stamp and
  again at a paid or failed outcome.
- A 429, unreadable credentials or a refused key at the confirm leaves the
  invoice `unknown` until its hold ends and the next tick reads the
  PaymentIntent, where the same error at the create is a quiet skip.
- An unconfirmed PaymentIntent a lost create leaves at Stripe stays there,
  uncancelled. It can take nothing (only one stamped on the invoice is ever
  confirmed), but it shows in the Stripe dashboard.
- A payment that succeeds while the invoice was settled by another
  PaymentIntent (a hosted page left payable at Stripe, ADR-068's residual) is
  flagged by its webhook; if that webhook is also lost, nothing reads it.
  The one-call design's customer-list sweep caught that case.
- A confirm and a cancel racing at Stripe: Stripe guarantees one loses; which
  one, and how it reports, needs a live test-mode check.
  *(2026-12-27, checked: 80 rounds in Stripe test mode, and our books agreed
  with Stripe in all. A cancel that comes first stops the payment. After a
  payment, Stripe refuses the cancel, and the next look records the payment.
  After a decline, Stripe allows the cancel, and we still record the decline.)*
- Stripe India e-mandates (debits 24+ hours after the call) are untested.
  *(2026-12-27: Hardcount makes no mandate; see the
  [amendment](#amendment-2026-12-27-why-two-calls-and-indian-cards).)*
- Four independent reviews (2026-11-10). The fourth, of this form, found no
  path to a confirm without the stamp, and four gaps, fixed with tests: the
  unknown sweep's cool-off was measured on a test clock's simulated instant;
  a confirm request Stripe refused was reported as a bank's decline; the
  upgrade check did not turn the row-level-security bypass on; a late note
  could reopen a closed attempt row.
- The parked-invoice surface (the gate's parked branch, the dashboard banner,
  `hardcount_parked_invoices`) triggers after the upgrade only for a hold or
  a park that a copy of the previous version left by running beside this
  one. It is removed with the hold token in a follow-up change.
- A fifth review, of the pull request (four reviewers, 2026-11-10), found no
  path to a double charge or to a confirm without the stamp, and these,
  fixed with tests: a refused confirm request whose error names the
  PaymentIntent was still reported as a decline; a refused stamp left the
  key to be reused with another amount; the upgrade check let written-off
  holds and parks through; the store still accepted a park; the stamp's
  amount predicate had no test.
- A written-off invoice whose charge is `unknown` is reached more often (a
  write-off is allowed once the hold ends). Its relief drafts wait for the
  unknown sweep (ADR-050 amendment).
- Upgrade: keep the previous version running until it has finished its
  charges, then stop it and start the new one; one version at a time.

## Amendment 2026-11-10: a settle frees the hold of the attempt it ends

The hold outlived the answer that ended its attempt. A confirm with no answer
keeps its hold; when the result then arrived by webhook, the invoice went to
`failed` (or `paid`) and the hold stayed until it ended and the stale-hold
sweep cleared it, which the sweep counted as "never confirmed a payment". For
about an hour (until the first scheduled run at least 15 minutes after the
charge) the hosted page, Collect, void and offline payment were refused on an
invoice whose customer had just been told the payment failed.

The settle now clears `auto_charge_claimed_until` in the write that records
the result.

- **Paid:** it clears any hold, whoever took it. Nothing can charge a paid
  invoice, and a charger that has claimed and not yet stamped finds its stamp
  refused.
- **Failed:** it clears the hold only if the invoice was in flight (`unknown`
  or `processing`) on that PaymentIntent, and the hold carries its token. No
  claim admits an in-flight invoice, so a hold on one is that attempt's. A
  failure report in any other state leaves the hold, which may be a charger's
  that has claimed and not yet stamped. A hold without its token is an
  earlier version's, which the stale-hold sweep keeps for a person.

The owner's own release is a compare-and-set on its hold value and finds
nothing to do. The dunning-side releases are removed: the one in the failure
settle's hook (`ReleaseRetryChargeHoldTx`) and the retry's own
(`releaseRetryHold`, `RetryError.Hold`), which no reachable state needs.

A charge whose processing stamp is refused, and which finds the invoice
naming another attempt's PaymentIntent (in flight on it, or failed on it),
returns an error, not that row. This window is new: the settle frees the hold
while the first charger may still be inside its confirm. A dunning retry that
gets the error is skipped uncounted and tries again on its schedule; its
payment's failure was recorded by the settle that won, and its dunning warning
is not sent.

## References

- ADR-001, ADR-068, ADR-105, ADR-107, ADR-117, ADR-127.
- Migration 00225 (`charge_hold_token`, the upgrade check).
- [Stripe: advanced error handling](https://docs.stripe.com/error-low-level)
- [Stripe: PaymentIntent lifecycle](https://docs.stripe.com/payments/paymentintents/lifecycle)
- Provider research, 2026-11-10: Razorpay, Cashfree, Juspay, PayU, PayPal,
  Braintree, Adyen, Checkout.com, Mollie, GoCardless, Square.

## Amendment 2026-11-24: the transition code is removed

As planned above, the release after the one that shipped this removes the
transition code: the hold token (migration 00245 drops
`invoices.charge_hold_token`), the stale-hold sweep's "earlier version"
branch and its `earlier` result, and the parked surface (the gate's
`payment_unidentifiable` refusal, the dashboard banner and
`hardcount_parked_invoices`). The store no longer accepts `unknown` from
`StampChargeOutcome`: only `StampPendingConfirm` writes it.

A stale hold is now cleared the same way whichever claim took it. On an
invoice open for payment (finalized, or an unpaid top-up) whose payment is
still pending or failed, the hold is cleared and the counter moved. On any
other invoice, a written-off or voided one among them, the hold is cleared
and the counter stays. A failure settle frees the hold of the attempt it
ends without checking a token.

## Amendment 2026-12-07: void and recorded payment are the exits of an unclear charge

With the write-off removed (ADR-110, amendment 2026-12-07), a void and a
recorded payment take its place as the exits of an invoice whose payment is
`unknown`. Both are refused while a charge holds the invoice, and allowed
once its hold has ended, through the same `PaymentBlocksActionHeld` rule the
write-off used. A credit note and a collect stay refused on `unknown`.

Neither settles a payment Stripe reports later:

- After a void, the unknown sweep keeps reading the PaymentIntent. A success
  is flagged as `payment.received_on_voided_invoice`, and the sweep stops
  reading it. A decline moves the payment to `failed` and sends no email. A
  PaymentIntent canceled with no answer leaves the payment `pending`, or
  `failed` after an earlier decline.
- After a recorded payment, the invoice is paid and no longer names the
  PaymentIntent, but the charge's attempt row does, and stays open. The
  unknown sweep reads the PaymentIntent through it until Stripe gives a
  final answer: a success is flagged as `payment.duplicate_charge`, by the
  sweep or the webhook, whichever reads it first. A decline or a cancel
  changes nothing on the invoice; a PaymentIntent that never finished is
  canceled first. Each final answer closes the attempt, and the sweep stops.
- The sweep skips an invoice that changed during its Stripe read only when
  this same PaymentIntent settled it. One paid another way meanwhile (a
  recorded payment) goes on to the settlement primitive, which flags the
  payment as a second one.

So "an offline payment, a void or a credit note cannot land while a confirm
is at Stripe" (Consequences) now holds for a void and an offline payment
while the hold is live. The hold lasts 5 minutes and the confirm call 30
seconds at most, so only a confirm stalled past its hold can meet one; its
success is then flagged as above.

The unknown sweep runs once per billing tick (hourly in production), so an
operator can act before Hardcount has asked Stripe once.

## Amendment 2026-12-15: an unclear create ends its attempt

A create that gets an unclear answer (a 5xx, any 409, a timeout, a network
error) now ends its attempt the way a stamp that does not apply ends it:
`EndUnstampedAttempt` clears the hold and moves the counter in one
compare-and-set, so the next charge can go at once under a new key. Before,
the hold stayed until the stale-hold sweep cleared it and moved the counter,
15 to about 75 minutes after the charge began, and **Collect payment**
answered `payment_in_flight` until then.

It is safe for the same reason the stale-hold sweep's clear is safe. No
confirm was sent, and only a PaymentIntent stamped on the invoice is ever
confirmed. The stamp needs the counter the key was built from, so the
PaymentIntent an unclear create may have made can never be stamped once the
counter has moved. A create Stripe is still running when the next charge
goes leaves at most one more unconfirmed PaymentIntent, which takes nothing
(Risks). That bound is per create, not per invoice: during a Stripe
incident each further unclear create on the invoice can leave one, and only
the circuit breaker limits how many.

When `EndUnstampedAttempt`'s write fails, it now keeps the hold and returns
the error, and the stale-hold sweep later clears the hold and moves the
counter. It used to release the hold alone. That was harmless while only a
stamp that did not apply called it: the old key handed the next charge the
same PaymentIntent. After an unclear create the old key can carry a 500
Stripe saved, which the next charge would get once more, one more failure
for the circuit breaker every tenant shares.

Unreadable credentials and a 429 on the create still release the hold and
keep the counter. No request left without credentials, and after a 429 the
same key hands the next charge the PaymentIntent the first create made, if
Stripe made one.

**Collect's answer (2026-12-15, later).** A charge that stops before its
confirm, for any of the causes above, returns an error that matches
`domain.ErrChargeNotConfirmed`. **Collect payment** answers it `503`
`collect_unavailable`, which frees the request's `Idempotency-Key`, so the
same request may be sent again. Before, a 429 on the create, an unclear
create and a stamp that did not apply answered `500` `internal_error`, which
the key replayed for 24 hours. Every other error keeps its own answer: a
refused key still answers `502`, and so does a 429 on the confirm.

## Amendment 2026-12-15, later: an ended hold is free

[ADR-127](127-a-lost-charge-result-is-resolved-by-asking-stripe.md)'s
amendment of 2026-12-15 removes the stale-hold sweep. A hold that has ended
is free because of this record's order: an attempt confirms only a
PaymentIntent it stamped on the invoice while its hold was live. The stamp
now takes the invoice row lock before its compare-and-set, so it reads the
clock only after any hosted-page claim that saw the hold ended has finished;
ADR-127's amendment says why. Where the amendments above say a hold that
stays waits for the stale-hold sweep, it now ends on its own, five minutes
after its claim, and the next claim that takes it moves the counter.

**Another provider.** A charge is two calls: create, then confirm once the
invoice names the payment. An ended hold is free only because of that order:
a provider that charges in one call, or whose charge cannot be canceled,
needs its own rule for when a hold ends. The same sentence is at
`billing.InvoiceCharger` and `invoice.PaymentCharger`, where a second
provider would plug in.

**While two versions run.** During a rolling deploy from a version without
this amendment, every pair of an old and a new writer is safe but one. The
old version treats an ended hold as still held, which is stricter. Its sweep
clears a hold by a compare-and-set on the value it read, which a new claim
has changed. The exception is an old-version charger, whose stamp takes no
row lock, beside a new-version hosted-page claim, which admits an ended hold.
While both run, the window for two payments that the lock closes is open,
with its own preconditions:

- a charger that stalls past its hold between reading the clock and
  committing its stamp;
- a hosted-page claim that holds its share lock across the hold's end;
- a second click on **Pay** after the hold has ended and before the stamp
  commits.

The upgrade notes say to stop every old copy before the first new one
starts.

## Amendment 2026-12-15, last: the stamp checks the hold and the counter only

`StampPendingConfirm` checks three things: the hold is the caller's, the hold
has not ended, and the counter is the one the key was built from. It no
longer checks that the invoice is open for payment, that its payment is
pending or failed, or that its amount due is the PaymentIntent's.
`ConfirmChargeHold` drops the same status checks. `EndUnstampedAttempt`
drops its status check, and `EndAttemptWithoutPayment` its check of the
invoice's status.

The cut rests on two rules:

- A write that changes the status or payment status of an invoice a card can
  pay clears the hold or moves the counter in the same transaction.
- Nothing changes the amount due of an invoice a card is charging but the
  write that pays it. Lines and finalize-time tax are written only on an
  operator's draft: `Service.Finalize` goes by the billing reason, which only
  the insert writes. Credit is drawn only on a usage invoice, and no card
  charge is started for one (`PaidFromCreditOnly`, in the engine's collect and
  in Collect payment). A later writer of the amount due must keep both.

So while a charger's own hold is live and the counter is unchanged, none of
the three can have changed since the charge read them.
The upgrade to this version stops every old copy first (amendment above), so
no older writer runs beside it.

`EndAttemptWithoutPayment` needs no status check for another reason: only the
stamp writes `unknown`, under a live hold on an invoice open for payment, and
the write that pays an invoice sets `succeeded`. v0.10.0 wrote `unknown` the
same way. A row an earlier release left `unknown` on a paid invoice or a
draft, if one exists, is now ended with no money moved and no email; the
reconciler used to list it again on every pass.

## Amendment 2026-12-22: the circuit breaker is removed

Charges and the reconciler's reads by PaymentIntent went through one circuit
breaker, shared by every account: after 5 unclear answers in a row within a
minute, it refused both for 30 seconds. It is gone, and nothing replaces it.
What this ADR, ADR-059 and ADR-127 say about it no longer applies.

It did not protect a billing run while Stripe hung. Its count started again
every 60 seconds, so 5 unclear answers had to fit in one minute. In a run a
hanging charge waits 30 seconds and a read up to 92, one after another, so the
count never reached 5. It could open on answers that came back fast, which
cost a run little, or on many Collect requests at once. And one account's
failing calls stopped the charges of every account.

No money rule needed it. A charge whose create got no answer frees its hold
and leaves the payment status as it was. One whose confirm got no answer
leaves the invoice `unknown` until the reconciler reads it.

The breaker no longer limits how many unconfirmed PaymentIntents an incident
can leave. Each charge leaves at most one: the charge at finalize, one for each
queued invoice in a billing run, and one for each **Collect payment**. They
take no money (Risks).

## Amendment 2026-12-22, later: one rule for every interrupted charge

**`processing` is removed.** A confirm answered with anything but success
writes nothing: the invoice already says `unknown` on that PaymentIntent. So a
crash, a timeout and a payment Stripe is still working on leave the same row,
and the unknown sweep reads them all. **Collect payment** answers `200` with
`payment_status` `unknown`.

**The queue flag follows from that.** An automatic charge that is still
`unknown` stays queued (`auto_charge_pending`), whatever stopped it. If its
PaymentIntent is canceled with no charge, the invoice goes back to `pending`
and the next run charges it again. The write that pays the invoice clears the
flag, and so does the write that records a decline or a refusal. Before, a
failed invoice could keep it: a **Collect payment** that ended with no payment
could then return the invoice to `pending`, and the automatic charge would
take the card unasked.

## Amendment 2026-12-27: why two calls, and Indian cards

**Why two calls, when Stripe's guide uses one.** Stripe's guide for charging a
saved card
([save and reuse](https://docs.stripe.com/payments/save-and-reuse)) creates
and confirms in one call, and so do most providers and open-source billing
engines. One call is enough when its answer arrives. When the answer is lost,
the invoice has no payment id to read or cancel, and Stripe's search is
delayed and is not offered to accounts in India. Hardcount would then have to
send the same request again under the same key while Stripe still keeps it,
with the card and amount saved, and to handle a payment it cannot find. With
two calls the invoice has the id before money moves, so a lost answer is
settled by reading or canceling that one payment. The cost is one more
request for each charge. One call was considered again on 2026-12-14 and not
taken. The two calls alone do not prevent a second charge: the charge hold
and the stamp do.

**Indian cards.** India requires a mandate for a charge the customer is not
present for. Without one, the payment is declined, and with one, Stripe waits
26 hours before it charges
([Stripe](https://docs.stripe.com/india-recurring-payments), read
2026-12-27). The rule follows the card, so it also covers an Indian card
charged by an account elsewhere. Hardcount asks Stripe for no mandate, so a
later automatic charge on such a card is declined, and the customer pays on
the hosted invoice page. This is from Stripe's documentation; it was not run.
Supporting mandates would also need a rule for a PaymentIntent that is
`processing` for 26 hours and cannot be canceled.

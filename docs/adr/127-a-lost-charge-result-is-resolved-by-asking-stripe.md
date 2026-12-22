# ADR-127: A lost charge result is resolved by asking Stripe before anything irreversible

**Date:** 2026-10-19
**Status:** Accepted (amended 2026-10-20; amended 2026-10-23: a written-off park keeps its hold when Stripe refuses; amended 2026-10-29: a park keeps one attempt row and its hold; amended 2026-11-10: ADR-137; amended 2026-12-07: void or a recorded payment is the exit; amended 2026-12-15: an ended hold is free, and the stale-hold sweep is gone; amended 2026-12-22: `unknown` is the one in-flight status)
**Supersedes:** [ADR-106](106-charge-intent-ledger.md) (the charge-intent
ledger, parked since 2026-07-31), and since the 2026-10-20 amendment
[ADR-108](108-parked-invoices-search-and-adopt.md) (the Stripe Search sweep). PR #1291 drafted a second record-based
design under this number; it never reached `main` and was closed for this one.
**Amends:** [ADR-105](105-charge-idempotency-key-seed.md) (one more write moves
the counter), [ADR-107](107-unknown-is-terminal-until-a-human.md) (a parked
invoice's stale hold is checked too), [ADR-112](112-dunning-exhaustion-settles-two-questions.md)
(the final action takes the hold).

## Summary

Every charge claim writes a five-minute hold on the invoice,
`auto_charge_claimed_until`, before it calls Stripe. While the hold is live,
nothing else takes the invoice, charges it, voids it or records an offline
payment. A charge confirms only a PaymentIntent it put on the invoice, as an
unknown outcome, while its hold was live
([ADR-137](137-charge-stamps-invoice-before-confirming.md)). So a charge whose
result is lost leaves the invoice naming its payment, and the unknown sweep
asks Stripe what that payment did. A hold that has ended on an invoice still
pending or failed belongs to an attempt that confirmed nothing and never
will. It is free: the next claim takes it and moves the charge counter, so
that charge sends a fresh idempotency key (amendment 2026-12-15). There is no
stale-hold sweep any more. The record below is the first design, which asked
Stripe before freeing an ended hold; its amendments say how ADR-137 replaced
it.

## Context

Issue #976. A charge's result can be lost. The process crashes after Stripe
took the money, or the caller's deadline ends during the call: dunning 15 s,
auto-charge 30 s, a Collect request whose browser went away. The invoice was
left `pending` or `failed`, exactly like one never charged. Its hold expired after
five minutes, and the next charge went out. The idempotency key only dedupes
the same initiator, card and amount within Stripe's 24 hours, so four routes
took a second payment:

- another charge kind (auto-charge, then a dunning retry or Collect: a
  different key by design);
- a changed card (the card is part of the key at Stripe);
- a key Stripe has pruned after 24 hours ("We generate a new request if a key
  is reused after the original is pruned");
- the hosted page, which has no key at all.

Only one trace survives an interrupted charge. The charge counter, the
attempt row and `payment_status` are written after the call, on the same
context, so a crash or a dead context leaves them unchanged. The hold is
written by the claim, in its own commit, before the call, and is cleared only
after a definite answer or on a path that never reached Stripe.

Stripe facts the design rests on (docs.stripe.com, fetched 2026-10-19):

- List is the read-after-write API; Search is not. "Don't use search for
  read-after-write flows… For read-after-write flows that require immediate
  data availability, use the various list APIs… These APIs aren't subject to
  the availability delays mentioned above."
- "Search isn't available to businesses in India." List has no such limit.
- List PaymentIntents takes `customer` and `created[gte]`, up to 100 a page.
- Idempotent results are saved "after endpoint execution begins… including 500
  errors".

## Decision

**The rule.** `auto_charge_claimed_until` is NULL (no charge outstanding),
in the future (its owner is working), or in the past (a charge may have been
sent and its result was not saved). Nothing takes the hold, charges, or does
anything irreversible while it is set, except its owner. Only the owner
clears its own hold, by comparing the value its claim wrote. Only the sweep
clears a stale one.

**Writers** (all lock the invoice row first):

- The three charge claims (`ClaimAutoCharge`, `ClaimChargeForDunningRetry`,
  `ClaimChargeForManualCollect`) admit only `auto_charge_claimed_until IS
  NULL` and return the value they wrote, the claim's token
  (`domain.ChargeHold`).
- `ClaimChargeHoldForFinalAction`: dunning's final action takes the hold too.
- `ReleaseChargeHold(…, token)` clears only the hold its owner wrote.
- `ClearStaleChargeHold(…, hold, seq, moveSeq)`, called only by the sweep: a
  compare-and-set on the hold and the charge counter it read.

**The charge's re-check.** Every caller passes its token to `ChargeInvoice`.
Right before sending, one SELECT confirms the hold is still the caller's with
at least two minutes left, the counter is unchanged, and the invoice is still
finalized and unpaid; otherwise nothing is sent. The Stripe call is bounded
by two minutes. So no request for an attempt can start after its hold ends
(`TestChargeHoldTiming`).

**Readers.** The hosted-page claim refuses any set hold. The dunning due-run
scans skip a run whose open invoice has a hold. Void and offline payment
refuse a stale hold as they refuse a live one; a cancel's or plan swap's
prebill void too (it rolls back and is retried). Write-off is allowed on a
stale hold. Collect answers 409 `payment_in_flight` with the same words.

**Paths that send no charge release.** The zero-due settle and the refresh
failure in the auto-charge sweep, the credit-covered settle in the dunning
retry, and Collect's credit-covered settle all release their hold. So does a
charge that sent nothing to Stripe: its re-check refused, the breaker was
open (it refuses before any request), or the credentials could not be read.
The breaker is shared by every tenant; kept, one 30-second open window held
every invoice charged in it until the sweep reached it. A 429 keeps the hold:
stripe-go resends after a network error, and a 429 to the resend can hide a
first request Stripe is still running. A release runs to completion even
after its caller's context ends (a closed tab, a shutdown).

**The sweep** (`Reconciler.sweepStaleChargeHolds`, first in `Run`, on the
billing leader). It lists invoices of any status whose hold ended at least
10 minutes ago, open invoices (finalized, pending or failed) first, then
rotating by `provider_synced_at`. It drains: page after page, each hold
checked once, until none is left. It stops early when its 5-minute budget
for the mode is spent. It also stops when three checks in a row got no
answer from Stripe (a network error or the time limit); a 5xx or a 429 is an
answer and comes back at once. Either way the rest wait for the next tick. Each check's
Stripe calls are cut at 45 seconds (stripe-go alone allows about 90 s a page
while Stripe is unreachable). For each hold, it lists the Stripe customer's PaymentIntents
created since an hour before the hold, through List, never Search, and
directly, never through the charge breaker. It keeps the ones whose
`hardcount_invoice_id` is this invoice, then:

| Found | Does |
|---|---|
| succeeded, not refunded in full | settles every one, oldest first (the first pays the invoice, each later one raises `payment.duplicate_charge`, money on a voided invoice raises `payment.received_on_voided_invoice`); clears, unless a processing one the invoice does not follow is left (next rows) |
| succeeded, refunded in full | counts it as not paid (ERROR log) |
| processing, invoice open | stamps the newest on the invoice (`processing`), so the webhook and the processing sweep take over; clears |
| processing, and the invoice is already processing or `unknown` with that same PaymentIntent | clears: the processing or unknown sweep follows it |
| processing, any other (the invoice written off, voided or paid meanwhile; a second one) | keeps the hold, stamped, until it ends: a later check settles it or flags it. Cleared, nothing would record it if its webhook were lost |
| Hardcount off-session `requires_*` not already the invoice's in-flight payment | cancels it at Stripe; keeps the hold for the next check |
| nothing else, invoice open | clears and moves the counter (a fresh key for the next charge) |
| nothing else, any other status | clears |
| no Stripe customer on file | as "nothing": no charge can have been sent |
| a read that may succeed later | keeps; stamps the row so it rotates (not an `unknown` invoice that names its PaymentIntent: see below) |
| Stripe not connected, key rejected (401) or without permission (403), customer not in the account | keeps on an open invoice (ERROR every check; write-off is the exit) and on a written-off park (2026-10-23); clears on any other closed one |

A parked invoice (an unclear answer that named no PaymentIntent) is checked
here too, with one difference for "nothing": see the 2026-10-20 amendment.

## Why this design

Ask the one party that knows, at the one place that can act on it. The hold
already had the lifecycle the problem needed: written before the call in its
own commit, cleared only on a definite answer or a path that never sent. So
the fix is a predicate change on an existing column plus one resolver, not a
new record.

"Stripe has nothing" is safe to act on, for five reasons:

- List is consistent;
- no request for the attempt can start after its hold ends;
- the sweep waits 10 more minutes;
- every Hardcount PaymentIntent carries `hardcount_invoice_id` and the invoice's
  Stripe customer;
- that customer id is set once (`customer.SetStripeCustomerID` refuses to
  overwrite a different one).

Matching by invoice id, not by attempt key, also finds a charge sent before
this deploy, and works for the hosted page's PaymentIntents.

## Alternatives considered

- **A. An attempt record (PR #1291).** Four new columns written before each
  call, a seven-exit clearing rule in the charge, a key-matching resolver and
  a park after 24 hours of failed reads. Same guarantee for charges and
  dunning, about three times the code and three migrations, and it cannot
  find a PaymentIntent created before its new metadata existed. Rejected:
  the hold already carries the fact the record would store.
- **B. Check Stripe inline in each caller** (the design's first version):
  Collect, the hosted page, void and dunning each run the check when their
  claim meets a stale hold. Resolves in about 15 minutes instead of 70, but
  puts Stripe calls in request paths, wires the invoice service to the
  payment check across domains, and gives every caller a "credits after the
  check" rule. Rejected for one resolver.
- **C. Search by `hardcount_invoice_id`** (ADR-108's API). Not offered in India,
  and eventually consistent, so an empty answer proves nothing. Rejected.
- **D. Keep "an expired hold is free".** That is #976.

## Consequences

### Positive

- None of the four routes takes a second payment after a crash, a timeout, a
  429 or a lost webhook. Dunning's final action never cancels a customer whose
  lost charge succeeded, and void and offline payment never act on one.
- A lost webhook self-heals within about an hour without a PaymentIntent id.
- No Stripe call is added to a normal charge, only one SELECT; one list call
  per stale hold.

### Risks / open items (residuals)

- **R1.** A definite decline whose save fails still releases the hold, so
  nobody collects. No money is taken; same as before. Tracked separately.
- **R2.** Credit notes, operator and automatic, are not held by a stale hold.
  A payment found later is flagged (`payment.duplicate_charge` or
  `payment.amount_mismatch`), not silent.
- **R3.** A cancel or plan-swap void of an unused prebill is refused while
  that prebill holds a lost charge's hold (R6; was 5 minutes). The cancel or
  swap rolls back, and the retry depends on who asked:
  - an operator's cancel or swap answers 409 and is retried by hand;
  - the scheduled-cancel scan retries on its next tick;
  - dunning's final cancel is re-attempted 24 hours later (its failed-action
    retry), not after the hour.

  Dunning's own invoice is never the one refused. The final action does not
  run while that invoice's hold is set, and it runs the cancel as that hold's
  owner.
- **R4.** A charger frozen after its re-check (a VM pause) can still send
  late; a later success is flagged as a duplicate.
- **R5.** During a mixed-version rolling deploy, old replicas treat an expired
  hold as free until the rollout ends.
- **R6.** The wait. A hold is checked on the first billing tick that starts
  at least 10 minutes after it ends. With the hourly tick that is within about
  75 minutes of the claim. Add the run time of a tick already under way when
  the hold ends, since the sweep runs at the start of a tick. It takes longer
  only when Stripe cannot be read, or when more stale holds are queued than
  one run's 5-minute budget covers (open invoices go first). Meanwhile the dashboard shows
  Pending or Failed, and refusals say the charge is being confirmed with
  Stripe, "within about an hour".
- **R7.** One list call per hold left by `processing`, unknown or a 429. Old
  leftover holds (every expired hold, in any status, at deploy) drain through
  the budgeted runs after deploy, open invoices first.
- **R8.** A lost success from before the deploy, already re-claimed under the
  old rules, leaves no trace. A hold still set at deploy is found.
- **R9.** An invoice whose Stripe customer was deleted, or whose tenant
  disconnected Stripe, can only be written off while its hold is set; an ERROR
  is logged every check until then.
- The sweep's scan has no index on `auto_charge_claimed_until` (no
  migration); it runs once per page of 50 per mode per tick. Add a partial
  index if it shows up in query timings.
- A kept hold is stamped (`provider_synced_at`) and checked again after 30
  minutes (`staleHoldRecheckAfter`), not the hour ADR-108's search waits, so a
  stamp taken during one hourly tick does not hide the row from the next. The
  stamp means "Hardcount last asked Stripe", whether or not Stripe answered. An
  `unknown` invoice that names its PaymentIntent is never stamped by this
  sweep: the column is the unknown sweep's rotation key, and that sweep stamps
  it. A parked invoice is stamped here since the 2026-10-20 amendment (it
  was not while the Search sweep used the column as its cool-off).
- Not in this ADR: unclear answers with no PaymentIntent id still park when
  the caller's context is alive (follow-up B, ADR-107). A recorded off-session
  `requires_*` PaymentIntent still never ends (follow-up C; closed
  2026-10-29 for Hardcount's own charges, which set
  `error_on_requires_action`: see ADR-107's amendment).

## References

- [ADR-105](105-charge-idempotency-key-seed.md), [ADR-106](106-charge-intent-ledger.md),
  [ADR-107](107-unknown-is-terminal-until-a-human.md), [ADR-108](108-parked-invoices-search-and-adopt.md),
  [ADR-112](112-dunning-exhaustion-settles-two-questions.md); #975 (the hold
  refuses void, write-off and offline payment), #1264, #1284.
- Code: `internal/domain/charge_hold.go`, `internal/invoice/postgres.go`
  (claims, `ConfirmChargeHold`, `ListStaleChargeHolds`, `ClearStaleChargeHold`),
  `internal/payment/reconciler_stale_hold.go`, `internal/payment/stripe.go`
  (`chargeInvoice`).
- Tests: `internal/payment/stale_hold_integration_test.go` (real Postgres, a
  fault-injecting Stripe fake), `internal/dunning/stale_hold_integration_test.go`,
  `internal/billing/dunning_cancel_voids_prebill_integration_test.go`,
  `internal/invoice/stale_hold_store_integration_test.go`,
  `internal/payment/stripe_client_list_test.go`,
  `internal/payment/charge_nothing_sent_test.go`.
- Stripe: [Search, data freshness](https://docs.stripe.com/search#data-freshness),
  [List PaymentIntents](https://docs.stripe.com/api/payment_intents/list),
  [Idempotent requests](https://docs.stripe.com/api/idempotent_requests).

## Amendment 2026-10-20 — parked invoices are finished by this sweep; Stripe Search is gone (REC-5)

Decided by Sagar on 2026-10-19: move parked invoices onto List ("do the list
api changes everywhere then if this is the robust choice"), wait by cause
(below), and the banner copy.

**Why.** Two facts, both from Stripe or the code:

- Stripe's Search page: "Don't use search for read-after-write flows… the
  data won't be immediately available to search." And: "Propagation of new
  or updated data could be delayed during an outage." An outage is what
  parks an invoice, so the ADR-108 sweep searched at the worst time, and an
  empty answer proved nothing.
- A park whose request never reached Stripe had no exit except a write-off
  and a new invoice made by hand.

A parked invoice already keeps its claim's hold (unclear outcomes never
release it), so this sweep already listed it. It now finishes it.

**What the sweep does with a parked invoice:**

| Found for this invoice | Open park (`finalized`) | Written-off park (`uncollectible`) |
|---|---|---|
| succeeded, not refunded in full | settles, oldest first; clears (as before) | same (`uncollectible` → paid) |
| processing | puts the newest on the invoice (`processing`, its id, the counter moves); clears. The webhook and the processing sweep follow it | keeps the hold until it ends (as before) |
| Hardcount off-session `requires_*` | cancels it at Stripe; keeps the hold (as before) | same |
| nothing, or only failed, canceled or refunded in full, less than 24 hours after the hold | keeps the hold, stamps the row (`waiting`) | same |
| the same, 24 hours or more after the hold | `UnparkAfterNoPayment` (`released`) | same; nothing charges a written-off invoice (ADR-113), so this only ends the park |
| no Stripe customer on file | as "nothing" | same |
| a read refused for good | keeps; ERROR every check; write-off is the exit (R9) | keeps; ERROR every check (changed 2026-10-23, below) |

`UnparkAfterNoPayment` is one compare-and-set on the hold, the counter and
the parked shape. It sets `payment_status` back to `failed` when the parked
attempt's row says a dunning retry made it. The run then retries at once: the
parked attempt was never counted. Otherwise (auto-charge, Collect, or no
attempt row) it sets `pending`. It clears `last_payment_error` (Stripe's 500
message, which the failure banner would print as the bank's words) and the
hold, and moves the counter, so the next charge sends a new idempotency key.
In the same transaction the parked attempt's row becomes `failed`, with the
reason "Stripe showed no payment for this attempt 24 hours later." The
Activity card prints the reason as the problem, so the saved answer is not
kept. For a timed-out call it is Go's error; for a 500 or a 409 it is
Stripe's words about the request. Collect on a `failed` invoice comes back
`pending`; the status shown differs, who may charge does not.

**Why 24 hours for "nothing".** Every park answer is one where Stripe got the
request or may have: a 500, a 409, a network error, a timed-out call. Stripe's
[advanced error handling](https://docs.stripe.com/error-low-level) page,
fetched 2026-10-19:

- "Treat the outcome of a request that returns `500` as indeterminate."
- "During incident recovery, Stripe attempts to reconcile failed operations
  and send webhook events for any objects created during reconciliation."
- "Limit retries of an unresolved operation to the first 24 hours after the
  original request, using the same key and parameters. If the outcome is
  still unknown after that window, don't retry with either the old key or a
  new one. Retrieve the relevant object, inspect the request in the Dashboard
  and use webhook events to reconcile the outcome. If you can't establish
  what happened, contact Stripe support before repeating the operation."

Hardcount retrieves: it lists the customer's payments every tick. When
the list still shows none for the invoice 24 hours after the hold, Hardcount
charges again under a new key, without contacting Stripe support. That last
step is a deliberate departure from Stripe's text, decided by Sagar; R10 is
its price. A payment the list shows is acted on at the first check. The gate
is `domain.ParkedNothingWait`, read on the database clock the hold was
written with (`ListStaleChargeHolds`). A test-clock park waits 24 real hours.

**By cause.** The callers' deadlines are dunning 15 s, auto-charge 30 s, and
**Collect payment** 30 s (the `/v1` routes' request timeout). One that ends
the Stripe call is a timed-out call: Stripe was slow, which is what an
incident looks like. `chargeInvoice` saves every unclear answer, its attempt
row and its park, on a context detached from the caller, unless the caller
was cancelled. So a timed-out call gets the 24 hours. So does a 500 that
arrives just before the deadline, when the deadline passes while it is
saved. A cancellation (a shutdown, a lost lease, a closed **Collect
payment** tab) or a crash is Hardcount interrupting itself, so nothing is saved.
Its stale hold is checked about 75 minutes after the claim, as before.

**Why the next charge does not reuse the parked attempt's key.** Stripe
removes keys "after they're at least 24 hours old. We generate a new request
if a key is reused after the original is pruned", so the protection ends when
the wait does. Before that, "Retries with the same key return the saved
response, including `500` errors", so the invoice would park again. And a
changed card, amount or charge kind is a 409.

**The stamp.** `MarkStaleHoldChecked` stamps a parked invoice, so a park
rotates instead of heading the list every tick.

**Deleted.** The ADR-108 sweep and everything only it used: `sweepParked`,
`SearchPaymentIntentsByInvoiceID` (the one call to Stripe Search),
`ListParkedSearchable`, `AdoptPaymentIntentIfParked`, `CountParkedInvoices`,
the latch for accounts without Search, and the metric
`hardcount_parked_search_errors_total`.

**Upgrade.** Parks made by v0.8.x keep their claim's hold, so the sweep
finishes them at the first tick after the upgrade. A payment found is
recorded. An open park older than 24 hours with none is charged again.
Before upgrading, write off any parked invoice the customer paid another
way. Migration `00186_hold_parked_invoices` is for one install only: one
that ran `main` between this ADR (#1299, 2026-10-19) and this amendment. No
release has #1299 without it. That code cleared a park's hold at its first
check when Stripe showed nothing, and left the park to the Search sweep, so
with the Search sweep gone nothing would look at it again. The migration
gives each such park a hold at its newest parked attempt's `created_at`
(written by the database after Stripe answered), or 2026-01-01 when that row
was lost. Where no park lacks a hold it changes nothing.

**Product copy.** The `payment.unidentifiable` notice is a Warning: "Stripe
didn't confirm this charge and may still complete it. Hardcount checks Stripe
every hour and records the payment if it appears. If none appears within 24
hours, the invoice is charged again as usual." Write-off stays as a secondary
action, for a customer who paid another way.

**Monitoring.** `hardcount_parked_invoices` counts only the parks the sweep has
not ended on schedule. Those are parks still parked 26 hours after the hold,
or with no hold. The 26 hours are the 24, the hourly tick that ends the
park, and an hour for a late tick. A count of every park would stay above 0 for as long as parks kept
arriving. So during a Stripe incident an alert on it, with any `for`, would
page on parks that were on schedule. Alert on `disposition="open"` above 0.
Such a park is one Stripe cannot be asked about (R9, R17), one Stripe could
not be read about for a day, or one with no hold (R13).

**Residuals.**

- **R10.** Stripe creates the original payment more than 24 hours after the
  attempt. Only its webhook records it: a later hold lists from its own hour.
  If the invoice was charged again by then, the second payment raises
  `payment.duplicate_charge` (ADR-068). Trigger to revisit: the first
  duplicate traced to a Stripe incident.
- **R11.** A park made before #1299 whose customer's Stripe id changed (it was
  overwritten freely then): List on the current customer misses a payment on
  the old one. It needs that payment to have succeeded and its webhook to be
  lost too. Parks made after #1299 are not exposed.
- **R12.** A lost decline webhook on a parked attempt: a decline counts as no
  payment, so the charge 24 hours later declines again and records it. For a
  hard decline that is one more attempt on a refused card (#966).
- **R13.** A mixed-version rolling deploy: an old replica leading the tick
  after the migration can still clear a new park's hold. That park stays
  parked until a webhook or a write-off; the gauge counts it at once, since
  it has no hold.
- **R14.** A network error before the request left: nothing reached Stripe,
  but Hardcount cannot tell that from a 500, so it waits 24 hours. Follow-up B
  below shortens it. Trigger: the first partner invoice that waits a day on a
  park from a network error.
- **R15.** A cancellation while Stripe is slow (a shutdown, a closed tab
  during an incident) is a lost result, checked about 75 minutes after the
  claim, though Stripe may still create the payment. After a crash the cause
  cannot be known.
- **R16.** Two parks on one invoice, when Stripe answers 500 to creates for
  more than a day. A late decline of the first park's payment can record the
  second park as failed: Hardcount cannot tell two unnamed attempts apart. The
  sweep then clears that hold at about 75 minutes, without the 24 hours.
- **R17.** A customer deleted in Stripe: the list is refused, so the park
  stays, with an ERROR every check, until someone writes it off. Not checked
  against Stripe yet: what List returns for a deleted customer's id. If it
  returns an empty list, the park ends as "nothing" after 24 hours, and the
  charge after it fails on the deleted customer.
- **R18.** A 429 on stripe-go's resend. stripe-go resends a request after a
  network error, and a 429 to the resend can hide a first request Stripe is
  still running. The charge treats a 429 as transient: it saves nothing and
  keeps the hold. So the stale-hold sweep decides about 75 minutes after the
  claim, without the 24 hours, though Stripe may still complete that first
  request. Trigger to revisit: a duplicate payment traced to a 429 on a
  charge.

**Not in this amendment:** follow-up B (an unclear answer with no PaymentIntent
id saves nothing and becomes a lost result) and follow-up C, as above.

## Amendment 2026-10-23: a written-off park keeps its hold when Stripe refuses

When Stripe refuses the check for good (not connected, key rejected,
customer missing), the sweep keeps a written-off park's hold, stamped, with
an ERROR every check, as it does an open park's. It used to clear it: the
invoice stayed parked with no hold, and nothing looked at it again, even
once Stripe could be asked. Since the
[ADR-050 amendment](050-unpaid-source-proration-policy.md#amendment-2026-10-23-a-written-off-invoice-is-unpaid)
a relief credit note on a parked written-off invoice waits for the park to
end, so it would have waited for good. The kept hold refuses nothing new: a
parked invoice already refuses void and offline payment, and nothing
charges a written-off one (ADR-113). Once Stripe answers, the table above
applies. Test: `TestParked_WrittenOff_StripeRefusedForGood_KeptUntilStripeAnswers`.

## Amendment 2026-10-29: a park keeps one attempt row and its hold

Three findings from the adversarial panel on the parked-charge resend design
(a planned follow-up that resends a parked charge under its own key inside
Stripe's 24 hours). Each stands on its own, and the resend needs all three
in place on every replica first.

**One row per attempt.** A park's attempt row names no PaymentIntent. When
the park ended with a payment (its webhook, or this sweep's settle or adopt),
the write that recorded it upserted a row keyed on the PaymentIntent, so the
parked row stayed `unknown` beside it. The paid invoice's Activity card then
said "Payment result unknown" under "Invoice paid", and a declined one said
it beside the decline. Now every transition that ends a park (the paid flip,
a failure report that moves the invoice, a stamp that names a
PaymentIntent) first gives the newest parked row that PaymentIntent, in the
same transaction, under the invoice row lock, and the upsert then updates
that row. Its reason is cleared: it was Stripe's words about the request,
not about the payment.

- Only while no row names the PaymentIntent. A report can insert one before
  the park ends (its decline arrived while the invoice still waited on an
  older payment); linking then would break the unique index on
  `(tenant_id, stripe_payment_intent_id)` and roll the settle back on every
  retry. That row stays the payment's record, and the parked row stays
  `unknown`: a residual on the Activity card, not on the money.
- Which attempt the payment belongs to is not certain, since the park named
  none. It is the parked attempt's in every case but two unnamed attempts on
  one invoice (R16).

**Write-off waits for a live hold on a park.** `PaymentBlocksActionHeld`
ignored the hold on any `unknown` invoice, so a parked invoice could be
written off while a charge request for it might still reach Stripe. Today
that is only the park's first five minutes, while the charge that parked it
still holds the hold; the resend will take a live hold of its own. A
written-off invoice charged by a request already sent is the double payment
the "customer paid another way" exit exists to prevent. A parked invoice now
refuses write-off while its hold is live, with the same words as every other
held action; with a stale hold, the park's normal waiting state, write-off
stays allowed (ADR-107's exit).

**A park keeps its hold until it ends.** The sweep finds parks only by their
hold, so a parked invoice with no hold refuses every claim and is never
looked at again. `ReleaseChargeHold` and `ClearStaleChargeHold` now refuse
to clear a parked invoice's hold (`holdKeptWhileParkedSQL`); only
`UnparkAfterNoPayment` clears it, in the statement that ends the park. No
caller cleared a park's hold before; the rule makes that a store invariant
rather than a property of today's callers.

Tests: `TestParked_EndsWithAPayment_TheParkedAttemptRecordsIt`,
`TestParked_PaymentAlreadyHasARow_ParkStillEnds`,
`TestParkEnded_ActivityShowsNoUnknownRow`,
`TestChargeHold_ParkedInvoice_WriteOffWaitsForALiveHold`,
`TestParkedHold_NeverClearedWhileParked`, and the parked rows of
`TestPaymentBlocksActionHeld_Matrix`. Each guard was removed in turn and its
test went red.

## Amendment 2026-11-10

The stale-hold sweep no longer calls Stripe. A charge puts its PaymentIntent
on the invoice before confirming it, and the unknown sweep reads that
PaymentIntent by id ([ADR-137](137-charge-stamps-invoice-before-confirming.md)).
There is no customer-list check and no 24-hour park, so R10 is gone. The
stale-hold sweep only clears: a hold that ended on an invoice still pending
or failed belongs to a charge that never stamped, so never confirmed.

The charge hold, its TTL and the 10-minute wait before the sweep are
unchanged.

What above no longer describes the code: every section on the customer-list
read, on a parked invoice and its 24-hour wait, on a written-off park keeping
its hold while Stripe refuses the check, and on which contexts may save an
unclear outcome. Their tests were deleted with the code:
`TestParked_EndsWithAPayment_TheParkedAttemptRecordsIt`,
`TestParked_PaymentAlreadyHasARow_ParkStillEnds`,
`TestParked_WrittenOff_StripeRefusedForGood_KeptUntilStripeAnswers`,
`TestParkedHold_NeverClearedWhileParked`. The parked rows of
`TestPaymentBlocksActionHeld_Matrix` remain, for a park an earlier version
left. ADR-137 lists the tests of the design that replaced them.

## Amendment 2026-12-07: the write-off is no longer the exit

Where this record names the write-off as the exit of an `unknown` invoice
Stripe cannot answer for, a void or a recorded payment is now the exit, on
the same terms: once the charge hold has ended. See ADR-137, amendment
2026-12-07.

## Amendment 2026-12-15: an ended hold is free

A hold that has ended is free. Since ADR-137, the harm this record prevents is
prevented by the stamp, not by keeping an ended hold: a charge confirms only a
PaymentIntent it stamped on the invoice while its hold was live. The
stale-hold sweep already acted on that fact without asking Stripe, 10 minutes
to an hour after a hold ended. The decision now sits in the claims and in the
checks of void and offline payment.

**What changes.**

- `ChargeHoldFreeSQL` admits no hold, or one that has ended on the database
  clock: `(auto_charge_claimed_until IS NULL OR auto_charge_claimed_until <= now())`.
  Auto-charge, **Collect payment** and the abandoned top-up list use it.
- A claim that takes an ended hold moves `charge_attempt_seq` in the same
  UPDATE ([ADR-105](105-charge-idempotency-key-seed.md), amendment
  2026-12-15). Both callers read the invoice again after their claim, so
  their key uses the moved counter.
- Void, offline payment and the abandoned top-up withdrawal refuse a live
  hold, whatever the payment status; an ended hold no longer refuses them. The
  hosted page refuses while a hold is live. The attention notice's Retry offer
  reads live holds only.
- A void clears the hold in its own UPDATE. Its refusals run on the locked row
  before that write. With it, no ended hold stays on a closed invoice: the
  write that pays an invoice and the void each clear any hold.
- Gone: the stale-hold sweep, `ListStaleChargeHolds`, `MarkStaleHoldChecked`,
  the `ChargeHoldStale` state, `StaleChargeHoldWait` and the metric
  `hardcount_stale_charge_hold_resolutions_total`. `ClearStaleChargeHold`'s
  statement is now `EndUnstampedAttempt`'s.

**Why #976's harm stays prevented.** A claim takes an ended hold only under
the invoice row lock, on an invoice its condition admits: open for payment,
`pending` (or `failed` for Collect), not `unknown` or `processing`, and no
live hosted page. The attempt that held it then did one of three things:

- **It stamped before its hold ended.** The invoice says `unknown` on its
  PaymentIntent, or what that payment's answer made it: `processing` and
  `paid` refuse every claim. A `failed` written by that payment's decline came
  from the settle, which cleared that attempt's hold in the same write, so the
  hold the claim meets is not that attempt's.
- **It never stamped.** It never can: the stamp needs the hold to be its own
  value and not ended, and the claim writes a new value. So it never confirms,
  and its PaymentIntent, if Stripe made one, takes no money.
- **Stripe refused its confirm request itself** (an invalid request, not a
  decline). The charge writes `failed` with no PaymentIntent, which leaves the
  hold, cancels the PaymentIntent, then releases the hold in a separate write.
  If that release fails, a claim meets this attempt's ended hold. Taking it is
  safe: Stripe refused that confirm, and the attempt's counter is spent, so its
  PaymentIntent can never be stamped again.

So a claim never charges an invoice whose earlier attempt may have taken
money, on any of #976's four routes. Another charge kind and a changed card
go through the claims. A pruned key does not matter: the counter moves
whenever an ended hold is taken. The hosted page refuses `unknown` and
`processing`, and the stamp's row lock covers it (below).

A charger paused mid-charge (R4) is unchanged. Paused before its stamp, it
finds the stamp refused once the hold has ended. Paused after its stamp, it
left the invoice `unknown`, which no claim admits.

**The stamp locks the row first.** The hosted page's claim (`ClaimOpen`)
reads the hold under a share lock and writes nothing to the invoice row, so
a stamp waiting behind it is not made to re-read its condition. Without
more, a stamp that read the clock before the hold ended could commit after a
second hosted claim had seen the hold ended and opened the page: two payments
(safety review F1, theoretical). So `StampPendingConfirm` takes
`FOR NO KEY UPDATE` on the row before its compare-and-set, and reads the
clock only once it holds the lock:

- A hosted claim that saw the hold ended took its share lock first, so that
  claim has committed before the stamp reads the clock. The stamp's clock is then past the
  hold's end too, and the stamp refuses.
- A hosted claim that comes after the stamp has the lock waits for it. Under
  READ COMMITTED, a locking `SELECT` that waited for an updater reads the row
  that updater committed (PostgreSQL manual, 13.2.1): `unknown`, which it
  refuses.

`TestStampAndHostedClaim_NeverBoth` pins it. Without the lock it fails: the
stamp applies and the page opens.

**One assumption.** Every other writer the stamp races changes the hold, the
status, the amount or the counter, and the stamp's compare-and-set refuses
whatever the clocks say. `ClaimOpen` writes none of them, so it alone relies
on the database host's clock not stepping back between its `now()` and the
stamp's `clock_timestamp()`. A backward step between those two reads would
reopen F1. The sweep's 10-minute wait used to absorb one.

**What a person sees.** A charge that stopped between its claim and its
stamp holds the invoice for at most five minutes, instead of 15 to about 75:
**Collect payment**, void, offline payment and the hosted page work again
once the hold has ended, and auto-charge on its next run after that.

**Old rows.** Every hold in a v0.14.0 database was written under ADR-137's
stamp rule, so an ended hold there is free for the same reason. A hold
v0.14.0 left set on an invoice it closed in the hour or so before the
upgrade can stay set; nothing reads it.

What above no longer describes the code: every section on a stale hold, on
the sweep that clears it and on its timing (R6), and the amendment of
2026-11-10's "the charge hold, its TTL and the 10-minute wait before the
sweep are unchanged". The sweep's tests went with it. Its cases that still
hold are claim tests now: `payment/interrupted_charge_integration_test.go`.

## Amendment 2026-12-22: `unknown` is the one in-flight status

`processing` is removed (ADR-049's amendment of the same day). Where a table or
a paragraph above puts a processing payment on the invoice as `processing`, or
hands it to the processing sweep, read `unknown` and the unknown sweep.

# ADR-118: Cancel and plan-swap relief is written in the change's transaction

**Date:** 2026-10-12
**Status:** Deprecated (2026-11-29: a cancel writes no relief, so nothing
below is in the code; see the
[amendment](#amendment-2026-11-29-a-cancel-writes-no-relief)). Accepted
2026-10-12. Amendments:
- 2026-10-19: after a cancel commits, the relief is issued before the final
  invoice is collected, so the relief reduces the final invoice
  ([amendment](#amendment-2026-10-19-the-relief-is-issued-before-the-final-invoice-is-collected)).
- 2026-10-22: one crediting rule for every change that gives prepaid time
  back, newest charging invoice first
  ([amendment](#amendment-2026-10-22-one-crediting-rule-the-invoice-that-charged-it-newest-first)).
- 2026-11-05: a relief void's `invoice.voided` commits with the cancel or
  plan swap
  ([amendment](#amendment-2026-11-05-the-void-event-commits-with-the-change)).
- 2026-11-09: in the cancel's transaction, the relief is written before the
  final invoice is numbered
  ([amendment](#amendment-2026-11-09-the-relief-is-written-before-the-final-invoice-is-numbered)).
- 2026-11-29: the plan swap is removed, so the cancel is the only change
  that writes relief
  ([amendment](#amendment-2026-11-29-only-a-cancel-writes-relief)).

## Summary

**Not in force since 2026-11-29:** a cancel keeps a fee billed in advance,
paid or not, and changes no invoice that already exists. It is kept as the
record of what was decided.

A mid-period cancel or immediate cross-interval plan swap owes the customer
relief for the unused, prepaid part of the period. Hardcount now writes all of it
in the same transaction as the cancel or swap. There are three kinds:
- a credit note that credits the customer's balance, for a paid invoice;
- a credit note that reduces the amount due, for an unpaid invoice that was
  partly used;
- a void, for an unpaid invoice whose period was not used at all.

If any part fails, the cancel or swap rolls back and is retried. The
post-commit fallback paths that could lose relief silently are deleted.

After the commit, the relief's credit notes are issued before the cancel's
final invoice is collected, so the relief reduces that invoice (amended
2026-10-19).

## Context

ADR-057 made the relief atomic only when every invoice funding the period was
paid. If any funding invoice was unpaid, for example a mid-period upgrade
invoice not yet paid, the whole relief ran after the cancel or swap had
committed. That ran through `BillOnCancel` and `BillOnPlanSwapImmediate`.

A failure there was logged at ERROR and the change stood. That left:
- a canceled subscription whose unpaid, unused invoice was still due;
- a paid share never credited to the balance.

There was no retry and no reconciler. Re-calling Cancel on a canceled
subscription returns early. A crash between the commit and the post-commit
step lost the relief without even the log line.

The same gap existed on two plan-swap paths:
- the non-atomic cross-interval swap refunded first and swapped after;
- the atomic swap's post-commit fallback.

It was found by the fail-closed sweep of 2026-10-11, whose rule is: an error
fails, it is never replaced by a default.

## Decision

`createUnusedDraftsTx` (now `reliefTx` in `internal/billing/engine.go`) writes
one relief per funding share on the caller's transaction:

- **Paid share:** `CreateAdjustmentDraftTx` writes an issue_pending credit
  note. As before, issuing it credits the customer's balance.
- **Unpaid share, partly used, or with a charge in flight:**
  `CreateAdjustmentDraftTx` writes a credit note. Issuing it reduces
  amount_due. For an in-flight charge, Issue defers until the charge settles
  (ADR-059).
- **Unpaid share, fully unused, nothing paid, no charge in flight:**
  `invoice.Service.VoidUnchangedTx` voids the invoice in place. The applied
  customer credits are handed back and a funded commit grant is retired, both
  in the same transaction (unchanged void behavior).
  - The void refuses with `invoice_changed` if the invoice differs from the
    engine's snapshot. The compared fields are status, payment status,
    amount due, amount paid and total.
  - A refusal rolls the change back, and the retry decides again.

Any error rolls the cancel or swap back. That covers a funding-lookup failure,
an allocation failure, a draft or a void.

One case is not an error: an all-paid funding set with less room left than
the unused part. Amended 2026-10-20: the allocator places what fits and logs
the residual at ERROR, and the change proceeds. (Amended again 2026-10-22: the
residual is recorded on the change as `uncredited_cents`, not logged.) Before, it returned
`errHeadroomExhausted` and the change proceeded with no relief at all. A set
already fully credited still gets none (ADR-061, decision 2026-10-20).

The result is a `domain.Relief` (draft ids, voided invoices, and the balance
credit for the timeline). After commit, `FinishRelief` issues the drafts and
runs each void's tax reversal and `invoice.voided` webhook. Every one of those
legs is already recovered by its own sweep:
- `RetryPendingClawbackIssue` for drafts;
- `RetryPendingTaxReversal` for void tax.

So a crash before `FinishRelief` loses nothing.

Deleted:
- `Engine.BillOnCancel`;
- `Engine.BillOnPlanSwapImmediate`;
- `settleUnusedAcrossFunding`;
- `relieveUnpaidPrebill` (reduced to the pure `unpaidRelief` sizing helper,
  itself deleted by the amendment of 2026-10-22);
- `IssueCancelDrafts` and `IssueSwapDrafts` (replaced by `FinishRelief`);
- the non-atomic `applyCrossIntervalPlanSwap`. `UpdateItem` now refuses an
  immediate cross-interval swap with `swap_requires_atomic_path`; the handler
  runs it through `UpdateItemTx`.

### Edge cases settled in review

- **Draft funding invoice.** With `pause_collection` set to keep_as_draft, a
  cycle invoice stays a draft. A partly used draft still gets its relief
  credit note, and Issue holds that note until the invoice is finalized, as it
  does for an in-flight charge. If the draft is voided instead, the note is
  voided too. Only this automated note may target a draft; an operator credit
  note still needs an issued invoice.
  - A draft whose tax is not yet calculated has no final total to size the
    relief against. The change is refused with `funding_invoice_tax_pending`,
    and the tax retry clears that state.
- **Fully unused is a time fact.** An unpaid invoice is voided when the change
  lands on its period start's day (zero used days) and nothing was paid. It is
  taken out of the allocation before the rest is shared out. The old amount
  test (`relief >= amount_due`) let the credits applied to that invoice spill
  onto a paid invoice as balance credit, while the void also handed them back,
  so the customer got them twice.
- **Scheduled cancels** treat only the fire's own race outcomes as benign
  (`scheduled_cancel_superseded`). A relief refusal is surfaced, so the scan
  retries it; before, it was skipped as a race at INFO level.
- **Credit-note Issue** picks its branch from a read taken before its
  transaction. The amount-due reduction now applies only to a finalized,
  unpaid invoice, and otherwise refuses with `invoice_not_open_receivable`.
  So a payment landing in between sends the note back to the reconciler,
  which re-applies it against the paid invoice as a balance credit.

## Why this design

The principle: a money effect that must happen because of a state change is
written in that change's transaction. A reconciler is used only for the
external legs that cannot be.

The relief has no external leg that must run before commit. The void's tax
reversal and the credit notes' Stripe legs already run after commit, with
sweeps behind them. So nothing stopped the whole relief from being in-tx
except history: ADR-057 did the dominant all-paid case first.

The snapshot check on the void exists because the engine decides "void"
from a read taken before the transaction. A payment that lands in between
must not be annulled. Refusing and retrying is simpler than deciding again
inside the lock, and the retry reads fresh data.

## Alternatives considered

- **A. A durable "relief owed" row plus a sweep.**
  - What: record the owed relief in the change's transaction and let a new
    sweep issue it.
  - Why rejected: it adds a table and a reconciler, when the credit-note
    drafts and the void already are durable records with sweeps behind them.
- **B. Always a full-amount credit note instead of a void.**
  - What: one shape for every unpaid share, so no in-transaction void is
    needed.
  - Why rejected: a credit note cannot hand back customer credits applied to
    the invoice, or retire a funded commit grant. The invoice would also end
    finalized at $0 instead of voided. *(Amended 2026-10-12, ADR-061: a
    credit note now returns applied credits it displaces at issue. The other
    two reasons stand.)*
- **C. Keep the post-commit path but return its error.**
  - Why rejected: the cancel already happened, so the error misreports it,
    and a retry hits "already canceled" without restoring the relief.

## Consequences

### Positive
- No cancel or swap can commit without its relief. The silent-loss sites are
  gone (the sweep's sites a–d).
- One relief path instead of two, about 400 fewer lines of production code.

### Risks / open items
- A cancel or immediate swap now fails on a transient error it used to
  survive: a funding lookup, a `CreditedCents` read, a credit-note cap race,
  or a void refusal.
  - Dunning and the scheduled-cancel scan retry on their own.
  - An operator or API caller sees a 5xx (409 for `invoice_changed`) and
    retries.
- Dunning's terminal cancel can now void the invoice in the cancel's
  transaction. Its following write-off then fails once on the voided
  invoice, and the run resolves on the next attempt. This already happened
  on the old post-commit void; a follow-up can re-read the invoice after the
  cancel.
- Site e (the clawback credit note on the handler's no-transaction path) is
  unreachable in production and is retired in a follow-up PR, along with
  `CreateAndIssueAdjustment`.
- `reverseInvoiceTax` subtracts `CreditedCents`, which counts draft credit
  notes. A void that lands while a relief draft on the same invoice is still
  pending can under-reverse. This is pre-existing and fixed separately.

## References

- ADR-031 (cancel proration credit)
- ADR-050 (unpaid prebill relief)
- ADR-056 (atomic coordinator transactions)
- ADR-057 (atomic cancel credit, all-paid case)
- ADR-059 (in-flight charge guard)
- ADR-061 (credit-note Issue atomicity)
- Code: `internal/billing/engine.go` (`reliefTx`, `FinishRelief`),
  `internal/domain/unused_credit.go` (`AllocateUnusedCredit`),
  `internal/invoice/service.go` (`VoidUnchangedTx`, `AfterVoid`),
  `internal/domain/relief.go`

## Amendment 2026-10-19: the relief is issued before the final invoice is collected

**Decision.** The relief reduces the final invoice of a cancel. This is the
rule of [ADR-088](088-credit-balance-applies-to-all-invoices.md): the credit
balance applies to every invoice when it is finalized, the final invoice of
a cancel included. The owner, Sagar, decided it on #1272 on 2026-10-18. A
card on file and no card must end with the same amounts.

**What was wrong.** After the cancel committed, `Cancel` and
`FireDueScheduledCancel` ran `FinalizeOnCreateInvoice` first and
`FinishRelief` second. Collecting the final invoice applies the customer's
balance and charges the card in one call (`processAutoCharge`). The relief's
credit notes were not issued yet, so a paid share's credit was not on the
balance yet:

- With a card on file, the card was charged the whole final invoice. The
  relief then landed on the balance of a customer with no subscription.
  Getting it back took a manual refund.
- With no card, the email asking for a card, and the no-payment dunning
  run, were for the whole amount. The auto-charge sweep applied the relief
  on a later tick.

The cross-interval swap (`FinalizeCrossIntervalSwap`) already ran the relief
first. The cancel order came from a code comment of 2026-05-18 ("so the
credit grant doesn't pre-apply against this invoice"). That comment is older
than ADR-088, and no later ADR decided the order again.

**What changed** (#1286). All three callers run their post-commit legs
through one helper, `Service.finishReliefThenCollect` in
`internal/subscription/service.go`. It runs `FinishRelief`, then
`FinalizeOnCreateInvoice`. The writes inside the transaction, and their
order, are unchanged. Neither of those writes applies credits.

The helper runs both legs on a context the caller cannot cancel, as
collection already did. The caller's context can end right after the commit:
an API request's timeout or a client disconnect, a billing run stopping on
shutdown or a lost lease, a dunning tick stopping. Before, the relief's
`Issue` then failed on its first database call while collection still ran,
so the card was charged the whole final invoice.

What the relief now does to the final invoice, by share:

- **Paid share.** Its credit note credits the balance, and collection
  applies that credit to the final invoice. The card is charged only the
  rest. A relief larger than the final invoice pays it with no charge, and
  the rest stays on the balance.
- **Unpaid share, partly used.** Its credit note reduces the amount due of
  its own invoice, as before. Customer credits that the note takes off that
  invoice go back to the balance, and now apply to the final invoice too.
- **Void.** Unchanged. The void returns the credits applied to the voided
  invoice inside the cancel's transaction, before either leg runs.

**Residual, not closed.** The relief reduces the final invoice only when
`FinishRelief` issues the credit notes before the final invoice is
collected. In four cases the final invoice is collected first, without the
relief, as it was before this amendment:

- The process crashes between the commit and `FinishRelief`.
  `RetryPendingClawbackIssue` and the auto-charge sweep both recover their
  half, on separate schedules and in no fixed order.
- `Issue` fails during `FinishRelief`. `RetryPendingClawbackIssue` issues
  the note later.
- An auto-charge sweep tick claims the final invoice between the commit and
  the end of `FinishRelief`.
- The credit note's invoice is unpaid and still a draft, or has a charge in
  flight. `Issue` holds the note and returns no error (ADR-059 for a charge
  in flight, this ADR for a draft), so nothing is logged and collection
  runs. `RetryPendingClawbackIssue` issues the note once that invoice is
  finalized or its charge settles. If the charge succeeded, the invoice is
  paid by then, so the note credits the balance.

In each case no money is lost. The customer pays the final invoice in full
and gets the relief later: as balance credit, or as a lower amount due on
the invoice the note was held for. Closing the first three would move the
credit grant into the cancel's transaction, which ADR-118 keeps after
commit. That waits until one of them is seen in production. The fourth is
the hold doing its job: what the note can relieve is not known until the
charge settles or the draft is finalized.

**Tests.**

- `internal/billing/cancel_relief_reduces_final_invoice_integration_test.go`
  runs on real Postgres. It covers the immediate and the scheduled cancel,
  each with a card on file and with no card. In one case the relief is
  smaller than the final invoice; in the other it is larger.
  A third case has an unpaid day-1 invoice with customer credits applied:
  the credits the relief returns reduce the final invoice.
- `internal/subscription/relief_before_collect_test.go` checks the order on
  all three callers, and that both legs still run on a live context when
  the caller's context ends right after the commit.

**2026-11-10: no collect in the call when a relief note was not issued.** The
order alone did not cover a relief note whose `Issue` failed (a database
error, a deadline): the collect ran anyway and charged the card the whole
final invoice, and the credit landed on the balance later.

- `Engine.FinishRelief` returns an error for each draft whose `Issue` call
  returned one and that is not issued when read back (the clawback sweep may
  have issued it first, or `Issue`'s own read after its commit failed).
  `finishReliefThenCollect` then does not collect the change's invoice in the
  call, and logs once.
- The invoice was queued for collection when it was created. A billing run
  issues relief drafts before it collects queued invoices (`clawback_issue`,
  a reconciler, before the auto-charge step). A test-clock catch-up now does
  the same: it issues the clock's pending clawback drafts before its charge
  phase, and again after it (for a draft whose source the charge phase
  settles).
- Not covered, as before this change:
  - a draft `Issue` holds (its source invoice is a draft, or its payment is in
    flight) is not an error, so the invoice is collected in full in the call;
  - a cancel or plan change from the API that commits while the billing run
    is already inside its auto-charge step is charged there, before
    `clawback_issue` runs (the queue has no check for pending relief);
  - a note that keeps failing is followed by a full charge on the next run.
- The guard also holds back the collect when the failed note is on an unpaid
  source, where the note only lowers that invoice's own amount due. The
  collect then happens on the next run, so a credit grant that expires within
  that hour does not pay the change's invoice.

The cure for the three residuals is state-based (the charge claim skips an
invoice whose subscription still has relief drafts pending) and is left for
the rest of the P1-12 design's PR 5. Tests:
`TestCancel_ReliefNotIssued_FinalInvoiceWaitsForTheSweeps` (real Postgres,
both cancels, recovered by one scheduler tick, which pins the order),
`TestCancel_ReliefNotIssued_OnATestClock_TheAdvanceChargesNetOfTheRelief`
(real Postgres, the catch-up), `TestReliefNotIssued_TheChangesInvoiceIsNotCollectedInTheCall`
(all three callers), `TestFinishRelief_EveryLegRuns_OnlyAnUnissuedNoteIsReported`.

## Amendment 2026-10-22: one crediting rule, the invoice that charged it, newest first

**Decision** (Sagar, 2026-10-21). Every change that gives unused prepaid time
back uses one rule: a quantity decrease, a downgrade, an item removal, a
cancel and a cross-interval swap. The credit goes to the invoice that charged
the unused time, newest charging invoice first. This is how Stripe credits a
decrease: *"based on the last price billed"*, with each credit linked to its
charge (`credited_items`).

**What was wrong.** Two allocators split the same credit three ways:

- `resolveClawbackPieces` (handler): newest first for a plan change, split by
  subtotal for a quantity change or a removal.
- `settleUnpaidSourceProration` (handler, base invoice unpaid): the base
  invoice alone. After an async base charge that later failed, an upgrade
  invoice paid in between was never credited.
- `allocateUnusedAcrossFunding` (engine, cancel and swap): split by each
  invoice's unused share of its window, weighted by subtotal. It capped an
  in-flight invoice like an unpaid one.

A split by subtotal is wrong in real cases. A renewal invoice's subtotal
carries the previous period's usage, so it took most of the credit while an
unpaid upgrade invoice kept the unused time it charged, and dunning kept
chasing it. Example: 5 seats paid, 8 seats on Sep 16 ($15.00), 3 seats on
Sep 21. The split gave $12.82 to the base and $3.85 to the upgrade; the rule
gives $15.00 to the upgrade and $1.67 to the base. Totals are unchanged; the
split and the paid/unpaid routing change.

**The rule** (`domain.AllocateUnusedCredit`, one pure function, both callers):

- **Candidates.** An item change credits only the invoices that charged that
  item: the cycle invoices (no source item) and the item's own proration
  invoices (`source_subscription_item_id`). A seat decrease never credits the
  invoice that added another item; a global newest-first rule would, and an
  unpaid add-on invoice would then soak up a refundable credit. A cancel or
  swap covers the whole subscription, so every funding invoice is a
  candidate. The scoping exists because the other items stay active: a later
  change to item B needs the room on B's invoice. A cancel or swap ends the
  period for every item in one pass, so no later change reads that room, and
  the customer's total is the same whichever invoice takes a share.
- **Order.** `created_at` newest first. On a tie the `subscription_update`
  invoice goes first (FLOW B17c: a test-clock catchup stamps every invoice
  with one instant), then the later row in the funding query's order.
- **Room.** Paid or in flight: total − already credited (drafts included,
  read off the change's transaction). Issue picks the channel once an
  in-flight charge settles (ADR-059). Unpaid: amount due + credits applied
  (ADR-061), and never more than total − already credited. A note drafted
  while a charge was in flight and held after the charge failed has not
  reduced amount due yet; the credit-note writer counts it, so the room must
  too. An invoice with no room is skipped.
- **Label.** A share on a paid or in-flight invoice is a balance credit (an
  in-flight charge normally succeeds); a share on an unpaid one reduces what
  it asks for. A change whose credit went both ways records the open-invoice
  part as `adjusted_cents`, and the timeline shows both parts.
- **Remainder.** What fits nowhere is not owed: every candidate is credited
  up to its total, or relieved of all it asks for (the credit-note cap,
  #276-#278). The change goes through and records it as `uncredited_cents`
  on its audit row. The timeline reads "Credit $X (limited to what the
  invoices had left)". The two "reconcile manually" log lines are gone. An
  attention item was rejected: there is no operator action to take.
- **Tax-pending draft.** A share on a draft whose tax is not calculated is
  refused with `funding_invoice_tax_pending`, on every path. The item-change
  path had no such refusal.

**Deleted.** `resolveClawbackPieces`, the credit half of
`settleUnpaidSourceProration`, the single-piece carrier
(`ClawbackInvoiceID`/`ClawbackGrossCents`), the bare net ledger grant on the
item-change path (unreachable in production: the credit-note issuer is always
wired), `allocateUnusedAcrossFunding`, `unpaidRelief`,
`money.AllocateByWeight` and `money.AllocateByWeightCapped`. The ADR-050 block
on a net charge against an unpaid base invoice stays.

**Not changed.** The amount owed (`prorationCents` for one item,
`unusedBaseForPeriod` for the whole subscription), the void of a fully unused
unpaid invoice before allocation, and every effect-firer and recovery sweep.
Headroom is read off the change's transaction, so a note written after the
read makes it stale. An item change reads it under the subscription row lock,
so there only a concurrent operator credit note can do that.
`CreateAdjustmentDraftTx` re-checks under the invoice lock and rejects; the
retry re-reads.

**Tests.** `internal/api/one_credit_rule_e2e_test.go` (real Postgres, HTTP)
and `internal/domain/unused_credit_test.go`.

## Amendment 2026-10-22: a relief void runs every void's post-commit legs

**What was wrong.** A void has four legs after its transaction commits:

1. Stop collection at Stripe: expire the invoice's live Checkout sessions,
   then cancel its PaymentIntent.
2. Reverse the tax.
3. Send `invoice.voided`.
4. Resolve the invoice's dunning run as `invoice_voided`.

`AfterVoid` ran only
the tax reversal and the webhook. The other two legs ran in the two HTTP
handlers (the invoice void and the dunning resolve), so the relief's void
(`VoidUnchangedTx`, then `FinishRelief`) skipped them.

The trigger: a flat in_advance renewal, its day-1 charge fails and dunning
starts, and the operator cancels or swaps the plan that day. The cancel
voids the prebill. Its dunning run stayed active until the run's next due
tick, up to the grace period (days) later. A hosted-page Checkout session
stayed payable for up to an hour, with the paid-on-voided anomaly (ADR-068)
as the only catch.

**What changed.** `invoice.Service.AfterVoid` runs all four legs, in that
order, on a context the caller cannot cancel. Every void reaches it: `Void`
calls it, and so does `FinishRelief` after a relief void. The two handlers
no longer run legs of their own. The dunning handler voids, and its
`ResolveRun` then loses the resolve CAS and returns the run the void
resolved, so the run gets one resolved row and one `dunning.resolved`.

**Consequence for dunning's final cancel.** When the final action cancels
the subscription and the cancel voids the run's own invoice, the run now
ends resolved as `invoice_voided` under either final invoice action, with no
escalation and no escalation email. With `mark_uncollectible` it already
ended that way (the re-read before the write-off). With `none` it used to
escalate over the voided invoice. The case needs the last retry to fall on
the period's first day.

**The risk bullet above** ("Its following write-off then fails once on the
voided invoice") no longer holds. The void resolves the run. The re-read
before the write-off stays as the fallback if that resolve fails.

**Tests.** `internal/billing/dunning_cancel_voids_prebill_integration_test.go`
(cancel, same-day cross-interval swap, dunning's final cancel under both
invoice actions), `internal/invoice/void_effects_integration_test.go` and
`internal/dunning/resolve_void_integration_test.go`, on real Postgres.

## Amendment 2026-10-30: finalize issues the relief held on a draft

**What was wrong.** "Issue holds that note until the invoice is finalized" was
true, but nothing issued it at finalize. The operator's Finalize collects in
the same request (`invoice.Handler.finalize` → `CollectInvoice`), so a card on
file was charged the full amount at once. `RetryPendingClawbackIssue` issued
the note up to an hour later (the reconciler tick), on a paid invoice, so the
relief became balance credit instead of coming off the charge. Example: a
$50.00 renewal kept as a draft, 5 → 1 seats on Oct 21 holds $14.19; Finalize
charged $50.00 instead of $35.81. "The fourth is the hold doing its job"
above did not hold for a draft: what the note can relieve is known the moment
the draft is finalized.

**Decision.** `invoice.Service.finalize` issues the relief notes held on the
draft on the finalize transaction, after the flip to finalized and before
commit (`creditnote.Service.IssueHeldReliefTx`, through the consumer-defined
`invoice.HeldReliefIssuer`). Each note takes the same draft→issued CAS and the
same unpaid branch as `Issue` (one `ApplyCreditNoteTx` call site, ADR-061), so
the reconciler can never apply it again. The invoice is chargeable only at
the relieved amount; one that the notes leave owing nothing is marked paid on
that transaction. The notes' tax reversals run after the finalize's tax commit
(`FinishHeldRelief`). If issuing fails, the finalize rolls back: the invoice
stays a draft and nothing is charged.

Every way a draft becomes finalized goes through `finalize()` (the operator's
Finalize, the tax-retry auto-finalize, a test-clock invoice), so all of them
are covered. The reconciler still issues a note held on an invoice that left
draft before this change.

**Not closed here.** A note can issue on an open invoice while a charge hold
is live, between the collector's re-read and the PaymentIntent; the charge
then goes out at the earlier amount. The window is seconds, and it is not
specific to drafts.

**Tests.** `internal/api` `TestE2E_HeldReliefIssuesAtFinalize` (real Postgres:
$35.81 due after Finalize, the note issued, the balance untouched);
`internal/invoice` `TestFinalizeDraft_HookFailureRollsTheFlipBack`;
`internal/creditnote/held_relief_test.go` (each note comes off what is due, a
lost CAS is not applied, issuing stops once the invoice is paid).

## Amendment 2026-11-05: the void event commits with the change

`invoice.voided` is no longer one of a void's post-commit legs. The invoice
store queues it in the void's transaction (P1-01, ADR-040 amendment), so a
relief void's event commits with the cancel or plan swap, or rolls back
with it. `AfterVoid`, which `FinishRelief` runs after the commit, now has
three legs: stop collection at Stripe, reverse the tax, and resolve the
dunning run. The Context's "runs each void's tax reversal and
`invoice.voided` webhook" and leg 3 of the 2026-10-22 amendment describe the
code before this change.

**Tests.** `internal/invoice` `TestVoidUnchangedTx_EventCommitsWithTheCallerTx`
(real Postgres: the caller's rollback removes the event, and its commit
saves it).

## Amendment 2026-11-09: the relief is written before the final invoice is numbered

**What was wrong.** A cancel took two locks in the opposite order from every
credit-note writer. Both are held until commit:

- the tenant's number row (`tenant_settings`), which numbers every invoice
  and every credit note;
- an invoice's credit-note lock, a transaction advisory lock that every
  credit-note writer takes before it numbers its note.

The cancel numbered its final invoice, and so held the number row, before
its relief asked for the credit-note lock of each invoice it credits. An
operator's credit note, or a refund made in Stripe recorded as a credit note
(ADR-134), takes that invoice's credit-note lock first and then the number
row. When both ran at the same moment, Postgres aborted one of them as a
deadlock (`40P01`). It needed a final invoice above zero (usage, or an
in-arrears base) and a relief with a credit note (a paid funding invoice, or
an unpaid one that was partly used). The whole transaction rolled back, so
no amount was ever wrong.
A scheduled cancel and a Stripe refund webhook are retried on their own. An
operator's cancel or credit note, and dunning's cancel, returned an error.

**Decision.** One engine method, `BillCancelTx`, writes both on the cancel's
transaction, for the immediate and the scheduled cancel, in this order:

1. Price the final invoice: the threshold watermark, the lines and the tax.
   It writes nothing and takes neither lock, so the tax call (a network call
   for a Stripe Tax tenant) still runs before any tenant-wide lock.
2. Write the relief: the void of a wholly unused invoice, then the
   credit-note locks of every invoice it credits, in sorted order, then each
   note with its number.
3. Number and insert the final invoice.

So every transaction that takes both locks takes the credit-note locks
first: the cancel, the plan swap, the item change and every credit-note
writer (ADR-130 section 8, step 6).

A credit-note create also takes its invoice's row `FOR KEY SHARE` right after
the credit-note lock, before it numbers the note (ADR-061 amendment
2026-11-09). A relief void holds the voided invoice's row `FOR UPDATE` and
then waits for the number row. A create on that invoice took the row only at
its insert's foreign-key check, after the number row, which closed the same
kind of cycle. A same-day change of billing interval reached it, because the
swap numbers its new invoice after the void. With step 3 after the void, a
same-day cancel would have reached it too.

**Why the new order moves no money.** The old order came from a code comment
of 2026-05-18 ("so the credit grant doesn't pre-apply against this
invoice"). The 2026-10-19 amendment retired that reason: neither write in
the transaction applies credits, and after commit `finishReliefThenCollect`
issues the relief first and collects the final invoice second. The final
invoice's lines (usage and in-arrears base) do not depend on the relief. The
relief's reads (the funding invoices and their credited headroom) run on
their own connections, so they never see the uncommitted final invoice in
either order.

**What a webhook receiver sees.** Inside the transaction, the relief's rows
are now queued before the final invoice's: a void's `invoice.voided` and the
drafts' audit rows come before `invoice.finalized`. A receiver must already
accept events out of order ([Webhooks](../webhooks.md)).

**Tests.** `internal/billing/cancel_credit_note_lock_order_integration_test.go`,
on real Postgres:

- `TestCancel_ConcurrentCreditNoteOnFundingInvoice_BothCommit`: an immediate
  and a scheduled cancel, each against an operator credit note and a
  recorded Stripe refund on the paid invoice the relief credits. In the old
  order, all four abort one side with `40P01`.
- `TestReliefVoid_ConcurrentCreditNoteOnTheVoidedInvoice_BothCommit`: a
  same-day cancel and a same-day interval change, each voiding the unpaid
  invoice, against a credit note on it. Without the `FOR KEY SHARE` read,
  both abort one side.
- `TestCancel_TaxCallHoldsNoNumberRowOrCreditNoteLock`: neither lock is held
  during the final invoice's tax call.

## Amendment 2026-11-10: the cancel's relief is planned before its transaction

The cancel's relief is now planned before the cancel's transaction (`planRelief`: the funding invoices, which to void, each one's room) and written in it (`writeReliefTx`), in the same order as before: voids, the credit-note locks of every invoice it credits, the drafts, then the final invoice's number. What the plan read is proved under those locks, as before: `VoidUnchangedTx` and the room re-check under each invoice's credit-note lock. The cross-interval swap still plans and writes in one call (`BillOnPlanSwapDraftsTx`) until P1-23 PR-2; `swap_requires_atomic_path`, named above, is unchanged ([ADR-139](139-cancel-prices-before-its-transaction.md)).

## Amendment 2026-11-14: each funding invoice is credited in the terms it was priced in

The crediting rule split the unused amount as an amount before tax, and grossed each share up by its invoice's total over its subtotal. The unused amount is a share of the plan's price, which carries tax when the invoice's prices included tax. On such an invoice the gross-up ran twice: a cancel with half of a 12000 month unused (subtotal 10000, tax 2000) credited 7200, not 6000. A quantity decrease, a downgrade, an item removal and a cross-interval swap credited the same way, and the void subtraction took a voided invoice's subtotal off the same amount.

`AllocateUnusedCredit` now reads each funding invoice's own `TaxInclusive`, which the invoice records when it is priced. With tax included, the share is the credit as it is, capped by the room on the invoice's total. Before tax, the share is grossed up by that invoice's total over its subtotal and capped by its room before tax. The void subtraction takes the voided invoice's total or its subtotal by the same flag (`Invoice.PricedCents`). Because the flag is the invoice's own, a tenant that switched tax-inclusive pricing between the bill and the change is credited in the terms each invoice was priced in, and invoices billed under different settings in one period are each credited in their own.

Invoices from before 00228 carry the account's setting at the upgrade. On an account that switched from prices before tax to tax-included prices, a pre-switch invoice in a period still running is therefore credited as if its prices included tax (half of a 12000 month credits 5000, not 6000): 00228's note that no existing invoice is read differently does not hold for this credit. The operator's check and fix are in `docs/ops/tax-calculation.md` (Credits for unused time on tax-inclusive prices); no repair is guessed from the invoices' lines.

## Amendment 2026-11-25: no scheduled cancel writes relief

A cancel on a chosen date is removed, so the scheduled cancel this record
names beside the immediate cancel no longer exists. A cancel scheduled at the
period's end writes no relief: the period it bills is used up, and the next
period's in-advance base fee is not billed. The cancels that write relief
are the immediate cancel and dunning's cancel.

## Amendment 2026-11-29: only a cancel writes relief

The immediate switch between monthly and yearly is removed
([ADR-056](056-atomic-cross-interval-plan-swap.md)), and so are the item
changes that credited unused time. The cancel is the only change that writes
relief, and everything decided here for it stands: every funding share is
written in the cancel's transaction, paid or unpaid, by the one crediting
rule.

## Amendment 2026-11-29: a cancel writes no relief

A cancel no longer gives back the unused part of a fee billed in advance.
A paid invoice is not credited, an unpaid one is neither reduced nor voided
and stays owed with its payment retries, and a draft stays a draft. The
cancel still writes its final invoice in its own transaction (usage, and the
in-arrears base fee prorated to the cancel) and collects it after the
commit. An operator who wants to give money back issues a credit note.

Removed with the relief: its planner and writer, the void of an unchanged
invoice, the funding-invoice lookup, the crediting rule, the notes that
waited to issue (`issue_pending`) with their sweep, finalize's issue of a
note held on a draft, the `funding_invoice_tax_pending` refusal, the cancel
audit row's `prorated_credit_cents` and `uncredited_cents`, and the warning
for a credit never applied. Migration 00256 voids the notes still waiting
to issue at the upgrade.

A cancel that finds an ended period not billed yet closes it first, as
before, and as the billing run would: on a plan billed in advance that
bills the fee for the period the cancel lands in, and the fee is kept.
Considered and not built: making such a cancel take effect at the ended
period's end, so that fee is never billed. It made the money depend on
whether the billing run or the cancel reached the period first, and it
needed a look ahead at pending plan changes, a rule for several unbilled
periods and a cancel spread over three transactions.

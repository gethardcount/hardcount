# ADR-115: One closer for the billing period

**Status:** Accepted (2026-08-30; amended 2026-10-23: `reset_billing_cycle` is removed, so a threshold fire never moves the period, see the [amendment](#amendment-2026-10-23-a-threshold-fire-never-moves-the-period); amended 2026-11-29: the plan swap and the item writers that changed items in the middle of a period are removed, see the [amendment](#amendment-2026-11-29-no-period-writer-changes-items); amended 2026-11-30: billing thresholds are removed, so no threshold fire writes a period and no closer re-reads a threshold watermark, see the [amendment](#amendment-2026-11-30-no-threshold-fire-and-no-watermark-re-read); amended 2026-11-30 (later): a subscription holds one plan, so the plan writers take the row first, see the [amendment](#amendment-2026-11-30-the-plan-writers-take-the-row-first); amended 2026-12-06: the close applies no scheduled plan change, see the [amendment](#amendment-2026-12-06-the-close-applies-no-plan-change); amended 2026-12-06: the close fires no scheduled cancel, see the [amendment](#amendment-2026-12-06-the-close-fires-no-scheduled-cancel); amended 2026-12-13: the compare-and-set checks the period end, see the [amendment](#amendment-2026-12-13-the-compare-and-set-checks-the-period-end))
**Supersedes:** the watermark compare-and-swap of ADR-114 PR-B (`AdvanceBillingCycle`) and the never-shipped monotonic guard [ADR-114, "Fencing boundary"](114-leader-leases-tick-scoped-fencing.md#fencing-boundary-the-five-claim-funnels) named; extends ADR-066's fire+re-anchor atomicity to every period writer.
**Related:** ADR-065 (threshold scan boundary / fire-once), ADR-066 (threshold watermark protocol), ADR-114 (leader leases; `POST /v1/billing/run` stays unfenced).

## Summary

**Amended 2026-12-13:** `next_billing_at` is removed (migration 00308), so the compare-and-set checks `status`, `current_billing_period_start` and `current_billing_period_end` ([amendment](#amendment-2026-12-13-the-compare-and-set-checks-the-period-end)).

**Amended 2026-11-30:** billing thresholds are removed (migration 00259). The threshold fire is no longer a period writer, and no closer reads or re-reads a threshold watermark on its transaction. A writer that lost the race gets `ErrPeriodMoved`, the new name of `ErrWatermarkMoved`. The rest is kept as the record of what was decided.

Every invoice that bills a subscription's billing period, and every write that moves that period, commits in one transaction whose first statement is a compare-and-swap `UPDATE` (`subscription.ClosePeriodTx`, or `FireScheduledCancellationTx` when a scheduled cancellation fires at the close). That `UPDATE` locks the row and checks that `status`, `current_billing_period_start` and `next_billing_at` still match what the writer read; a writer that lost the race writes nothing and gets `ErrWatermarkMoved`. A threshold invoice that does not reset the period runs the same `UPDATE` with unchanged values, only to take the lock and check. The cycle close also re-reads the threshold watermark inside its transaction and rolls back if a threshold invoice billed part of the window since it built its lines. Before this, two such writers could plan from the same period and both commit, billing usage twice. A plan swap may now return 409 `subscription_period_moved`, and operators should set `idle_in_transaction_session_timeout = '30s'` on `hardcount_app`. Since 2026-10-18 every write to a subscription's items also locks the subscription row first, and an item change is priced from the state read under that lock ([amendment](#amendment-2026-10-18-item-writers-lock-the-subscription-row-first)). Since 2026-12-06 the close applies no scheduled plan change: there are none ([amendment](#amendment-2026-12-06-the-close-applies-no-plan-change)).

## Context

A subscription's billing period is written by four things: the cycle close
(the leader's tick, or an operator's `POST /v1/billing/run`), a threshold
fire (`reset_billing_cycle=true` re-anchors the period; `=false` does not
touch the row at all), an immediate cross-interval plan swap (truncates or
re-anchors), and a cancel (terminates it). Before this decision they had
disjoint idempotency seams — the cycle invoice's `(subscription, period
start, period end)` index for the close, the partial threshold index for the
fire, nothing at all for the swap — and no shared row lock. Two of them could
plan from the same period and both commit.

The concrete defect (sweep 2026-08-30, S1): the leader's threshold-scan fire
and a cycle close are two unserialized period writers. An operator drain
(`RunCycleForTenant`, deliberately unfenced per [ADR-114, "Fencing boundary"](114-leader-leases-tick-scoped-fencing.md#fencing-boundary-the-five-claim-funnels)) or the leader
itself can close the period while the fire is in flight. Usage in
`[P0, t1)` then lands on both the threshold invoice and the cycle invoice,
and in one order the reset arm's `UPDATE … WHERE id` rewinds the watermark
the close had just advanced. Reachable at N=1: an HTTP goroutine against the
scheduler goroutine.

The close also committed its invoice and advanced the period in two separate
transactions, so a crash between them left a committed invoice with the
subscription still due (healed on re-entry), and the fire's `reset=false`
arm never wrote the row, so nothing could serialize it against anyone.

## Decision

**No invoice that bills a subscription's period window, and no write that
moves a subscription's period, commits except inside one transaction whose
FIRST statement row-locks the subscription and proves that
`(status, current_billing_period_start, next_billing_at)` still equal the
snapshot the work was derived from — and, when an invoice is inserted, that
the threshold watermark it was built against is still the watermark.** Two
writers planning from the same period can never both commit.

Concretely:

1. **`subscription.ClosePeriodTx` is THE period writer.** One `UPDATE`
   whose `WHERE` carries the caller's `PeriodSnapshot` (status, period
   start, watermark). The UPDATE takes the row lock (`FOR NO KEY UPDATE` —
   no period column is in a unique index) and proves the snapshot in the same
   statement; under READ COMMITTED a writer that blocked on another writer's
   lock re-evaluates the `WHERE` against the row that writer committed, so
   the loser sees 0 rows and returns `ErrWatermarkMoved` having written
   nothing. `AdvanceBillingCycle`, `UpdateBillingCycle` and
   `UpdateBillingCycleTx` are deleted; the terminal close is
   `FireScheduledCancellationTx`, the same CAS plus `status = 'active'`.
2. **Every closer runs the CAS as the first statement of its transaction,
   and the invoice rides the same transaction.** The cycle close
   (`commitPeriodClose`): CAS → in-tx watermark re-read → invoice number →
   invoice + lines → finalize audit row. The threshold fire: CAS → number →
   invoice → audit, for BOTH reset arms. The plan swap: CAS → refund drafts
   → plan write → day-1 invoice. A lost race burns no invoice number and
   leaves no half-written state; the crash window between "invoice
   committed" and "period advanced" no longer exists.
3. **The `reset=false` fire writes the row verify-only.** Same values, so the
   period does not move, but the UPDATE takes the lock and proves the
   snapshot through the one statement every closer shares. It must be an
   UPDATE, not `SELECT … FOR UPDATE`: one statement, one lock mode, one test
   — and `FOR UPDATE` would take the stronger lock that blocks the foreign-key
   `FOR KEY SHARE` of unrelated invoice inserts.
4. **The close re-reads the threshold watermark inside its transaction.** A
   `reset=false` fire that commits between the close's line build and its
   commit passes the CAS (the period did not move) but has already billed
   part of the window. The close compares the newest threshold invoice for
   the period, read on the closer's tx after the row lock, with the watermark
   its lines were built against; a mismatch rolls back and the engine
   re-plans once (`billSubscription`'s one bounded retry — a second miss
   leaves the sub to the next fetch).
5. **The swap refuses a period it cannot truncate honestly.** After its CAS,
   the swap reads the same watermark under the row lock; if a threshold fire
   already billed past the swap's effective instant, the swap returns 409
   `subscription_period_moved` rather than re-anchoring the period below the
   fire's window (which would re-bill `[now, fire end)` at the next close).
   The operator's instant is never moved silently. An in_arrears swap is
   also refused when the fire's window ends exactly at that instant
   (2026-11-10 amendment): both invoices would take the key (start, instant).
6. **A read-side alarm.** `hardcount-doctor` gains
   `usage_billed_once_per_subscription_meter_window`: the same usage instant
   of one (subscription, meter, rating-rule bucket) on two live invoices —
   the money shape the CAS exists to prevent, on the read side, no schema.
   (2026-10-22: widened to one customer and renamed
   `usage_billed_once_per_customer_meter_window`, because usage is
   aggregated per customer and meter; see the
   [ADR-012 amendment](012-day-grade-calendar-billing.md#amendment-2026-10-22-one-usage-window-for-every-closer).)
   Paired per rating-rule bucket because under ADR-066 §4 one meter can carry
   a sum bucket (billed on the fire) and a max bucket (deferred to the close,
   full window) whose windows legitimately overlap.

Why the snapshot, not monotonicity: a plan swap and a threshold reset
truncate a period — they move `next_billing_at` backward on purpose. A
monotonic guard (`next_billing_at < $new`) would reject them. The snapshot
CAS accepts a truncation from a fresh read and rejects any write from a
stale one; "stale" is the property, not "backward".

Why the store owns the transaction: `SubscriptionReader.WithTenantTx`
replaces the engine's `TxRunner` seam. The store that owns the period state
machine opens the coordinator transaction (the `CancelAtomicWithBill`
ownership rule), the engine hands the same `*sql.Tx` to the invoice and
settings stores.

## Rejected angles

- **Route `POST /v1/billing/run` through the leader.** `Manager.acquire`
  makes billing due one interval after `last_tick_ended_at`, and the operator
  drain is a synchronous `invoices_generated` contract; fencing it would
  either queue the operator behind the tick or turn the response into a
  promise. [ADR-114, "Fencing boundary"](114-leader-leases-tick-scoped-fencing.md#fencing-boundary-the-five-claim-funnels) stands: operator paths are unfenced, and the row CAS
  — not the lease — is the split-brain guard. The tests hold a live billing
  lease on BOTH writers to prove it.
- **Fold the threshold fire into the cycle close** (a "pure reset").
  Loses `billing_reason='threshold'`, the prorated base of a reset fire, and
  the ADR-066 §4 deferred-bucket protocol.
- **A version column, a trigger, or an `EXCLUDE` constraint on usage
  windows.** Belt-and-suspenders on the composite CAS, which is one
  statement. The doctor check is the read-side alarm instead.
- **A reconciler that voids the second invoice.** The bad state must be
  unreachable inside one transaction; a sweep that repairs it would be the
  design, not the fallback.

## Consequences

- `PATCH /v1/subscriptions/{id}/items/{item}` may return 409
  `subscription_period_moved` (the period changed while the request ran, or
  a threshold fire billed past the requested instant): re-read and retry.
- `POST /v1/billing/run` may report 0 for a subscription the leader is
  committing at that instant — the due fetch is `SKIP LOCKED`; the leader's
  commit bills it.
- A lost race logs one Info line and writes nothing; it does not increment
  `hardcount_billing_cycle_errors_total` (the engine absorbs it inside
  `billSubscription`), and it burns no invoice number.
- The `reset=false` fire now bumps `updated_at` on the subscription row.
- **Operational prerequisite (documented, not enforced at boot):**
  `ALTER ROLE hardcount_app SET idle_in_transaction_session_timeout = '30s';`.
  A frozen holder of a subscription row lock now stalls every other closer of
  that subscription and hides it from the `SKIP LOCKED` fetches; the timeout
  is the liveness bound. No closer transaction spans network I/O (tax runs
  before, the charge after), so a healthy holder releases in milliseconds.
- **Rolling deploy window.** No schema changes, so old and new binaries
  coexist; an old replica still runs the unguarded writers for the length of
  the rollout — the same window as before, not wider. Reference deploy is
  `Recreate` / N=1 (ADR-114); on N≥2 do not drain with `POST /v1/billing/run`
  until every replica runs the new binary.
- **Named crash-point loss.** *Closed 2026-10-08 by [ADR-116](116-collection-intent-at-finalize-one-collector.md): the invoice is queued in its finalize write and the collector settles $0 rows, so the sweep heals this state.* Original note: Merging the advance into the invoice's
  transaction removes the `ErrAlreadyExists` re-entry that healed a crash
  between the close commit and the born-$0 / fully-credited `MarkPaid` (that
  heal only ran while the sub was still due). No money moves; the row sits in
  the attention queue. Trigger: the first observed
  `finalized AND payment_pending AND amount_due <= 0` row → a state-derived
  sweep calling the existing `healStrandedZeroDue`.
- Not covered, with triggers: a pause landing between snapshot and commit
  (one more predicate in `ClosePeriodTx` on the first paused-sub charge
  complaint); a schedule landing after the snapshot fires one period later
  (pre-existing); an epoch-column switch is the trigger for a third
  closer-side state that lives off the row.

## Tests

Real Postgres unless noted; each mutation-verified (the named guard removed
turns the test red):

`TestClosePeriodTx_CASOneWinner` (20 racers, truncation and close shapes,
cancel), `TestThresholdFire_vs_OperatorClose_CloseFirst_ResetTrue`,
`TestCloseVsThresholdFire_BothOrders_BillsUsageOnce` (barrier, 20 iterations,
both lock orders asserted), `TestThresholdFire_vs_Close_FireFirst_ResetTrue`,
`TestThresholdFire_vs_Close_ResetFalse_FireFirst` (the in-tx re-read),
`TestThresholdFire_vs_Close_ResetFalse_CloseFirst` (the verify-only CAS),
`TestImmediateCancel_vs_ThresholdFire_Concurrent` (the fire's CAS blocked
behind the cancel's lock, observed in `pg_stat_activity`),
`TestPlanSwap_StaleSnapshot_RejectedAfterClose` (with the fire-vs-swap and
residual-refusal subtests), `TestImmediateCancel_vs_BoundaryClose_NoDoubleBill`,
`TestCycleClose_InvoiceAndAdvance_ShareFate`,
`TestManualRunVsSchedulerRace_ExactlyOneInvoice` (repaired: lease token,
loser observed `ErrWatermarkMoved`, never the index),
`TestBillSubscription_PeriodMoved_RetriesOnce` (mocks), the doctor's seeded
double / residual / deferred-bucket rows. All run under the PgBouncer
transaction-mode job.

## Amendment 2026-10-18: item writers lock the subscription row first

Issue #1270. A quantity or plan change on an item was priced from values
read before its transaction, and nothing locked the item or checked it at
the write. Two changes to one item that overlapped were both priced from
the state they started from, so the customer was charged or credited for
the same seats twice. The tax call inside the transaction made the window
seconds wide; a retry was enough.

Decision:

1. **Every write to `subscription_items` locks the subscription row first**,
   `FOR NO KEY UPDATE`, the mode of this ADR's period CAS: add, quantity,
   immediate plan change, scheduled change set and cleared, the billing
   run's scheduled-plan apply, and remove (`lockSubscriptionRow`). Every
   writer of a subscription's state now locks in one order: subscription
   row, item rows, `billing_intervals`, invoices. Before this, the
   scheduled-plan apply wrote the item first and then asked for the row,
   and could deadlock with a plan swap, which holds the row from its CAS.
2. **Every other item change takes that lock as the first statement of its
   transaction and checks and prices from the state read under it**
   (`LockForItemChangeTx`), not from the handler's read: an add, a quantity
   change, a same-interval or scheduled plan change, and a removal. A
   change the handler does not prorate (the last hours of a period, a
   scheduled change, a trialing subscription) runs the same code in a
   transaction of its own. A change that committed first is seen:
   - a quantity change is priced from the quantity and plan the item holds
     now, and a request that now changes nothing gets 422;
   - a plan change whose checks (bill timing, interval, currency) ran on
     another plan gets 409 `item_changed`;
   - the checks that read the subscription's other items run under the
     lock: the meter check of an add or a plan change (two items may not
     bill one meter), the add's interval and currency checks, and the
     last-item check of a removal;
   - an add is priced from the period it finds under the lock, so an add
     that waited on a plan swap or a period close is priced on the period
     it lands in;
   - the period is checked again under the lock (`unbilled_period`), and
     the change is stamped after the lock.
3. **The cross-interval swap keeps its CAS as the first statement**, then
   reads the items again under the lock it took. Its refund and its
   new-period invoice are priced from the items it read before the
   transaction, and an item change does not move the period. If the items
   differ, it answers 409 `item_changed`.

Rejected: a compare-and-swap on the item's old values in each `UPDATE`
(answer 409 when they changed). It refuses the second of two seat changes
that can both apply, and it leaves the period and the other items unproven.

Consequences: changes to one subscription's items, and the period closers,
now run one at a time per subscription. A change holds the row while its
proration calls the tax provider, as it held the share lock before, so the
`idle_in_transaction_session_timeout` prerequisite above still bounds a
frozen holder.

Not covered:

- The meter check also reads the customer's other subscriptions. Nothing
  serializes two subscriptions of one customer, so an add on one and an add
  on another, at the same moment, onto plans that bill one meter, can both
  pass. That needs a lock per customer.
- A spend-threshold invoice is priced from the items its scan read, and its
  CAS proves only the period. It does not price item changes inside its
  window in any case: `previewWithWindow` is the flat estimate, which bills
  the whole window at the items it is given. A change that commits during
  the fire only changes which items those are, by the scan's own latency.

Tests, on real Postgres, each failing in CI before the fix:

- `TestItemChange_OverlappingChanges_BillOnceFromTheLatestState`: six
  pairs, with the net billed equal to one change from the start to the
  final state. They are both orders of two quantity changes, the same
  upgrade twice, the same decrease twice, an upgrade then a quantity
  change, and an increase then a removal.
- `TestItemChange_SwapAfterAQuantityChange_Refused`.
- `TestItemWriters_SubscriptionRowFirst_NoDeadlock`.

Added in review (2026-10-19), each failing in CI before its fix where the
gap existed; the requests are sent while the test holds the row, so all of
them read before any writes:

- `TestItemChange_ChecksRunUnderTheLock`: two adds, two plan changes and two
  scheduled plan changes onto plans that bill one meter, and two removals
  of the two items; one succeeds and the other gets 409, mid-period and in
  the last hours of the period.
- `TestItemChange_PeriodEndedUnderTheLock_Refused`: a quantity change, a
  removal and an add that wait while the period ends get 409
  `unbilled_period`.
- `TestAddItem_WaitingOnAPeriodMove_PricedFromTheNewPeriod`.
- In the six-pair table, a plan change that finds the item on another plan
  gets 409 `item_changed`.

## Amendment 2026-10-23: a threshold fire never moves the period

`reset_billing_cycle` is removed ([ADR-066 amendment](066-threshold-money-semantics.md#amendment-2026-10-23-reset_billing_cycle-is-removed)).
A threshold fire no longer moves a subscription's period. What still
changes the period, or the status the CAS proves with it: the cycle close
(and its trial-active advance), an immediate cross-interval plan swap, a
cancel, draft activation (`ActivateDraftWithBill`), ending a trial early
(`endTrialEarlyInTx`) and extending a trial (`ExtendTrial`). A threshold
fire still runs the CAS, verify-only, as the first statement of its
transaction (decision 3), so it serializes against each of them. The tests of the reset arm are
removed: `TestThresholdFire_vs_OperatorClose_CloseFirst_ResetTrue`,
`TestThresholdFire_vs_Close_FireFirst_ResetTrue` and
`TestThresholdFire_vs_Close_FireFirst_ResetTrue_CalendarStartOnly` (the
start predicate stays locked on its own by
`TestPlanSwap_vs_Close_SwapFirst_InAdvanceCalendar_StartOnly`). The barrier
test `TestCloseVsThresholdFire_BothOrders_BillsUsageOnce` now races the
keep-anchor fire: close first, the fire's CAS loses; fire first, the close's
in-tx watermark re-read sees the fire and bills only the rest. Both orders
are still asserted, and 1000c of usage is billed once in each.

2026-11-13: the trial-active advance is removed. No writer leaves a
trialing row due before its trial ends (its period is the trial's first
paid period, `firstPeriodAfterTrial`), so the engine fails such a row
instead of moving its period.

## Amendment 2026-11-10: the cycle close has no catch for a unique violation

The cycle close read every unique violation on its invoice insert as "this
period is already invoiced" and closed the period with no invoice: a second
transaction advanced it, and nothing reported it. The CAS makes that read
wrong. The period's CAS, its invoice and its advance are one transaction,
so a racing closer misses its CAS before it inserts
(`TestConcurrentBilling_ExactlyOneInvoice`), and a pre-ADR-115 row cannot
exist (v0.9.0 installs fresh only). Two inputs still reached the catch, and
for both the skip was the bug:

- a counter or a period set back in the database (a number taken, or the
  period's key taken by its own earlier invoice);
- on a frozen test clock, a threshold fire at instant T followed by an
  in_arrears cross-interval swap at the same T: the swap cut the period to
  [start, T), whose invoice takes the key (sub, start, T) that the threshold
  invoice holds, and the old plan's base fee for [start, T) was billed
  nowhere. (Shown on main a08c6197: a fire three days into the period,
  then the swap and the close; the close generated nothing and moved the
  period on.)

Now:

- **The cycle close has no catch.** Any unique violation fails the bill with
  its cause (`create invoice: …`), the period stays, and the run saves a
  counted failure (ADR-119: retried on its waits, parked after 8). On a test
  clock nothing is saved and the catch-up reports the error.
  `GetInvoiceForPeriod` and the close's heal path are deleted; a $0 cycle
  invoice is settled by the collector (ADR-116).
- **A threshold fire skips only its own slot.** It reads a violation as
  "a sibling fire wrote this cycle's threshold invoice" only for the
  threshold slot or the period slot (`invoice_threshold_cycle_taken`,
  `invoice_billing_period_taken`): the second of two fires at one instant
  violates both, and Postgres names the one it checks first, which depends
  on how the database was built. Any other violation (a number taken) is an
  error the scan reports; before, it was logged at INFO.
- **The in_arrears swap is refused at a fire's instant** (decision 5):
  409 `subscription_period_moved`. The guard compares at the stored
  precision (the swap's instant truncated to the microsecond), so a swap in
  the same microsecond as the fire's end is refused too. It matters on a
  clock that repeats an instant, a test clock: on a wall clock the fire's
  window ends at or before the fire (one grace before it, ADR-120), and a
  later swap's instant is after it. The in_advance swap's invoice starts at
  the swap instant, so it does not clash.
- **Upgrade:** a test-clock subscription already swapped at a fire's
  instant and not yet closed fails its close with
  `invoice_billing_period_taken`: void the threshold invoice if it is unpaid,
  and the close bills the whole window; otherwise delete the clock.

Tests: `TestCycleClose_InvoiceNumberCollision_FailsBillKeepsPeriod`,
`TestBilling_PeriodSlotTaken_FailsBillKeepsPeriod`,
`TestPlanSwap_InArrears_AtFireInstant_Refused` (and a swap in the same
microsecond), `TestPlanSwap_InAdvance_AtFireInstant_Succeeds`,
`TestThresholdFire_InvoiceNumberCollision_ReportsError`,
`TestThresholdFire_SiblingFireAtTheInsert_Skips`,
`TestBillOnePeriod_UniqueViolationFailsAndDoesNotAdvance`,
`TestThresholdSlotTaken`.

## Amendment 2026-11-10: the immediate cancel proves the same snapshot

The immediate cancel and dunning's cancel now run this compare-and-set too: `CancelAtomicWithBill`'s first statement matches the status, period start and `next_billing_at` the cancel priced its final invoice from, before its transaction opened. The scheduled mid-period cancel's statement adds the period to its `cancel_at` match. A moved period writes nothing, and the cancel plans again once ([ADR-139](139-cancel-prices-before-its-transaction.md)).

## Amendment 2026-11-25: no mid-period scheduled cancel

A cancel on a chosen date is removed, and with it the scheduled mid-period
cancel and its compare-and-set on `cancel_at` named in the amendment of
2026-11-10. A subscription scheduled to cancel at the period's end is
canceled by the cycle close, through `FireScheduledCancellationTx`.

## Amendment 2026-11-29: no period writer changes items

The immediate switch between monthly and yearly is removed
([ADR-056](056-atomic-cross-interval-plan-swap.md)), and so are the other
item changes that took effect in the middle of a period: a plan change now,
a quantity change, an added item and a removed item (migration 00254). The
swap was the one period writer that also changed items; it is gone, and
`subscription_period_moved` no longer occurs. The period writers are the
cycle close, the threshold fire's check, the immediate cancel and the
scheduled cancel the close fires.

The item writers that remain take the subscription row first, as the
2026-10-18 amendment decides: the create, the scheduled plan change, and
the close's apply of the changes due at its boundary. The apply locks only
the plans it moves items onto: the log of item changes, whose rows named the
plan an item left, is dropped. The tests named above for the swap and for
an added item are deleted with them.

## Amendment 2026-11-30: no threshold fire and no watermark re-read

Billing thresholds are removed (migration 00259). A period bills its usage
once: at its close, or at an immediate cancel. So the threshold fire and its
verify-only write (decision 3) are gone, and the period writers are the
cycle close, the immediate cancel and the scheduled cancel the close fires.
No invoice bills part of an open period, so no closer re-reads a threshold
watermark on its transaction: decision 4 and the re-read in decision 2's
order are gone. The compare-and-set itself is unchanged. Its sentinel
`ErrWatermarkMoved` is renamed `ErrPeriodMoved`, with the same meaning: the
period moved under the writer's snapshot. The threshold slot's index and its
code `invoice_threshold_cycle_taken` are dropped.

## Amendment 2026-11-30: the plan writers take the row first

A subscription holds one plan, in place of items (migration 00260). The
writers of the 2026-10-18 amendment are now the writers of the plan and its
scheduled change: the create, scheduling and canceling a plan change, and
the close's apply of the change due at its boundary. Each takes the
subscription row first. A plan change takes it in `LockForPlanChangeTx`,
with the customer-rules lock next, and checks the period and the meter
overlap again under it. The apply's first statement locks the row and
applies the change only if it is still due. Each writer then references one
plan, whose foreign-key check takes it `FOR KEY SHARE`, so no writer orders
several plans and `lockPlansTx` is gone. The code `item_changed` is gone:
the plan changes only when a close applies a scheduled change. A plan change
that finds the period ended under the lock is refused (`unbilled_period`).
One whose checks read the plan before a close applied a change keeps them:
the bill timing and currency it checked on the earlier plan were checked
against that plan's successor when the successor was scheduled.

## Amendment 2026-12-06: the close applies no plan change

Scheduled plan changes are removed (migration 00270): a subscription keeps its
plan. The close no longer applies a due change before it reads plans, so its
transaction holds only the compare-and-swap, the invoice number and the
invoice. A period an earlier release split between two plans still bills part
by part from `billing_intervals`.

## Amendment 2026-12-06: the close fires no scheduled cancel

A cancel scheduled for the period's end is removed (migration 00271): a
cancel takes effect at once. `FireScheduledCancellationTx` is gone, so the
period writers are the cycle close and the immediate cancel. Each still
starts with the compare-and-set.

## Amendment 2026-12-13: the compare-and-set checks the period end

`next_billing_at` is removed (migration 00308): on an active row it always
held the period end, and every writer set the two in one statement. The
snapshot is now `status`, `current_billing_period_start` and
`current_billing_period_end`, which compares what the old one compared.
The period start alone would not do: a close of a zero-length period
leaves it unchanged, and nothing forbids such a period.

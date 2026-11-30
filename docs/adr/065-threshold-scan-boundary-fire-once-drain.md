# ADR-065: Threshold-scan kernel — boundary-skip, fire-once probe, full drain

**Date:** 2026-07-02
**Status:** Superseded 2026-11-30: billing thresholds are removed (migration 00259), see the [amendment](#amendment-2026-11-30-superseded). Accepted 2026-07-02 (amended 2026-08-30 and 2026-10-23)

## Summary

**Superseded 2026-11-30:** billing thresholds are removed (migration 00259), and with them the threshold scan this record decides. Nothing below is in the code. It is kept as the record of what was decided.

The threshold scan checks each subscription's spend cap on every scheduler tick. Once the billing period has ended, it skips the subscription and leaves the whole period to the cycle close, so usage is never billed twice across the boundary. It checks for a threshold invoice already issued this cycle before doing any costly work, and it pages through every subscription with thresholds by id, so none is missed. A partial unique index stays the guarantee of one threshold invoice per cycle, and since [ADR-115](115-one-closer-for-the-billing-period.md) every fire and cycle close also locks the subscription and rechecks its period. Status: active, amended 2026-08-30.

## Context

Billing thresholds (spend caps) let an operator configure a subscription to
fire an **early-finalize invoice** mid-cycle once its running total crosses a
cap — `AmountGTE`, a per-item quantity cap, or a `max`/`last` variant. The
scheduler calls `Engine.ScanThresholds` on every tick (between the auto-charge
retry sweep and the natural-cycle scan); `scanOneThreshold` evaluates one
subscription, and `fireThreshold` emits the invoice. The clock-pinned catchup
path is the disjoint `ScanThresholdsForClock` (ADR-029 Phase 3).

The full-product audit (2026-07-02, finding cluster P1) found three defects in
this path, all in the class "the scan re-evaluates state it should have treated
as closed." They are independent but share one root cause: **`scanOneThreshold`
reasoned locally about a single tick and never enumerated what happens across
the period boundary, across a re-tick, or across a candidate set larger than one
page** (the money-path playbook's classes F "incomplete-set read", A
"exactly-once", G "liveness"). This ADR records the three decisions so a future
session does not re-litigate them, and so the deliberately-accepted semantic
loss (no `threshold_crossed` event for a boundary-observed crossing) is on the
record rather than discovered as a "bug" later.

## Decision

### 1. Boundary — SKIP, do not clamp-and-fire

Once `now` reaches `current_billing_period_end`, `scanOneThreshold` returns
without firing:

```go
if !now.Before(*sub.CurrentBillingPeriodEnd) {
    return false, nil
}
```

**Why this is the bug.** `fireThreshold` bills the window `[periodStart, now)`.
When a crossing is first *observed* on or after the boundary tick — scheduler
downtime spanning the boundary, or the crossing landing in the last inter-tick
window — `now` has already advanced past `periodEnd`, so the window spills into
the **next** period. The natural cycle close's dedup watermark
(`LatestThresholdPeriodEnd`) is scoped to *this* period's threshold invoices, so
the spilled usage is billed a second time at the next cycle close:
**double-billing across the boundary.**

**Why skip and not clamp.** Clamping the window to `[periodStart, periodEnd)`
would be money-correct, but it would route mid-period-swap and
scheduled-cancel subscriptions through `fireThreshold`'s crude path —
`fireThreshold` has no proration segmentation, no item-change handling, and no
terminal-cancel logic. The **same-tick natural cycle scan runs immediately
after** (scheduler step order: thresholds → cycle close, single goroutine) and
bills the whole elapsed period through the full-fidelity `billOnePeriod` path.
Deferring to it is strictly more correct than clamp-and-fire.

**Accepted semantic loss.** A crossing first observed on/after the boundary
emits **no** `subscription.threshold_crossed` event and no early-finalize
invoice — the operator-visible artifact is the cycle-close invoice instead. This
is acceptable: the threshold's *purpose* (bound in-cycle spend / trigger an
early charge) is moot once the cycle is closing anyway, and the money is billed
exactly once. We do not emit a synthetic event for the closed window.

### 2. Fire-once — probe before evaluate, index stays the correctness seam

Before the expensive evaluation, `scanOneThreshold` probes for an existing
threshold invoice this cycle and short-circuits:

```go
if _, err := e.invoices.LatestThresholdPeriodEnd(ctx, sub.TenantID, sub.ID, periodStart, *sub.CurrentBillingPeriodEnd); err == nil {
    return false, nil // already fired this cycle
} else if !errors.Is(err, errs.ErrNotFound) {
    return false, fmt.Errorf("probe threshold invoice for cycle: %w", err)
}
```

**Why this is the bug.** With `reset_billing_cycle=false` the cycle stays put
after a fire, so the crossed running total is still crossed on the next tick.
Pre-fix, the scan re-evaluated and re-fired **every tick**. Each doomed re-fire
ran `ApplyTaxToLineItems` (a *paid* Stripe Tax calculation) and
`NextInvoiceNumber` — which commits the counter increment in its own
transaction — **before** `CreateInvoiceWithLineItems` bounced off the partial
unique index (`idx_invoices_threshold_unique_per_cycle`, 0056). Result: a
permanent gap in the tenant's invoice-number sequence and a billable tax API
call on every tick until the period rolled — on the order of ~600 burned
numbers + paid calls per cycle for a busy scheduler.

**This probe is an optimization, not the exactly-once mechanism.** Two
concurrent scans can both pass it (check-then-act TOCTOU). The **partial unique
index remains the correctness seam**: the loser lands on `errs.ErrAlreadyExists`
and `fireThreshold` short-circuits, exactly as before. (2026-11-10: it
short-circuits only on the threshold slot or the period slot; any other
unique violation is an error. See the
[ADR-115 amendment](115-one-closer-for-the-billing-period.md#amendment-2026-11-10-the-cycle-close-has-no-catch-for-a-unique-violation).) The probe's job is to make
the *common* re-tick cost one indexed lookup instead of a preview aggregation +
tax call + burned number. Blind-scanning on a probe error would re-introduce the
exact burn the probe exists to prevent, so a non-`ErrNotFound` probe error
**fails loud** and retries next tick (playbook class E, no silent fallback).

### 3. Drain — cursor the whole candidate set, do not stop at one page

`ScanThresholds` and `ScanThresholdsForClock` cursor-drain the candidate set by
a strictly-increasing `id`:

```go
afterID := ""
for {
    candidates, err := e.subs.ListWithThresholds(ctx, livemode, afterID, batchSize)
    // ... scan each ...
    afterID = candidates[len(candidates)-1].ID
    if len(candidates) < batchSize { break } // short page = drained
}
```

**Why this is the bug.** Pre-fix the scan fetched a single
`ORDER BY s.id LIMIT batchSize` page per tick, with no cursor. A fired sub still
has thresholds configured, so `ListWithThresholds` always returns the *same*
first page — the candidate set **never drains**, and every subscription beyond
the first `batchSize` was **never scanned**. Spend caps were silently disabled
for the (batchSize+1)-th threshold subscription onward.

The `id` cursor (`AND s.id > $afterID ORDER BY s.id ASC`) makes the loop
**terminate by construction** — no max-pages belt-and-suspenders needed
(playbook: no belt-and-suspenders) — and it advances past a failing sub so one
bad row can neither wedge the scan nor cause a re-evaluation within the same
tick. The fire-once probe (decision 2) is what keeps a full drain affordable:
already-fired subs cost one indexed lookup, not a `previewWithWindow`
aggregation.

## Consequences

- A boundary-observed crossing produces no `threshold_crossed` event; the cycle
  invoice is the artifact. Documented; not a bug report.
- Threshold invoices are emitted at most once per `(sub, period_start)` by the
  index, and now *evaluated* at most once per cycle by the probe under normal
  (non-racing) operation.
- Every threshold subscription is scanned every tick regardless of fleet size.
- Test locks (mutation-verified): `TestScanThresholds_FireOnceProbe_NoReEvaluate`,
  `TestScanThresholds_DrainsPastBatchSize`, `TestScanOneThreshold_BoundarySkip`
  (unit), and `TestThresholdScan_Idempotent` extended with an invoice-number
  no-burn assertion on real Postgres.

## Follow-ups (out of scope for this ADR)

The `reset_billing_cycle=true` proration granularity, the `max`/`last` threshold
variants' interaction with cycle close, and the `$0`-threshold guard are a
separate change (audit cluster P1b) and will be recorded when they ship. This
ADR covers only the three kernel defects above.

## Amendment 2026-08-30 (ADR-115)

The boundary skip's justification above leans on "the same-tick natural cycle
scan runs immediately after (scheduler step order: thresholds → cycle close,
single goroutine)". That ordering no longer carries any correctness: since
ADR-115 every threshold fire and every cycle close proves the period snapshot
it read — status, period start, watermark — in the first statement of its own
transaction, under the subscription row lock, and the close re-reads the
threshold watermark inside that transaction. A fire and a close from any
goroutine, any replica, or an operator's `POST /v1/billing/run` can no longer
both bill the same window; whichever commits second writes nothing. The skip
stays as what it always also was: the optimization that keeps a
boundary-observed crossing on the full-fidelity `billOnePeriod` path. The
fire-once probe likewise stays a probe; the reset=false fire now takes the row
lock too (a verify-only `ClosePeriodTx`), so two concurrent fires serialize on
the row before the partial index ever sees the second.

## Amendment 2026-10-23 (ADR-066 amendment): the probe reads every status

The probe read the threshold watermark (first `LatestThresholdPeriodEnd`,
then `GetLatestThresholdInvoiceForCycle` for the ADR-066 heal), and so
skipped a voided or written-off threshold invoice. The partial unique index holds the
cycle's one slot whatever the status, so after a void or a write-off every
tick re-evaluated the crossing and ran a paid tax calculation before the
index refused the insert: the burn this decision exists to stop. The probe
now reads `GetThresholdInvoiceForCycleAnyStatus`, which is never a
watermark. Locked by `TestThresholdScan_FireOnceProbe_SeesWrittenOffAndVoided`.

## Amendment 2026-10-23 (ADR-066 amendment): every fire keeps the period

`reset_billing_cycle` is removed, so every fire is the `reset=false` case
"Why this is the bug" describes: the period stays put and the probe is what
stops a re-fire on the next tick. The follow-up's reset proration is moot.

## Amendment 2026-11-30: superseded

Billing thresholds are removed (migration 00259): the spend and usage
thresholds, the threshold scan, its fire-once probe, its drain and the
partial unique index that held one threshold invoice per period. A period
bills its usage once: at its close, or at an immediate cancel. Invoices
with `billing_reason` `threshold` that are already stored stay ordinary
invoices. A period still open at the upgrade that holds one is billed in
whole at its close
([upgrade note](../upgrades.md#migration-00259-billing-thresholds-are-removed)).

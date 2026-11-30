# ADR-066: Threshold money semantics — prorated reset base, atomic fire→reset, $0 auto-pay, max/last deferral

**Date:** 2026-07-02
**Status:** Superseded 2026-11-30: billing thresholds are removed (migration 00259), see the [amendment](#amendment-2026-11-30-superseded). Before that: Accepted (fixes 4/atomicity/6 shipped in P1b #339; fix 5 + the immediate-cancel watermark shipped in P1c; amended 2026-10-11 and 2026-10-23; `reset_billing_cycle` removed 2026-10-23, see [that amendment](#amendment-2026-10-23-reset_billing_cycle-is-removed); a fire bills usage only since 2026-10-23, see the [last amendment](#amendment-2026-10-23-a-fire-bills-usage-only)); superseded in part by [ADR-130](130-usage-prices-belong-to-the-plan.md) (decision 4's rule-bucket granularity, built in PR-2; the package clamp, removed in PR-3; the ladder seed key and the flat threshold window, not built yet); amended 2026-11-29: the plan swap's watermark read is removed, see the [amendment](#amendment-2026-11-29-no-plan-swap-reads-the-watermark)

**Superseded in part by [ADR-130](130-usage-prices-belong-to-the-plan.md)**, decided 2026-10-23. Until each part is built, this ADR describes the code. In decision 4, "granularity is the rule bucket, not the meter" goes, because a meter has one aggregation and `last_ever` is dropped (PR-2, built in #1376: a max or last meter's buckets are deferred, a sum or count meter's are not). In the 2026-10-11 amendment, the ladder seed keys on the price id instead of the resolved rule version. The ambiguous-config failure goes, because lines carry the price id the seed keys on (PR-4). The non-monotone package clamp goes, because a package always rounds up with no overage (PR-3, built in #1381: a slice that would be negative is an error, not a clamp). The threshold invoice prices each plan window instead of one flat window (PR-4). ADR-130 leaves the one-transaction fire, the $0 rule and the write-off amendment as they are. Removing `reset_billing_cycle=true` (and with it the prorated reset base) was a separate change, approved and made on 2026-10-23 ([amendment](#amendment-2026-10-23-reset_billing_cycle-is-removed)).

## Summary

**Superseded 2026-11-30:** billing thresholds are removed (migration 00259). No invoice bills part of an open period, so no closer reads a threshold watermark, no tier ladder continues across a fire, and nothing below is in the code. It is kept as the record of what was decided.

A usage threshold (a spend cap) bills an early invoice mid-period, and the cycle close and an immediate cancel skip what that invoice already billed. The period keeps its dates. The fire bills usage only: peak and last-value usage stays off it and is billed once at period end, and the base fee is billed by the period's own invoice (amended 2026-10-23; the fire billed the full in_arrears base before). Amended 2026-10-11: graduated and package tiers continue across the fire instead of restarting, so the whole period is priced on one ladder. A threshold or cycle invoice that totals $0 is marked paid at once. Amended 2026-10-23: a written-off threshold invoice keeps its window billed; only a void gives it back to the period's invoice. Removed 2026-10-23: `reset_billing_cycle`, which started a new period at the fire and billed a prorated base on it (decisions 1 and 2 describe it as it was). Status: active.

## Context

ADR-065 fixed the threshold-scan *kernel* (boundary-skip, fire-once probe,
cursor-drain). This ADR records the *money semantics* of the remaining
P1 defects, as decided by the build-time adversarial panel (three lenses:
money-correctness/accounting-identity, concurrency/crash/retry,
operator-semantics/industry-parity — all returned SHIP-WITH-FIXES and
materially amended the plan's §4.1 sketch; plan doc updated same-day).

## Decisions

### 1. reset=true fires bill a PRORATED in_arrears base (shipped, P1b)

*(Removed 2026-10-23 with `reset_billing_cycle`: a fire always keeps the period. See the [amendment](#amendment-2026-10-23-reset_billing_cycle-is-removed). Since the [next amendment](#amendment-2026-10-23-a-fire-bills-usage-only) a fire bills no base at all.)*

With `reset_billing_cycle=true` the fire re-anchors the cycle at the fire
instant, so the cycle close never true-ups the fired window's base — the
threshold invoice IS that window's base bill. It used to carry the FULL
month's base: a sub crossing 3×/month paid base 3×.

**The denominator is the plan's own full interval, never the current period
length.** The panel rejected the plan's sketched
`roundDays(periodEnd−periodStart)`: it violates the codebase's proration
invariant (`domain/subscription.go` — divide by the FULL cycle length),
over-bills re-anchored stubs (+43% at one observed point), mid-cycle-created
periods (up to ~2×), cross-interval items (~12× for a yearly-interval line on
a monthly-period sub), and divides by zero on a sub-day stub. The shipped
formula mirrors `emitBaseSegmentLine` per line:

```
fullCycleDays = roundDays(advanceBillingPeriod(periodStart, linePlan.BillingInterval, loc, anchorDay) − periodStart)
segDays       = roundDays(now − periodStart)          // capped at fullCycleDays
prorated      = RoundHalfToEven(base × qty × segDays, fullCycleDays)
```

The whole line triple is rewritten — description gains the standard
`(prorated X/Y days)` suffix and the unit amount is recomputed — so
`qty × unit == amount` on every render surface. The prorated amount feeds the
`amount_gte` running total (the invoice matches the cap comparison).
`reset=false` behavior is byte-identical (the cycle close bills the residual
and skips base behind the watermark — full base on the fire stays correct).

**Accepted conventions:** day granularity (a sub-day window prorates to a $0
base stub, matching the engine-wide `roundDays` convention); across N fires
the independently-rounded numerators may drift the cycle's total base by up
to ±1 day's base per fire boundary; `POST /v1/invoices/create_preview` is
untouched (public surface, and the reset=false close-path base-skip depends
on it) — a preview over a reset=true sub shows the full base while the fire
would bill prorated. Documented divergence, same shape as Stripe's upcoming-
invoice preview not modeling threshold fires.

### 2. Fire→reset is ONE transaction (shipped, P1b)

`fireThreshold` committed the invoice, then ran tax-commit / credits /
charge / events, and only then `UpdateBillingCycle` — with the failure arm
logging and returning success under a "next tick reconciles" comment that
was false: the fire-once probe finds the committed invoice and skips every
later tick, so a crash or transient failure between the writes stranded the
reset FOREVER. Under decision 1 that degrades to permanent base
under-billing (prorated base on the invoice, full base skip at close).

Now the insert and re-anchor commit atomically via the engine's `TxRunner`
seam (`postgres.DB.WithTenantTx`; both stores' `…Tx` variants already
existed). Failure rolls both back — the probe stays clear and the next tick
retries the whole fire. External calls stay post-commit (the tx never spans
network I/O — deliberate; see the batch-claim design discussion in ADR-065's
lineage). A missing TxRunner on a reset fire fails loudly; there is no
sequential fallback.

### 3. $0 invoices auto-mark paid, both writers + heal (shipped, P1b)

The zero-due MarkPaid gates in `fireThreshold` AND `billOnePeriod` required
`totalWithTax > 0`, stranding invoices born $0 (zero-priced usage lines
crossing a `usage_gte` cap; free-rated plans) as payment_pending forever —
never charged, never paid, permanently "awaiting payment" in the attention
queue. Both gates are now `creditApplyOK && status == finalized`. Stripe
parity verified by the panel: zero-amount invoices auto-mark paid with no
payment attempt; `invoice.paid` fires (consumers should read it as
"settled", not "money received"). Tax-pending and pause-collection drafts
remain excluded by the status gate.

**Heal-on-re-entry:** a crash between create and MarkPaid re-enters only
through the fire-once probe (threshold) or the ErrAlreadyExists branch
(cycle) — neither reached the gate again. Both paths now run an idempotent
`healStrandedZeroDue` (probe fetches the full row via
`GetLatestThresholdInvoiceForCycle`; the cycle branch via
`GetInvoiceForPeriod`, the exact billing-idempotency tuple). Best-effort by
design: a heal failure WARNs and leaves the operator-visible pending row
rather than blocking the cycle advance — stalling all future billing over a
$0 paid-mark is the worse trade.

(2026-11-10: the cycle branch is removed with the cycle close's catch, see
the [ADR-115 amendment](115-one-closer-for-the-billing-period.md#amendment-2026-11-10-the-cycle-close-has-no-catch-for-a-unique-violation);
the collector settles a $0 cycle invoice (ADR-116). The probe's heal stays.)

### 4. max/last split-billing (shipped, P1c)

Non-additive aggregations (`max`, `last_during_period`, `last_ever` — the
original plan forgot `last_ever`) cannot be split across a threshold fire and
a cycle close: `max[0,t1) + max[t1,end) ≥ max[0,end)`. Decisions, recorded
now so P1c implements against them without re-litigating:

- **Exclusion iff `reset=false`** (locked earlier): drop non-additive lines
  from the threshold invoice; the cycle close bills them full-period exactly
  once. Under `reset=true` they ride the fire (the re-anchored stub never
  gets a close for the pre-fire window — excluding would bill them by
  NOBODY).
- **Granularity is the RULE BUCKET, not the meter.** One meter can carry sum
  and max rules simultaneously (`meter_pricing_rules.aggregation_mode`);
  meter-level classification preserves the exact split-billing bug on mixed
  meters. AggregationMode gets plumbed onto PreviewLine.
- **The close-side clamp exemption keys on INVOICE GROUND TRUTH** — "the
  watermark threshold invoice carries no line for this bucket" — never on
  `sub.BillingThresholds.ResetBillingCycle` at close time: the flag is
  operator-mutable between fire and close (a PATCH flip would resurrect the
  billed-by-nobody gap), and a stranded pre-ADR-066 reset makes it a lie.
- **Panel question (a): max/last amounts count toward `amount_gte` iff
  `reset=false`.** Asymmetric on purpose. Under reset=false the cap measures
  committed spend (for the AI-infra segment, max-metered GPU concurrency can
  be MOST of the spend) and the probe guarantees at most one fire per cycle.
  Under reset=true, counting them creates a runaway refire loop — a steady
  peak re-materializes in every re-anchored window: cross → fire + card
  charge → re-anchor → cross again, one invoice per scheduler tick.
- **Panel question (b): a pure-max/last crossing SKIPS** (no invoice — the
  billable set after exclusion is empty), with a loudness floor: the
  empty-set guard sits before any invoice-number mint or paid tax call, and
  emits a once-per-(sub, period) audit/timeline artifact + deduped WARN, not
  tick-spam. Residual-subtraction was rejected by all three lenses:
  meaningless for `last` (a point-in-time read is not subtractable),
  over-bills `max` when the peak straddles the fire, and produces an invoice
  no auditor can recompute. PATCH-time steering (warn when configuring
  `amount_gte` on a pure-max/last sub) is deferred — cross-domain seam;
  trigger = first operator confusion report.

### 5. Named site-set discoveries (panel), disposition

- **Immediate-cancel final bill ignores the threshold watermark** — a second
  period-closer the original design missed: after a reset=false fire, an
  immediate cancel double-billed the pre-fire sum usage + base. FIXED in
  P1c: the watermark protocol (base skip + additive clamp + non-additive
  exemption) lives in one shared helper (`thresholdWatermark`) consumed by
  both `billOnePeriod` and the cancel path.
- **`{in_advance base × reset=true}` under-bills** one base slice per fire
  on anniversary subs (the re-anchored period's pre-existing-prepaid window
  is never re-billed; calendar subs snap back and are unaffected).
  Customer-favored, rare, pre-existing. DOCUMENTED, not fixed in-window;
  trigger to revisit = first DP configuring reset=true on in_advance plans.
  *(Ended 2026-10-23: `reset_billing_cycle` is removed, so no fire starts a
  period. See the [amendment](#amendment-2026-10-23-reset_billing_cycle-is-removed).)*

## Test locks (mutation- or fault-injection-verified)

Proration: `TestEvaluateThresholds_ResetProratesBase` (+ full-line-triple
assertions), `…_StubPeriodDenominator` (2333-vs-1633 seam),
`…_CrossIntervalDenominator` (10950-vs-900 seam),
`TestThresholdFire_ResetProratesBase_RealStore` (real preview path + persisted
lines + atomic re-anchor). Atomicity:
`TestThresholdFire_ResetAtomic_RollsBackOnAdvanceFailure` (real-PG rollback +
clean retry), `TestScanThresholds_ResetAdvanceFailure_IsLoud`,
`…_ResetWithoutTxRunner_FailsLoud`. $0: `TestFireThreshold_ZeroTotal_AutoPaid`,
`TestBillOnePeriod_ZeroTotal_AutoPaid`, both heal tests. The multi-fire
base-identity test (N prorated fires + close == exactly one base) needs
simulated time across re-anchors — lands with P1c's clock-driven suite.

## Amendment 2026-10-11: tiers continue across the fire (P21)

Under `reset=false` the fire bills `[periodStart, T)` and the close bills
`[T, periodEnd)`. Each side rated its slice from tier 0, so a graduated or
package rule restarted its ladder at the fire and the period overbilled. For
example, a ladder of 1,000 units at 10¢ then 2¢, with 700 units before the
fire and 600 after, billed $70 + $60. Pricing the whole period gives $70 +
$36. Stripe, OpenMeter (#4298 fixed the same bug), Lago and Kill Bill all keep
one ladder across a mid-period threshold invoice. Cycle resets
(`reset=true`) still restart tiers, as they restart the cycle.

**Correction (2026-10-23):** drop Kill Bill from that list: its core has no
threshold billing (no match for "threshold" in the non-test `invoice/` or
`usage/` code). OpenMeter's open-source collector turns progressive billing
off, so for OpenMeter this holds only when a mid-period invoice is
requested. Checked in Kill Bill `3548b02` and OpenMeter `f04b561f`
(`openmeter/billing/worker/collect/collect.go:89-99`), both 2026-10-22.

**Decision: marginal pricing per additive bucket, seeded from the fire.**
The closers (cycle close and immediate cancel, multi-dim and single-rule)
keep one ladder per bucket. The seed is the quantity on the fire's usage
line for the same (meter, resolved rating rule version). Each later slice
bills `max(0, F(quantity so far + q) − F billed so far)`, where the seed's
share is F(seed) recomputed under the rule.

- **Exact for graduated.** The fire and the close sum to F(total).
- **The seed amount is recomputed, never read from the line.** In
  tax-inclusive mode `ApplyTaxToLineItems` rewrites the line's AmountCents to
  the net amount. Subtracting that from a gross F would bill the fire's tax
  again (found by review: 20% inclusive VAT overbilled by exactly the fire's
  tax).
- **Flat rules keep per-slice pricing.** Flat pricing is linear, so the seed
  changes nothing. Leaving flat untouched keeps it exact, as it already was.
- **Nothing turns the ladder off** (amended 2026-10-22). A block usage cap
  used to. The fire was uncapped, and the close scaled its quantities by the
  cap and priced them from tier 0. Fire + close could then bill more than
  the usage cost (#973). The cap is cut, so every close after a fire
  continues the ladder.
- **Package pricing can be non-monotone.** Nothing checks
  `overage × size ≤ package price`, so a larger quantity can cost less. A
  slice is then clamped at 0, and the period bills max(F(fire), F(total)).
  Tracking the billed amount, not just quantity, lets a later slice in the
  same close recover the difference.
- **The key is the resolved version.** The close resolves the rule
  (`resolveRatedRule` at period start, as the fire does) and looks the seed
  up by the resolved id. A version published before the period opens leaves
  the binding on the old id while both invoices carry the new one, so a key
  on the binding would silently restart tiers.
- **Ambiguous configs fail loudly** (graduated and package only). Lines carry no pricing-rule id. So the
  seed lookup is ambiguous when two buckets of one meter resolve to the same
  version. That happens with the meter's default binding plus a pricing rule
  pinned to it, or with two pricing rules pinned to versions of one rule
  key. When that happens
  and the fire billed that version, the close returns an error naming the
  meter and version, and retries each tick. The check reads the
  configuration, not which buckets happen to have usage, because a bucket
  with no post-fire usage would otherwise hand its seed to another.
- **Non-additive buckets are unchanged.** Under `reset=false` the fire drops
  them (§4). Under `reset=true` the fire is outside the closer's window.
- **No fire, no change.** Disjoint windows of one meter in a cycle (an item
  removed and re-added) still rate each window from tier 0. Hardcount models the
  re-add as a separate item, and Stripe gives each item its own ladder.
  Changing that is a separate decision.

**Out of scope (registered):**
- Usage caps with thresholds: closed 2026-10-22, when the block usage cap
  was cut (#973).
- An authoring guard against the ambiguous configs.
- Package monotonicity validation.

## Amendment 2026-10-23: a write-off keeps the window billed

**The defect.** Under `reset=false` the fire bills the in_arrears base and
the additive usage of `[periodStart, fire)` (§4 keeps max and last-value
buckets off it; the close bills them full-period). Since #243 every reader of that watermark skipped a
threshold invoice in status `voided` **or `uncollectible`**. So after a
write-off, the period's next closer billed the window again from the
period start: the base and the pre-fire usage, a second time. A
written-off invoice can still be paid (`uncollectible → paid`: an offline
payment, or a card charge the webhook, the reconciler, the stale-hold
sweep or ADR-108 adoption settles late), and the credit applied to it
stays applied. Reproduced on real Postgres in three forms: write-off →
close → offline payment; → card settle; and credit applied before the
write-off with no payment at all. No operator mistake is needed: an unclear
charge parks the invoice, the attention banner advises a write-off, the
close re-bills, and the stale-hold sweep then finds the charge succeeded.

**Decision (Option A, product owner 2026-10-23).** The watermark counts
every threshold invoice except a voided one. A write-off ends collection,
not the sale (ADR-111: it "changes who PAID, not what was SOLD"; ADR-113:
"a write-off is the give-up assertion"), so its window stays billed. Only
a void, which can never be paid, gives the window back. Lago is the one
peer whose code shows the answer, and it agrees: progressive billing counts
`finalized` and `failed` invoices, so only a void re-bills
(`progressive_billed_amount.rb`, read 2026-10-23). Rejected: refusing the
late payment (breaks "never refuse to RECORD", leaves the credit form
unfixed) and refunding the overlap after the paid flip (most code, on the
paid chokepoint, undoing a re-bill that should not happen).

**Void timing (`reset=false`).** A void before the period's invoice is
built gives the window back to it. A void after that forgives the window:
the built invoice never changes (ADR-120), and nothing else bills it. The
operator bills it with a one-off invoice if wanted.
[Spend thresholds](https://github.com/gethardcount/hardcount/blob/dbb3ef918b9b6a904a748757f5d5763e25144dec/docs/concepts/invoices.md#spend-thresholds-an-invoice-made-early)
says so.

**`reset=true` is unchanged.** *(Removed later on 2026-10-23 with the
option itself; the test named here went with it.)* The fire starts a new
period at the fire instant, so the threshold invoice is outside every later watermark window
and no later invoice bills `[periodStart, fire)`: a write-off keeps it
billed, and a void at any time forgives it. Locked by
`TestThresholdResetTrue_VoidOrWriteOff_CloseBillsOnlyTheNewPeriod`. The
dashboard's void and write-off dialogs do not know the setting the fire
ran under or whether the period's invoice is built, so they carry one line
true in every case ("After a void, its charges may not be billed on any
other invoice"; "The charges on this spend-threshold invoice will not be
billed again. Voiding it later can change that"), and the runbook gives
each case.

**A void racing a closer lands before or after it.** The closers read the
watermark after their tx locked the subscription row, but before this
amendment nothing locked the threshold invoice, and `Void` never takes the
subscription lock. A void committing after the read and before the
closer's commit was billed by neither: it came first, yet the closer
committed the residual it had planned. Reproduced for the cycle close (its
in-tx re-read), the immediate cancel (which read on its own connection)
and the cross-interval swap. `GetLatestThresholdInvoiceForCycleTx` now
holds the threshold invoice `FOR KEY SHARE` until the closer's tx ends, and
the immediate cancel reads on its tx (`loadThresholdWatermarkTx`). `Void`
locks the invoice `FOR UPDATE`, which conflicts with it. A void that
arrives after the read waits for the commit and lands after the period's
invoice (forgiven). A void that holds the row at the read is waited for;
Postgres re-checks the row after it commits, a voided row no longer
matches, and the closer bills the window (the cycle close through the
`ErrWatermarkMoved` re-plan). A write-off also waits; it does not change
the watermark. On the immediate cancel and the cross-interval swap the
lock is held across the tax provider call that follows in the same tx, so
a void, write-off, charge claim or payment failure on that invoice waits
for that call too.

> **2026-11-10 ([ADR-139](139-cancel-prices-before-its-transaction.md)):** the immediate cancel and the scheduled mid-period cancel now read the watermark before their transaction, then read it again on it, after the compare-and-set, `FOR KEY SHARE` (`writePlanned`). A fire or a void in between plans the cancel again; a void after the re-read waits and is forgiven. Their lock is no longer held across the tax call. The cross-interval swap is unchanged.

Payments do not wait for this lock. Every paid flip (card settle, offline payment,
credit note, zero-due settle) locks the invoice `FOR NO KEY UPDATE`, which
`FOR KEY SHARE` does not conflict with. This matters because a paid flip
can need the subscription row while it holds the invoice: it lifts a
dunning pause set for that invoice (`ReleaseDunningPauseTx`), and
`LockDunningPauseTx` takes the subscription first only for a pause already
committed when it reads. A `SetDunningPause` that holds the invoice at that
read and commits after it leaves the payment holding the invoice and
waiting for the subscription. With `FOR SHARE` here, a closer holding the
subscription then waited for the payment, and Postgres failed one of them
(40P01; `TestThresholdPayment_vs_Close_DunningPauseInFlight`). Writers that
lock the invoice `FOR UPDATE` (void, write-off, charge claims, payment
failures) take no subscription lock in that transaction, except the
cancel's and swap's own prebill void, which already holds it. Test-clock
teardown is the exception: it deletes the clock's invoices before its
subscriptions, so a teardown overlapping a closer on that clock now fails
one side with a deadlock error (40P01) where it could fail the teardown on
a foreign key. Simulation data only; a retry succeeds. The live balance,
the preview and the after_close classifier read without a lock: they
display or flag, and never write an invoice.

**One predicate.** `thresholdBillsWindow` (`status <> 'voided'`,
`invoice/postgres.go`) is the only copy. Its readers, all checked:

| Reader | Effect |
|---|---|
| cycle close build (`buildLineItems`) and its in-tx re-read (`commitPeriodClose`) | bills only the residual after a write-off; a void committed before the re-read moves the watermark, so the close re-plans and bills the window; the re-read holds the row `FOR KEY SHARE` |
| immediate cancel (`priceFinalOnCancel`, re-checked in `writePlanned`) | same; read on its own connection while it is priced, then again on the cancel's tx `FOR KEY SHARE` (2026-11-10, [ADR-139](139-cancel-prices-before-its-transaction.md)) |
| cross-interval swap (`BillOnPlanSwapTx`) | same, read on the swap's tx `FOR KEY SHARE` |
| swap re-anchor guard (`ThresholdBilledThroughTx`) | still refuses to re-anchor below a written-off fire; first `FOR KEY SHARE` read of the swap's tx |
| operator preview, live balance | agree with the close |
| after_close classifier (`ThresholdWatermarks`, #1350) | see below |

`LatestThresholdPeriodEnd` had no production caller and carried a third
copy of the predicate; it is removed.

**The after_close classifier.** `billedThrough` now falls back only on a
void, and a void is final (one threshold invoice per cycle). `paidThrough`
is unchanged. An event before a written-off invoice's end stays
`Unsettled` (not flagged; `pending_threshold_invoice` on a held release),
because that invoice can still be voided. If it is never voided, the event
is billed nowhere and was not flagged: a missed flag, never a wrong one,
as #1350 accepts. The edge #1350's review noted (the watermark going back
on a write-off and forward on a later payment) no longer exists.

**The fire-once probe (ADR-065 §2) reads every status.** The partial
unique index holds the cycle's one threshold slot whatever the status, so
after a void (or, before this change, a write-off) the probe found nothing,
and every tick re-evaluated the crossing and ran a paid tax calculation
before the index refused the insert. The probe now uses
`GetThresholdInvoiceForCycleAnyStatus`; it is never a watermark. After a
void under `reset=false` the cap does not fire again this cycle, as before
(the index already refused it); the period's invoice bills the window.

**`recovery_superseded` is removed.** It warned that a payment on a
written-off threshold invoice would double-collect. That is no longer true,
so the `RecoveryWarning.code` value is gone (pre-launch; ADR-110's table
row and "Still deferred" item are closed).

**Read-side alarm.** hardcount-doctor's
`usage_billed_once_per_customer_meter_window` now counts a written-off
invoice as live (as `idx_invoices_billing_idempotency` already did). A
cycle invoice billing a written-off threshold window again is flagged,
which is how any double billed before this change shows up.

**Investigated, unchanged: the in_advance funding lookups.**
`FindBaseInvoiceForPeriod` and `FindFundingInvoicesForPeriod` also skip
`uncollectible`, but they ask a different question: is there a
collectible charge to relieve (cancel, swap, downgrade credit) or to gate
an upgrade on. They never decide what is billed twice. A relief draft on a
written-off invoice would be voided as an orphan before it issued
(`creditnote` `holdIssue`), so skipping it is right. Two edges remain,
neither a double charge, both registered: an upgrade over a written-off
base issues no proration charge for the rest of the period (the
"no base invoice yet" branch); and a customer who cancels mid-period and
later pays the written-off base gets no relief for the unused time.
*(Changed 2026-10-23: both lookups now keep a written-off invoice, as
billed but unpaid, so both edges are closed. See the
[ADR-050 amendment](050-unpaid-source-proration-policy.md#amendment-2026-10-23-a-written-off-invoice-is-unpaid).)*

**Not changed: Stripe Checkout on a write-off.** A write-off closes
Hardcount's Checkout claim but does not expire the session at Stripe; only a
void calls `StopCollection`. Under this decision a payment through a page
the customer still has open settles the invoice once and cleanly, so it
is hygiene, not part of this fix. Separate follow-up.
*(Changed 2026-10-23: a write-off now expires the invoice's open Checkout
sessions at Stripe, the same call and handling a void uses, without the
PaymentIntent cancel.)*

**Upgrade note.** At deploy, an open cycle whose threshold invoice is
written off no longer re-bills that window at its close. An operator who
wrote a threshold invoice off to have the usage billed again voids it
instead, before the period's invoice is built.

**Tests** (each red on the code before this change):
`TestThresholdWriteOff_CloseBillsOnlyTheResidual` (offline payment, card
settle, credit; real server over HTTP),
`TestThresholdWriteOff_ImmediateCancelBillsOnlyTheResidual`,
`TestThresholdWriteOff_CrossIntervalSwapBillsOnlyTheResidual`,
`TestThresholdBilledThroughTx_WriteOffKeepsVoidDrops`,
`TestThresholdScan_FireOnceProbe_SeesWrittenOffAndVoided`,
`TestThresholdWatermarkReads_WriteOffKeepsWindow` (per status, per read),
`TestUsageAfterClose_HeldReleaseUnderWrittenOffThresholdInvoice`,
`TestUsageAfterClose_ThresholdWatermark_Unpaid` (write-off case now 5c),
the doctor's seeded `doc_wo`/`doc_vd` pair and
`TestRecoveryWarnsOnOfflinePayment`. The race, each red before the row
lock: `TestThresholdVoid_vs_Close_VoidAfterReRead`,
`TestThresholdVoid_vs_ImmediateCancel_VoidAfterRead`,
`TestThresholdVoid_vs_PlanSwap_VoidAfterRead`. Controls that must not
change: `TestThresholdWriteOff_VoidStillReopensTheWindow` (void, and
write-off then void, still re-bill), `TestThresholdVoid_vs_Close_VoidInFlight`,
`TestThresholdVoid_vs_Close_VoidHoldsTheRow` (the void holds the row at the
re-read; the close waits and bills the window),
`TestThresholdPayment_vs_Close_PaymentAfterReRead` (a payment after the
re-read waits, no deadlock, the close bills the residual), and the
`reset=true` test above.

## Amendment 2026-10-23: `reset_billing_cycle` is removed

A spend threshold always keeps the billing period. The option to start a
new period at each fire is removed from the API, the dashboard and the
database (migration 00205), approved by the product owner on 2026-10-23.
Only Stripe has it; no open-source peer does.

**The under-bill this ends.** §5's `{in_advance base × reset=true}`: on an
anniversary subscription the fire started a period at the fire instant,
the prepaid base covered it only to the old period's end, and the
re-anchored period's close prepaid from its own end. The stretch between
was billed by no invoice, once per fire. Reproduced on real Postgres before
the removal: a sub starting April 1 on a 3000c in_advance base, a fire on
April 20, closes through June. 6000c of base was billed where 9000c was
owed, and May 1-20 was on no invoice. Locked by
`TestThresholdInAdvanceBase_FireThenCloseBillsEveryMonth`: the API now
refuses the option with 422, and the same scenario bills April, May and
June in full.

**What goes with it.** Decision 1 (the prorated base on a reset fire); the
re-anchor arm of decision 2 (the fire keeps its one transaction, opened by
the verify-only period CAS of ADR-115); the reset halves of decision 4 (a
max or last bucket rode the fire and did not count toward the cap); and the
`reset=true` paragraph of the write-off amendment. Everything this ADR
says about `reset=false` is now what every fire does, except the base fee:
see the [next amendment](#amendment-2026-10-23-a-fire-bills-usage-only).

**Keep-anchor results do not change.** `TestThresholdKeepAnchor_InvoicesUnchanged`
compares every invoice and line of four keep-anchor cases (an in_arrears
base with sum and max meters closed by the cycle and by an immediate
cancel, an in_advance base, an item threshold) with a golden file written
on the code before the removal.

**Tests.** Removed with the path: `TestEvaluateThresholds_ResetProratesBase`
and its three denominator tests, `TestThresholdFire_ResetProratesBase_RealStore`,
`TestFireThreshold_ResetTrue_MaxRides_ButExcludedFromCap` and
`TestThresholdResetTrue_VoidOrWriteOff_CloseBillsOnlyTheNewPeriod`.
Converted to the keep-anchor fire:
`TestThresholdFire_ResetAtomic_RollsBackOnAdvanceFailure` is now
`TestThresholdFire_Atomic_RollsBackOnInsertFailure`, and
`TestScanThresholds_ResetAdvanceFailure_IsLoud` is now
`TestScanThresholds_PeriodCASFailure_IsLoud`.

**Data.** There is no upgrade from Velox, Hardcount's old name: not from
0.8.x, and since the rename not from a build of `main` either. When this
was written, an install that ran a build of `main` from the switch to goose
(#1198) on could upgrade, and those builds accepted
`reset_billing_cycle: true`. The migration drops the column; it
does not refuse. The value was configuration read only
when a threshold fired, so no issued invoice changes, and keep-anchor is a
true value for every such subscription from its next fire on. Its open
period stays consistent: a fire that had re-anchored it left no threshold
invoice in the new period, so the next fire or close bills it as any
keep-anchor period. One gap stays: on an anniversary subscription with an
in_advance base, a fire before the upgrade that started its current period
left §5's slice unbilled (a fire on April 20 in an April period: May 1 to
20). The migration does not move the period, so that period's close still
bills from its own end. Seen in the code, not reproduced: the old fire
cannot run on this code. The CHANGELOG has the query that lists such
subscriptions before upgrading and says to bill the slice with a one-off
invoice if wanted.

## Amendment 2026-10-23: a fire bills usage only

**The defect.** A fire billed the full in_arrears base for the period, and
the period's closer skipped the base behind the watermark. The cycle close
then billed the base once, but an immediate cancel billed none, so a
cancel after a fire charged the whole period's base. Reproduced on real
Postgres: a 3000c in_arrears base from April 1, a fire on April 20, an
immediate cancel on April 25. The same cancel with no threshold bills 24 of
30 days, 2400c; with the fire the customer paid 3000c. The same skip left
an item added after the fire without its partial base (decision 5's
"known imprecision").

**Decision.** A threshold counts and bills usage only. The base fee, in
advance or in arrears, never rides the fire and never counts toward
`amount_gte`; it is billed as with no fire. An in_arrears base: the full
base at the close, the used days on an immediate cancel, per segment after
a plan or item change. An in_advance base stays on the invoice that billed
the period in advance. Lago's progressive billing also
counts usage-based charges billed in arrears toward its threshold and
invoices the period's usage (docs.getlago.com, read 2026-10-23). An
in_advance base was already left out of both. Rejected: prorating the base
on the fire and billing the rest at the close (two roundings that need not add up to the base, and a residual base
per segment), and crediting the unused base on cancel (a credit note for a
charge that need not have been made).

**What changes for operators.** An `amount_gte` that counted the base is
reached later, by the base fee. A cap below the base no longer fires on the
first scan of every period with the base alone. The threshold invoice is
smaller by the base, and the period's invoice larger by it.

**A fire made before this change** carries the full in_arrears base. The
closers skip the base when the threshold invoice has a base line
(`thresholdWatermark.billedBase`), keyed on the invoice like the §4
exemption, so a period open across the upgrade bills its base once.

**Tests.** `TestThresholdInArrearsBase_FireThenCancelBillsTheUsedDays`
(red before: 3000c against 2400c),
`TestThresholdInArrearsBase_FireThenCloseBillsTheBaseOnClose`,
`TestThresholdInArrearsBase_LegacyFireWithBase_BilledOnce`,
`TestEvaluateThresholds_InArrearsBaseExcluded`,
`TestEvaluateThresholds_InArrearsBaseAloneDoesNotCross` and
`TestCycleClose_AfterLegacyThresholdFireWithBase_SkipsBase`.
`TestThresholdKeepAnchor_InvoicesUnchanged`'s golden file was rewritten on
purpose: the threshold invoices lost their base line, the close and the
cancel gained it, and every usage line stayed the same.

## Amendment 2026-11-29: no plan swap reads the watermark

The immediate switch between monthly and yearly is removed
([ADR-056](056-atomic-cross-interval-plan-swap.md)), and with it the swap's
guard against re-anchoring the period below a threshold invoice
(`ThresholdBilledThroughTx`). A written-off threshold invoice still counts as
having billed its window for the readers that remain: the cycle close and
the cancel. `TestThresholdWriteOff_CrossIntervalSwapBillsOnlyTheResidual`
and `TestThresholdBilledThroughTx_WriteOffKeepsVoidDrops` are deleted.

## Amendment 2026-11-30: superseded

Billing thresholds are removed (migration 00259), and with them every
decision here: the fire, the watermark the closers clamped to, the max and
last deferral, the tier ladder across a fire, and the write-off and void
rules for a threshold invoice's window. A period bills its usage once: at
its close, or at an immediate cancel. Invoices with `billing_reason`
`threshold` that are already stored stay ordinary invoices: they can be
paid, written off, voided or credited like any other. A period still open
at the upgrade that holds one is billed in whole at its close
([upgrade note](../upgrades.md#migration-00259-billing-thresholds-are-removed)).
A $0 invoice is still marked paid with no charge attempt, by the one
collector ([ADR-116](116-collection-intent-at-finalize-one-collector.md)).

# ADR-012: Day-Grade Calendar Billing & Period Boundary Snapping

**Date:** 2026-05-01
**Status:** Accepted (amended 2026-07-26, 2026-10-22, 2026-11-29, 2026-11-30, and again 2026-11-30: a subscription holds one plan; amended 2026-12-06: no base fee to prorate; amended 2026-12-06: no anniversary billing; amended 2026-12-07: a customer has one plan; amended 2026-12-08: a floor counts the meters the other subscription billed; amended 2026-12-09: until it stopped billing them; amended 2026-12-14: a plan bills usage from the instant it starts, and the floors are gone)

## Status
Accepted

## Date
2026-05-01

## Summary

Billing period boundaries snap to midnight in the tenant timezone, so a subscription started at any time of day is billed for that whole day. Proration counts whole days and rounds hour counts, so a daylight-saving shift cannot add or lose a day. Amended 2026-07-26: an item added on the period's first day (in that timezone) is billed for the full period. Mid-period change proration also uses a whole-day ratio ([ADR-042](042-tax-rate-decimal-precision.md)), and the timezone is the org billing timezone ([ADR-077](077-org-level-billing-timezone.md)). Amended 2026-10-22: the snap applies to base fees; a usage window starts no earlier than the trial end or another subscription's end on the meter. Amended 2026-12-08: that end counts only for the meters the other subscription billed. Amended 2026-12-14: a plan bills usage from the instant it starts, not from midnight; its first period still runs from midnight, and the floors are gone. Status: active, amended.

## Context

A subscription started on create at `May 1, 2026 14:00 IST`, with
calendar-monthly billing, was producing an invoice with "prorated
30/31 days" — even though the dashboard's "Period" column displayed
the full month `May 1 → Jun 1`. The math and the UI disagreed because
they were anchored on different precisions:

- **UI**: rendered `period_start` and `period_end` as date-only.
- **Math**: `internal/billing/engine.go` computed
  `periodDays := int(periodEnd.Sub(periodStart).Hours() / 24)`. A
  14:00-on-the-1st creation produced `periodEnd - periodStart =
  30d 10h`, truncated to 30 by `int()`.

The root cause was upstream in `internal/subscription/service.go`,
which set `period_start = now` (the exact creation timestamp) for
calendar billing instead of snapping to a day boundary.

This bites at two layers:

1. **First-day billing**: a sub created at any wall-clock time on day
   N gets billed for fewer days than a sub created at midnight.
2. **DST transitions**: on a DST spring-forward, the 31-day period
   from Mar 1 → Apr 1 spans only `31d - 1h = 743h`, which
   `int(743/24) = 30`. The opposite happens on fall-back.

## Decision

### Period boundaries snap to start-of-day in tenant TZ

`internal/subscription/service.go` snaps both `period_start` and
`period_end` to `00:00:00` in the tenant's configured timezone (read
via a new `SettingsReader` interface, ADR-010-aligned with the
dashboard's `@/lib/dates` helpers). Stored as UTC.

- **Calendar billing**: `period_start = beginningOfDayInTenantTZ(now)`,
  `period_end = beginningOfMonthInTenantTZ(next month)`. A sub created
  at any time on May 1 is billed for the full month of May.
- **Anniversary billing**: `period_start = beginningOfDayInTenantTZ(now)`,
  `period_end = period_start + 1 month`.
- **Trial**: trial-end snaps the same way before the first paid
  period anchors against it.
- **`Activate` path**: same snap when the sub had no period set yet.

When the tenant timezone is unset or unreadable, falls back to UTC.
When the `SettingsReader` is not wired (e.g. unit tests), also UTC.

### Proration math counts whole days, DST-robust

`internal/billing/engine.go` uses `int(math.Round(d.Hours() / 24))`
instead of `int(d.Hours() / 24)`:

- With both endpoints snapped to `00:00`, a non-DST period produces
  an exact day-multiple — `Round` is a no-op.
- A period crossing a DST boundary produces `±1h` drift —
  `Round` absorbs it (e.g. `Round(743/24) = 31`, `Round(745/24) =
  31`). Truncation would silently miscount.

### Days are inclusive of the start day

A sub starting on May 12 sees `period_start = May 12 00:00`,
`period_end = Jun 1 00:00` → `Jun 1 - May 12 = 20 days` →
prorated `20/31 days`. The customer is billed for the full day of
May 12 even if the sub was created at 23:59. This matches **Lago**'s
calendar-day model (`22 days × $50 / 31 = $35.48` from their docs)
and **Chargebee**'s day-based billing mode.

### UI explains the math one hover away

`web-v2/src/pages/InvoiceDetail.tsx` renders proration line items
with a tooltip on the description. Surfaces "Subscription started
mid-cycle. Charge covers N of M days. Period boundaries snap to
start-of-day in tenant timezone (signup day inclusive)" — keeps the
description string itself tight while making the *why* discoverable.

## Industry references

| Platform | Default behaviour |
|---|---|
| **Chargebee** (day-based mode) | Snaps to `00:00:00.000` start, `23:59:59.999` end. |
| **Lago** | Calendar-day count, signup day inclusive. `22 days/31 × $50 = $35.48`. |
| **Recurly** | Day-based, standard proration. |
| **Stripe** | Default: timestamp-precise to the second. Operators with edge cases configure a "custom proration script" picking a rounding interval (`hour`/`day`/`week`/`month`). |

Hardcount's choice is the **Chargebee/Lago/Recurly default**, the
operator-friendly model. Stripe's timestamp-precise default is more
"correct" mathematically but produces exactly the kind of UI/math
disagreement that surfaced in the screenshot review. We adopt the
Chargebee shape and defer Stripe-style configurable rounding to a
future ADR if a tenant needs hour- or second-grade.

## Consequences

### Migration & backwards-compat

Hardcount is pre-launch (single tenant, no design partners). Existing
subs that pre-date this change keep their hour-precise period
boundaries until the next billing cycle, when snapped boundaries
take over. No backfill needed.

### Plan-change proration (mid-cycle)

A mid-period change is prorated in whole days, rounded at the change
instant. An in-advance change counts the days from the change to the period
end, rounded to whole days (`daysLeftInPeriod` in
`internal/subscription/handler.go`). An in-arrears base fee is billed per
segment at the period close: a segment's days are its two boundaries
rounded to whole days from the period start, then subtracted
(`emitBaseSegmentLine` in `internal/billing/engine.go`). So a period's
segments always add up to the period. Rounding each segment on its own
could bill 29 or 31 days of a 30-day period (#1274, fixed 2026-10-28). An
immediate cancel's final invoice uses the same rule. The two rules round
from different ends of the period, so for the same change instant they can
count one day apart: at an exact half day, or in a period that crosses a
daylight-saving change in the tenant's timezone.

### Tests

- `TestPeriod_DayGradeSnap` (new) pins the snap behaviour for
  calendar + anniversary + UTC fallback.
- `TestRunCycle_SkipsPendingChangeNotYetDue` (pre-existing) fails
  for an unrelated reason (date-hardcoded `2026-05-01` that today's
  calendar caught up to). Not regressed by this change.

### Future enhancements (deferred)

- Stripe-style configurable `proration_unit` per plan
  (`day` / `hour` / `second`).
- Per-plan `proration_behavior` (`prorate` / `none` / `credit_only`)
  to match Stripe's three-mode knob.
- Half-day inclusive at end (operator-confirmed credit on cancel
  mid-day).

## Amendment (2026-07-26): the segment-aware regression and the day-grade 'add' clamp

Segment-aware billing (2026-05-19, `itemBaseSegments`) silently
regressed this ADR's core guarantee. The `subscription_item_changes`
trigger (migrations 0029/0129) stamps every item INSERT with an `add`
row at the RAW creation instant, and because this ADR snaps the first
period start BACKWARD to the signup day's midnight, that row lands
strictly inside the cycle-close window (`changed_at > period_start`).
The segment walk read it as a mid-period add and re-prorated a full
first period — "prorated 30/31 days" on a full month, the exact
symptom in this ADR's Context. Found live on FLOW I1 (invoice
NIM-000247, $28.06 instead of $29). The in_advance day-1 path
(`buildOnCreateInvoice`) reads only the snapped period bounds and was
never affected — so the two cadences disagreed about the same period.

**Fix**: `itemBaseSegments` clamps a first-in-window `add` whose
`changed_at` falls on the period-start **calendar day (tenant TZ)** to
`period_start` itself. The predicate is day-grade policy, not
creation-row identification — no exact creation-vs-AddItem marker
exists in the schema, and none is needed: an add on the period's first
day owes the whole period regardless of which flow inserted it. The
clamp targets `period_start` itself (never `beginningOfDay`) so
threshold-reset and org-TZ-seam (ADR-091) periods that legitimately
start mid-day stay safe. The AddItem handler's in_advance immediate
proration clamps the same way (`remainingDays = totalDays` on a
period-start-day add) so both cadences charge the full period.

**Deliberate consequences**:

- A first-period immediate cancel bills from `period_start` (signup
  day counts whole) — a same-day create-then-cancel now bills 1
  day-grade day where it previously billed $0 for a consumed day.
  This also makes the in_arrears cancel amount agree with the
  in_advance cancel-credit twin (both net 1 elapsed day).
- First-invoice usage windows start at `period_start`, so signup-day
  events ingested before the creation instant (explicit past
  timestamps / backfill) now bill; base and usage line periods equal
  the invoice period on every surface.
- An operator AddItem landing on a RENEWAL period's first tenant-TZ
  day bills the full period. **Asymmetry, on purpose**: only `add`
  rows clamp — plan/quantity/remove changes keep timestamp-precise
  numerators per this ADR's "Plan-change proration" consequence.
  Mid-period adds (day 2+) keep instant boundaries (FLOW B20 pin).

**Accepted edges** (documented, not coded around):

- Same-day cancel→recreate on the same meter bills up to one day of
  base twice (when the cancel was post-noon): the predecessor's final
  invoice billed through the cancel instant and the successor's
  day-grade base re-covers the day. The morning's *usage* is no longer
  billed twice (amendment 2026-10-22, below).
- An org-TZ change between signup and first close can shift the
  calendar-day comparison so the clamp misses and that one sub still
  bills 30/31 (under-bill, ~1/31) — ADR-091 seam class, picked up by
  the deferred billing/display TZ decouple (ADR-092).

## Amendment (2026-10-22): one usage window for every closer

The snap is right for base fees and wrong for usage. Usage is
aggregated per customer and meter, with no subscription key. A window
that opens at midnight therefore reaches usage that is not this
subscription's to bill:

- **B2: trial hours.** The first paid period starts at midnight of the
  trial-end day (`firstPeriodAfterTrial`). A trial that ends at 18:00
  billed the usage from 00:00 to 18:00, which is trial usage. The same
  happens after End trial (`trial_end_at` = the instant it ended) and
  after Extend trial.
- **B4: same-day cancel and recreate.** The predecessor's final invoice
  billed the usage up to its cancel. The successor's period starts at
  midnight of the same day, so its close billed that usage again. The
  product tells operators to cancel and recreate in several places, so
  this is a real trigger, not a rare edge.

**Decision.** Every closer starts a meter's usage window at one floor,
`usageFloors`. The closers that bill by segment build the window with
one function, `meterUsageIntervals`. A window starts at the latest of:

1. its segment start, which is the period start for an item there from
   the start of the period (this ADR);
2. the subscription's trial end;
3. the latest instant, strictly inside the window, at which **another**
   subscription of the customer stopped covering the meter. That is
   where a billing interval on a plan carrying the meter ended (cancel,
   scheduled cancel, item removal, plan swap away). For a trial that
   never activated, it is the cancel (a trial writes no interval);
4. the threshold watermark, which still clamps only the window that
   additive buckets bill from (ADR-066 §4).

It ends at the earliest of the period end and the cancel instant, as
before. The closers that bill by segment are the cycle close, the
immediate and scheduled cancel, the cross-interval swap (ADR-056), the
operator preview and the live credit estimate. The threshold fire, its
item-threshold count and create_preview with a custom window do not
bill by segment. They rate one flat window per meter on the current
items, `[floor, through)`, where `through` is one invoice grace before the
scan (ADR-120 amendment 2026-11-10) and the floor is the same
`usageFloors` start taken over the whole period up to the scan. The fire's usage lines are stamped with
the floored start. Rules stay pinned at the period start (ADR-070).

**Why "strictly inside" is enough.** A customer has one active
subscription at a time (amendment of 2026-12-07), so two live
subscriptions of one customer never share a meter. So another
subscription's coverage of the meter that ends inside this window
ended before this subscription took the meter. The only overlap is
the day-grade backdating, and the floor removes exactly that. The
rule is asymmetric on purpose: a later subscription's coverage always
ends after an earlier one's segment window ends, so it never moves the
earlier window. The predecessor keeps its morning. In the segment
closers, chains of removal, recreate and re-add partition the same way.
The flat window of the threshold fire has one window per meter, so
this holds there only while the subscription covered the meter in one
stretch (see the residual edges below).

**Unchanged.** Base fees and the `billing_intervals` writers keep the
day-grade starts. The trial-end day's base stays whole, and up to one
day of base on a same-day recreate stays accepted (above): this
amendment changes usage only. The customer usage report
(`internal/usage/customer_usage.go`) is a usage report, not an invoice,
and is not changed.

**Read-side alarm.** The doctor check that looks for one usage instant
on two live invoices is now scoped per customer, not per subscription
(`usage_billed_once_per_customer_meter_window`; it was
`usage_billed_once_per_subscription_meter_window`, ADR-115). Scoped per
subscription it could not see this double bill. Two lines of one
subscription are still paired only within one rating-rule bucket (the
ADR-066 §4 deferred max bucket overlaps the sum bucket by design). Two
lines of different subscriptions are paired across buckets: each
subscription pins its rules at its own period start, so a rule
published between the two gives them different versions for the same
events.

**Residual edges, accepted.** Each needs several changes to one
customer's subscriptions inside one period; revisit if one is seen.

- **One instant, not a cut.** The floor is a single instant, not a cut
  of every other subscription's interval. Say an older subscription
  covered the meter only for a stretch that began after midnight (an
  item added mid-period and removed the same day). A subscription
  created later that day then starts at the end of that stretch, and
  does not bill the start-day usage before the stretch. That needs an
  add and a remove on another subscription and a recreate, all on one
  day.
- **The fire's flat window after a meter round trip.** Subscription A
  removes meter M at 10:00 on day 5. B takes M at 11:00 and is
  canceled at 12:00. A adds M back on day 6. A threshold fire on A on
  day 20 opens M's window at 12:00 on day 5. A's own M usage before
  10:00 on day 5 is then on no invoice, because the cycle close clamps
  it away at the fire's watermark. Before this amendment the same chain billed
  B's hour twice. It needs a meter to leave A, cover B and return to A
  within one period, with a threshold fire after.
- **Current plan meters.** The coverage read
  (`ListCustomerMeterCoverageEnds`) takes each plan's meters as they
  are now, as the closers do. A plan's meters
  can change once no live subscription uses it. Say an operator
  cancels a subscription, edits its plan's meters, and creates another
  subscription for the customer the same day. The floor then uses the
  edited list. A meter the plan dropped is not floored, so its usage
  before the cancel is billed again. A meter it gained is floored at
  the cancel, so its usage before the cancel is not billed.

## Amendment (2026-11-29): the 'add' clamp has no writer

An item is no longer added in the middle of a period, so the day-grade
'add' clamp of the 2026-07-26 amendment has no writer left: the interval
writer of an added item and the in-advance proration of an add are removed.
A create still opens its items' intervals at the day-snapped period start,
so a first period bills its base fee in full on both bill timings.

## Amendment 2026-11-30: no threshold watermark or threshold fire

Billing thresholds are removed (migration 00259). In the amendment of
2026-10-22, floor 4 (the threshold watermark) is gone: no closer clamps a
usage window to it. A window starts at the latest of floors 1 to 3. The
threshold fire and its item-threshold count are gone from the flat-window
readers, so create_preview with a custom window is the one left. The
residual edge "The fire's flat window after a meter round trip" no longer
arises.

## Amendment 2026-11-30: a subscription holds one plan

A subscription holds one plan, in place of items (migration 00260). A create
opens the subscription's one billing interval at the day-snapped period
start, so a first period still bills its base fee in full. In the amendment
of 2026-10-22, floor 1 is the start of the subscription's stretch on the
plan, and floor 3 covers a cancel and a plan change away; item removal no
longer occurs. Two stretches of one subscription never overlap, so a meter's
window at one instant comes from one stretch.

## Amendment 2026-12-06: no base fee to prorate

A plan has no base fee (migration 00271), so nothing is prorated: a short
first period and a cancel bill only the usage of their windows. Period
boundaries still snap to midnight in the billing timezone, and usage keeps
the windows of the amendment of 2026-10-22. Proration lines an earlier
release issued still read.

## Amendment 2026-12-06: no anniversary billing

Anniversary billing and yearly plans are removed (migration 00272). Every
subscription bills calendar months: its first period runs from 00:00 on the
day it is created to the next first, and each period after it is a month.
A period an earlier release opened on another day is followed by a short
period to the next first.

## Amendment 2026-12-07: a customer has one plan

A customer has one active subscription at a time: migration 00283's unique
index on active subscriptions refuses a second, in the create's transaction,
with `409 customer_has_plan`. It replaces the meter-overlap check and the
one-subscription-per-plan check, which are removed. The floors of the
amendment of 2026-10-22 stay: a customer canceled and put on a new plan the
same day has a new subscription whose period starts at 00:00 that day, and
floor 3 keeps the old subscription's usage before the cancel off the new
one's invoice.

## Amendment 2026-12-08: a floor counts the meters the other subscription billed

Floor 3 of the amendment of 2026-10-22 counted a meter when the other
subscription's plan had ever had a price for it. That missed two cases:

- a price added to that plan after the other subscription's pin of its last
  period: on a plan in use it applies from the next period, so that
  subscription never billed it;
- a price the plan removed before that pin, including one removed before
  that subscription started.

In both, the floor moved the new subscription's window over usage the old
one never billed, and no invoice billed it. The first is the residual edge
"Current plan meters" above, for a meter the plan gained.

Now the floor counts the meters the plan priced at the other subscription's
pin of its last period (ADR-130 §4). Those are the meters its final bill
priced (`billing.CoverageEnds`, then the plan's prices at that pin). The pin
is the one of the period the other subscription was in when it ended. That
is its last period: it ended before the new one started, and the new one's
first period starts at midnight that day. A subscription that never had a
period billed nothing, and moves no floor.

The residual edge "Current plan meters" no longer arises. Invoices already
issued keep their lines.

**Residual edge: a change of billing timezone on the day of a move.** The
argument above holds while both midnights are in one timezone. If the
tenant's timezone changed since the other subscription's period began, the
new subscription's first period can start before that period, inside the
one before it. The floor then reads the plan at the last period's pin
only. A meter priced in the period before and removed at the last period's
start floors nothing, so the new subscription bills again the hours before
that start, which the other subscription billed. One floor per meter cannot
say "billed before this instant, not after". It needs a timezone change, a
move the same day, and a price removed at the period boundary.

## Amendment 2026-12-09: a floor ends where the other subscription stopped billing

A price version can count from now inside a running period (ADR-130,
amendment 2026-12-08), so a plan can start or stop pricing a meter inside
the other subscription's last period. The floor of a meter is now the
instant the other subscription stopped billing it
(`billing.CoverageEnd.MeterEnds`): its end, when its plan priced the meter
then, or a `from_now` removal of the meter's last price. A meter first
priced from now is billed by the other subscription from that change to
its end, so the new one's window opens at the end. When the removal is
before the new subscription's window, the new one bills the meter from
midnight. With no `from_now` version, the floor is as in the amendment of
2026-12-08.

## Amendment 2026-12-14: a plan bills usage from the instant it starts

A subscription's first billing interval now starts at its `started_at`, not
at its first period's start, 00:00 that day (`intervalOpen`). Its first
period still runs from 00:00 to the 1st: the dashboard, the invoice and its
PDF show that period. The usage window of each meter is a stretch of the
plan, so it starts when the plan started.

Usage from before a plan started is billed by the plan the customer had
then, up to its end, or by no one. Ingest answers it
`outside_subscription`, and a held row released into that time counts as
`outside_open_period`. To charge for it, bill it with a one-off invoice.

Why: the floors existed only because a first period's row started at
midnight, before the plan did. With the row at the start, no window of a
subscription reaches back over another subscription's time: #2085 refuses
a start before the end of the customer's earlier record
(`refuseStartBeforeEndTx`), and the windows rest on that check. So floor 3
of the amendment of 2026-10-22, with the amendments of 2026-12-08 and
2026-12-09, is removed: `usageFloors`, `CoverageEnds`, `MeterEnds` and the
explicit window's reach-then-cut (ADR-130, amendment 2026-12-14). Floor 1 is
the row's start. The residual edges of those amendments no longer arise:
there is no floor to read a plan's meters or a timezone for.

A canceled subscription created again the same day no longer bills the
usage between the cancel and the new start. Before, the new one billed the
meters the old plan did not price from 00:00, and the others from the
cancel.

Rows an earlier release wrote keep their start, 00:00 of the first day,
except where another subscription of the customer stopped billing after
that start and by the new one's start: migration 00311 moves those to
`started_at`, and refuses an active one whose time not yet invoiced another
subscription billed ([the upgrade](../upgrades.md#migration-00311-usage-counts-from-the-plans-start)).
A row from 00:00 that is kept bills from 00:00, as before, and the close
began to bill there (`BilledFrom`). Rows of time an earlier release put on
two subscriptions at once are kept too. Such time not invoiced yet stops
the upgrade; over invoiced time, the usage and margin views of a chosen
window count it under both subscriptions, where the floor counted it under
one. No invoice changes.

## Amendment 2026-12-23: the invoice preview has no custom window

`POST /v1/invoices/create_preview` takes only a customer and previews their
next invoice, over the close's own window. The flat-window readers of the
2026-11-30 amendment are gone. Customer usage with `from` and `to` still
prices a window the caller picks.

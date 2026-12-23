# ADR-120: A period's invoice is built after a grace period, and late usage after it is not billed automatically

**Date:** 2026-10-14
**Status:** Accepted (amended 2026-10-19: credit expiry no longer uses the grace; amended 2026-10-22: dunning's final pause and cancel wait for the grace; amended 2026-10-22: late usage after the invoice is flagged; amended 2026-11-10: a spend-threshold invoice bills usage up to one grace before it is built; amended 2026-11-29: pausing collection is removed; amended 2026-11-30: billing thresholds are removed, see the [amendment](#amendment-2026-11-30-no-spend-threshold-invoice)); amended by [ADR-130](130-usage-prices-belong-to-the-plan.md) (after_close reads the meter's aggregation, built in PR-2; an event's answer says what Hardcount found when it arrived, and one unbilled counter, built in PR-6 #1390; amended 2026-12-06: no scheduled cancel waits for the grace, see the [amendment](#amendment-2026-12-06-no-scheduled-cancel); amended 2026-12-09: an event is checked against the prices at its own time, see the [amendment](#amendment-2026-12-09-an-event-is-checked-against-the-prices-at-its-own-time); amended 2026-12-14: no usage floors, see the [amendment](#amendment-2026-12-14-no-usage-floors); amended 2026-12-23: one way in for past usage, see the [amendment](#amendment-2026-12-23-one-way-in-for-past-usage))

**Amended by [ADR-130](130-usage-prices-belong-to-the-plan.md)**, decided 2026-10-23. Until each part is built, this ADR describes the code. In the after_close rule, "every bucket of the meter is sum or count" becomes "the meter's aggregation is sum or count", and the `last_ever` case goes (PR-2, built in #1376: no meter has a `last_ever` rule any more, so the bullet on it below no longer applies). "Prices its meter" is read from each current plan at its pin of the period: the period's start, or where the subscription first joined the plan in it (PR-4, amended in #1388). Since PR-6 review round 2 the before-the-period-start case no longer asks whether a plan prices the meter (see the amendment of 2026-10-27). Built in PR-6 (#1390), with D07 folded in: the answer that writes an event carries a `billing_status` (`after_close`, `no_price`, `not_on_plan`, `outside_subscription`) when Hardcount finds a reason it is not billed, as a snapshot of what Hardcount found then, not a promise; and `hardcount_usage_after_close_total{origin}` became `hardcount_usage_unbilled_total{reason, origin}` (see the amendment of 2026-10-27 below). Two stated exceptions to "a flag is never false" stay (see "Where a present status can be wrong" in that amendment): a price write whose transaction spans a period start and commits after the ingest read, and a subscription change that commits between the read and the write. The grace and the after_close flag stay.

## Summary

**Amended 2026-11-30:** billing thresholds are removed (migration 00259), so no spend-threshold invoice exists to bill part of a period. Usage stamped inside a period that arrives within the grace is on the period's invoice, with no exception. Ingest classifies an event in an open period by the period's windows only. The rest is kept as the record of what was decided.

Hardcount builds a billing period's invoice once `INVOICE_GRACE_PERIOD` has
passed after the period ends. The default is 1 hour, the range is 0 to 72
hours, and 0 builds it as soon as the period ends. Usage stamped inside the
period that arrives within the grace is on the invoice, unless a
spend-threshold invoice was built after its timestamp (see Risks).

Once the invoice is built it does not change. Usage for that period that
arrives later is stored but billed on no invoice, now or later; the operator
can bill it with a one-off invoice. Hardcount does not refuse late usage, and
since 2026-10-22 it says so on the answer: `billing_status: after_close`
(see the amendment).

The grace delays every period-end invoice, flat-fee ones too, and the final
invoice of a cancel scheduled for a date. The invoice's dates and amounts do
not move; only when it is built, and what follows it, move later.

Actions that close the ended period at once, with no grace: an immediate
cancel, any other subscription write through the API or the dashboard,
`retry-billing`, a spend-threshold invoice and a test-clock advance.
Dunning's final pause or cancel waits for the grace (amended 2026-10-22).

## Context

Usage reaches a billing system some time after it happens: pipelines batch,
retry and replay. Issue #961 asked what Hardcount does with usage that arrives
after its period has ended.

Before this change the answer was luck. The hourly billing run closed a
period on its first tick after the boundary, which could be one second after
it. A replica that booted or took over the leader lease closed every due
period on its first poll. `POST /v1/billing/run` closed at any instant, and a
catch-up after downtime closed the newest period with no delay at all. The
usage read happens at close time, so whatever had arrived by then was billed
and the rest was not.

#1038 and #1039 first made the gap between a period end and its invoice safe
to lengthen. A subscription change in the gap now closes the ended period
first. `last_ever` values are read as of the period end, and a pause is read
as it stood at each period end. This ADR then makes the gap a fixed setting.

What other billing products do (all quoted from their docs):

| Product | Grace before the invoice is built | After it is built |
|---|---|---|
| [Stripe](https://docs.stripe.com/billing/subscriptions/usage-based/configure-grace-period) | "All invoices have a default finalisation grace period of 1 hour." "You can set a delay of up to 72 hours (3 days)." | "Stripe might accept an event after finalisation and include it in meter summaries without updating the finalised invoice or adding the usage to the next invoice." |
| [Orb](https://docs.withorb.com/invoicing/invoice-issuance) | "12 hours after the invoice period ends" | "Once the invoice is issued, its values cannot be changed." |
| [Metronome](https://docs.metronome.com/invoice-customers/how-invoicing-works/) | "The grace period is 24 hours by default." "This buffer period allows for late-arriving usage data and invoice corrections." | "no further changes can be made, even if additional usage is reported for the period." |
| [Chargebee](https://apidocs.chargebee.com/docs/api/usages.md) | the invoice is `pending` until it closes | "If `usage_date` corresponds to a time already invoiced, then it is stored but never invoiced unless the invoice is regenerated." |
| [Lago](https://knowledge.getlago.com/articles/1455954942-what-happens-to-usage-events-sent-after-the-grace-period-ends) | a [grace period](https://getlago.com/docs/guide/invoicing/invoicing-settings/grace-period.md) in days, invoices stay draft | "Late events are still accepted by the API, but they won't appear on any invoice, past or future." (knowledge-base article, which calls itself not officially supported documentation) |

**Correction (2026-10-23):** Lago's grace period needs a premium licence at
every level (organization, billing entity and customer). The free edition
uses 0 days, so it finalizes the invoice when the period closes. Checked in
lago-api `2e52dfc` (2026-10-22): `app/services/organizations/update_service.rb:59-61`,
`app/services/customers/update_invoice_issuing_date_settings_service.rb:56-62`,
`app/models/customer.rb:239-243`.

Kill Bill is the exception: it re-reads the past two periods and bills the
difference on a later invoice
([docs](https://docs.killbill.io/latest/userguide_subscription.html)).

## Decision

1. **Setting.** `INVOICE_GRACE_PERIOD`, a Go duration read once at start in
   `internal/config` (`loadInvoiceGracePeriod`). Unset is `1h`. Outside
   0 to 72h, or not a duration, start-up fails. It is passed to
   `api.NewServer` as `WithInvoiceGrace`, which threads the one value into
   the engine and the backlog gauges.
2. **What waits.** A due instant is a period end (`next_billing_at`) or a
   mid-period `cancel_at`. The two wall-clock billing runs, the scheduler's
   `RunCycle` and `POST /v1/billing/run` (`RunCycleForTenant`), admit a
   subscription only when its due instant is at or before now less the
   grace. Both arms of both due scans use that instant
   (`GetDueBilling`, `GetDueBillingForTenant`: `now` and `dueBy`), and
   `billSubscription` uses the same rule for its cancel branch and its
   caught-up check. So a catch-up after downtime bills the older periods at
   once and the newest after its grace.
3. **What does not wait.** The billing-failure wait (ADR-119) compares with
   the real now. `BillDueNow` passes no grace; it is the close behind an
   immediate cancel, `retry-billing`, and the pre-close every other
   subscription write runs (#1038). The test-clock run passes no grace, so
   advancing a clock to a period end still produces its invoice. Spend
   threshold invoices and the final invoice of an immediate cancel are built
   at once, as before.

   **Amended 2026-10-22: dunning's final pause and cancel wait.** They close
   the ended periods through `BillDue` with the grace
   (`subscription.Service.PauseCollectionForDunning`, `CancelForDunning`).
   Periods past their grace are closed. A period still inside it is left
   open, and nothing is paused or canceled. The dunning run's
   `next_action_at` moves to the end of the grace. A first exhaustion is
   not marked `action_failed` (a re-attempt of an earlier failed action
   keeps that mark, see ADR-112), and no write-off, escalation, email or
   webhook fires then. The dashboard labels the wait "Final step". Test
   clocks still pass no grace.
4. **Gauges.** `hardcount_billing_due_subscriptions` and
   `hardcount_billing_oldest_due_age_seconds` use the same shifted instant. The
   age is counted from the due instant plus the grace.
5. **Credit expiry does not use the grace** (amended 2026-10-19). Both
   expiry sweeps skip a grant while a close or a period invoice that can
   draw on it is owed (ADR-071 §2). Inside the grace the subscription's
   due instant is still before the grant's `expires_at`, so the grant is
   held until the close runs. The first version of this decision retired
   a grant once the grace had passed after its `expires_at`.
6. **Dates.** `billOnePeriod` still runs at the due instant: the invoice's
   period, `issued_at` and `due_at` stay at the boundary, and a scheduled
   cancel is stamped at its `cancel_at`.

## Why this design

**One grace on the due instant, nothing else.** The close already reads
usage by event timestamp at close time. Delaying the close is the whole
mechanism: no draft that is re-aggregated, no second read. A draft that is
refreshed was the alternative; Hardcount's draft lines are frozen once written,
so it would have needed a new re-aggregation path.

**Both scan arms and the engine use one instant.** If only the
`next_billing_at` arm waited, a row admitted by the `cancel_at` arm would be
declined by the engine, and the drain would save `errStillDue` as a billing
failure on a healthy subscription. The tests check that no failure is saved
inside the grace.

**The manual run waits.** `POST /v1/billing/run` is a due scan. If it did not
wait, one call would close every period inside its grace and cut off the
usage still arriving.

**Operator actions on one subscription do not wait.** An operator who cancels
or changes a subscription, or retries its billing, is acting now. Making them
wait would refuse the cancel with `unbilled_period` for up to the grace.

**Dunning does wait (amended 2026-10-22).** Dunning is not the operator
acting now. Its exhaustion can land minutes after a period end: a later
payment failure, a threshold or one-off invoice, a custom schedule. A close
then would bill none of the usage still arriving inside the grace. A
wait of at most the grace costs that much more service before the pause or
cancel. Reusing the `action_failed` re-attempt was rejected: it waits 24
hours, not the grace, and labels a deliberate wait a failure.

**Test clocks do not wait.** In a simulation the operator decides when usage
arrives relative to an advance, and every existing clock flow expects the
invoice at the boundary.

**The credit sweep waits for the close, not for the grace.** The close
draws on grants that were live at the period end. With a grace longer than
the tick, a tick inside the grace would retire such a grant before the
close, and the customer would lose credit that was live when the period
ended. Waiting out the grace after `expires_at` did not cover a close that
fails and waits on the ADR-119 retry ladder, or a draft whose tax is
computed hours later (#653). So the sweep skips a grant while its customer
still owes such a close or such an invoice (ADR-071 §2).

**1 hour by default.** It is Stripe's default and the short end of the
peers (Orb 12h, Metronome 24h). Today's hourly tick already delayed a close
by up to an hour, so 1h changes the least for an upgrade. An operator whose
pipeline lags longer raises it.

## Alternatives considered

- **A. Bill late usage on a later invoice (Kill Bill shape).** Rejected by
  the decided policy. It re-prices non-additive and tiered meters as
  differences, taxes old usage at the new invoice's date, and turns a resent
  event without an idempotency key into a direct double charge.
- **B. Refuse events older than a window (Stripe 35 days, Orb about 12 hours
  at ingestion).** Not now: refusing breaks retries and pipelines, and it
  does not bill anything that is refused. Deferred until abuse or volume
  asks for it.
- **C. Name it `USAGE_GRACE_PERIOD`.** Rejected: it delays every
  period-end invoice, including flat-fee ones, with their webhook, tax
  record, credits, charge and dunning start. Stripe calls it a finalization
  grace for all invoices too.
- **D. A per-tenant setting.** Deferred: Orb and Metronome change it only
  through support. Trigger: a tenant asks.

## Consequences

### Positive

- Usage that arrives within the grace is billed, whatever the tick phase,
  failover or restart. The one exception is in Risks: usage stamped before a
  spend-threshold invoice.
- The policy is written down and the same for every peer-shaped question:
  what counts, when the invoice is built, what happens after.

### Risks / open items

- **Everything after the invoice moves later by up to the grace:** the
  `invoice.finalized` webhook, the tax record, credits applied, the charge
  and the start of dunning. With net-0 terms an invoice is past due when it
  is created, as it already was by up to an hour.
- **Scheduled changes take effect at the close, too.** A cancel or plan
  change scheduled for a date, and a scheduled resume of paused collection
  that falls after a period end, wait for that close. Until then the
  subscription is `active` on its old plan, and `subscription.canceled` is
  sent at the close. `canceled_at` stays the scheduled date. An integration
  that gives access while `status` is `active` gives up to the grace (at
  most 72h) more.
- **Usage stamped before a spend-threshold invoice and arriving after it is
  billed on no invoice**, even inside the period. The period-end invoice
  bills usage only from the threshold invoice's end on
  (`meterUsageIntervals`). This was already so before the grace. Bill it
  with a one-off invoice. With `reset_billing_cycle`, the threshold invoice
  closes the period at once. *(2026-10-23: `reset_billing_cycle` is removed;
  a threshold invoice never closes the period.)*
- **The subscription shows the ended period during the grace.** Spend
  thresholds do not fire on the new period's usage, and the live credit
  balance leaves it out, until the invoice is built. A grant created during
  the grace is drawn by the ended period's invoice. Deferred until a
  spend-cap complaint.
- **An expired grant stays in the ledger balance while a close or a period
  invoice that can draw on it is owed.** That is the grace, and longer
  while a close is failing or a period invoice waits for tax or
  collection. Only a period or threshold invoice issued before the expiry
  draws from it, at its first collection or a dunning retry (ADR-071 §2).
  Every other draw tests expiry at its own instant.
- **Late usage after the invoice is flagged per event, but not listed.**
  Since 2026-10-22 (amendment below) the answer that writes such an event
  says so, and `hardcount_usage_unbilled_total{reason="after_close"}` counts
  them (`hardcount_usage_after_close_total` until 2026-10-27). There is still
  no list of them per customer and period, and no dashboard notice.
  **Deferred: the per-customer list** (and a pre-filled one-off invoice).
  Trigger: an operator needs to find which events missed an invoice after
  the fact, and the counter, the WARN log and comparing the customer's
  usage with the invoice lines are not enough.
- **Walks and scripts** that close a wall-clock period with
  `POST /v1/billing/run` right after it ends must run with
  `INVOICE_GRACE_PERIOD=0`.

## Amendment 2026-10-22: late usage after the invoice gets a signal

Usage that arrives after its period's invoice is still stored, answered
2xx, and billed on no invoice. What changed is that it is no longer silent:

- `POST /v1/usage-events` and `POST /v1/usage-events/backfill` answer 201
  with `billing_status: "after_close"`;
- `POST /v1/usage-events/batch` and the LiteLLM callback count such rows in
  `after_close`;
- `hardcount_usage_after_close_total{origin}` counts them, with a WARN log line
  per row. (Since 2026-10-27: `hardcount_usage_unbilled_total{reason="after_close", origin}`.)

**The rule** (`internal/usage/open_period.go`, `classify`). An event is
after_close when an active or trialing subscription that prices its meter
already invoiced its time, and no active or trialing subscription's open
period holds it. (Since 2026-10-27: no other subscription's open period
bills it or prices its meter, and the before-the-period-start case below
holds whatever the current plans price; see below.) "Already invoiced"
means either:

- the event is before the subscription's current period start, and not
  before its trial end (trial usage is free) or its start; or
- the event is before the end of a **paid** threshold invoice of the
  subscription's current period (a threshold fire with no reset), and
  every bucket of the meter is sum or count. These invoices are read for
  every active and trialing subscription, whether or not it still has
  thresholds: the close keys its watermark on the invoices, not on the
  setting.

Two kinds of meter are never flagged, because a later close can still
bill the event:

- a meter with a `last_ever` rule has no lower time bound;
- a max or last bucket that the threshold fire deferred is billed over the
  whole period at close (ADR-066 §4).

An event at or after the current period end (the grace) is never flagged:
the next close bills it.

An event before the end of a threshold invoice that is **not paid yet**
is not flagged either. The close's watermark counts every threshold
invoice that is not voided (#243; a written-off one counts since the
[ADR-066 amendment of 2026-10-23](066-threshold-money-semantics.md#amendment-2026-10-23-a-write-off-keeps-the-window-billed)):
if that invoice is voided before the close, the close bills the period's
sum and count usage from the period start, the event included. A paid
invoice cannot be voided (the status write refuses it), so its end is a
watermark the close never goes below. A written-off one still can be, so
its end does not flag. If the unpaid invoice is paid instead, or written
off and never voided, the event is billed nowhere and was not flagged: a
missed flag, not a wrong one.

**Why the flag is never false.** Ingest reads the periods before it writes
the event. Every writer of a period start, and the threshold watermark
invoice, commits in the transaction that froze that window, after reading
its usage. So a read that shows the window frozen means it was frozen
before the event existed. A frozen window must also stay frozen: a built
period invoice is never re-opened, and a threshold window counts only
once its invoice is paid (above). A close that commits between the read and the
write is not seen, and that event goes unflagged; a missed flag is
accepted, a wrong one is not. The meter's aggregation is read the other way
round: on the ingest's own transaction, after its insert (since 2026-10-25).
The insert holds the meter row until commit, so the aggregation read there
is the one the event is counted under, and an aggregation change waits
(ADR-130 §2). Read before the write, a change committing in between could
make a flag wrong. Only the write flags. A replay answers with
the original row and no `billing_status`, because recomputing the status
later could call an event the close did bill "after_close". A crash after
the commit loses that row's flag; the client's retry dedups and is not
flagged.

**Scope.** Canceled subscriptions are not read: usage for a canceled
subscription's final period that arrives after its final invoice stays
silent (since 2026-10-27 it is `outside_subscription`). A failed read of the periods refuses the request with 503
`ingest_unavailable`, like a failed customer or meter lookup, so nothing is
written without its signal. The read costs one tenant transaction per
customer per request, plus one per active or trialing subscription for its
threshold invoices. When an event could be after_close, its meter is read
once per write, on the write's transaction.
Measured locally on the close-lag rig with one subscription: single ingest
went from about 2.5 ms to about 4.2 ms per event (about 0.7 ms of it is the
threshold-invoice read); a 1,000-event batch for one customer was
unchanged (about 240 ms).

The held-usage release (ADR-122, withdrawn 2026-12-23) used the same rule. It read the open
periods before it writes, and each meter's aggregation on the release's
transaction, after its inserts: a release can write a meter's first
events, and the aggregation can change until then (ADR-130 §2, amended
2026-10-24). A released row at or after the period end, before
that period's invoice, counts as `in_open_period` when the subscription
continues past the end: a period not invoiced yet holds it. Since the
amendment of 2026-10-27 it is not checked against that period's prices. A row the rule calls after_close counts as
`outside_open_period`. A row before the end of an unpaid threshold invoice
counts as `pending_threshold_invoice`: the period's invoice bills it only
if that threshold invoice is voided first.

## Amendment 2026-10-27: an event's answer says what Hardcount found (ADR-130 PR-6, D07)

The after_close signal now has three siblings. The rule is still
`classify` (`internal/usage/open_period.go`), and the answer that writes
an event can carry one of four statuses.

**The contract** (main session, 2026-10-27). `billing_status` is what
Hardcount found when the event arrived. Hardcount checks the event against the
customer's subscriptions, the plans and prices in force, and the invoices
already built at that moment.

- A status that is present was true at that moment:
  - `after_close`: the event's time is already invoiced.
  - `not_on_plan`: a billing period not invoiced yet holds the time, but
    its plan does not price the meter.
  - `outside_subscription`: no active or trialing subscription bills the
    time.
  - `no_price`: the plan that bills the time prices the meter, but no
    price of it takes the event's dimensions.
- No status means Hardcount found no reason then. It is not a promise that the
  event will be billed. Hardcount checks only the customer's current billing
  periods: time after a period end whose invoice is not built yet is not
  checked. A later change can change the outcome either way: a
  subscription created, activated or changed, a trial extended, a
  scheduled cancel undone, or a price added. The invoice is the final
  answer.

**Why a snapshot, not a prediction.** The first contract of #1390 said the
status is absent only when an invoice will bill the event, or still can.
That made ingest predict the close exactly. Four review rounds found 9, 4,
5 and 6 real defects, and the count was not falling. Most came from a
change made after the answer: a scheduled cancel undone, a trial extended
after its end, a draft activated or a subscription created later the same
day, a sibling subscription's close running behind, a price added. Each
fix narrowed the promise or added a case. A snapshot can be true by
construction; a prediction must model every later writer. Stripe's meter
events and Lago's events API also answer an event without saying whether
an invoice will bill it. So the contract changed and the code did not.

**The statuses in detail.**

- `after_close`: as above. Before the period start (an invoiced period,
  from where the close began to bill the subscription) it is after_close
  whatever the subscription's plans price now (review round 2). The
  current plans are not the plans that held that period: after a swap at
  renewal to a plan without the meter they would call a late April event
  `not_on_plan`, which tells the operator a price would bill it. No price
  would; only a one-off invoice can. An event of a meter no plan ever
  priced is after_close too, which is still true: its period was invoiced.
- `no_price`: the event's time is in an open period whose plan prices its
  meter at the plan's pin, but no price of that plan takes its dimensions.
  "Takes" is the close's `properties @> dimension_match`. Ingest checks it
  in Go: price values are strings only (ADR-130 §1), so it is per-key
  string equality, and a number label never equals a string.
  `TestTakes_AgreesWithPostgresContainment` checks the two agree on a
  generated corpus.
- `not_on_plan`: an open period of a subscription holds the event's
  time, but no plan the subscription was on at that instant prices the
  meter.
- `outside_subscription`: no active or trialing subscription bills the
  time: none exists, or the time is before one's first period (which
  starts at midnight of its first day), in a free trial (also on the
  trial-end day, before the trial end), after one ends at its period end or at a scheduled
  cancel, or in a stretch of the meter that another subscription, since
  ended, billed. The end is the subscription's `cancel_effective_at`
  (ADR-069).
  (2026-11-13: "in the grace of a period the trial outlasts" is removed. A
  trial never outlasts its period; see ADR-115's dated line.)

Where they disagree across subscriptions, a subscription that bills the
event wins, then one that prices its meter (`no_price`), then one that
invoiced its time (`after_close`), then one whose open period holds it
(`not_on_plan`). So a subscription whose open period holds the time but
does not price the meter does not turn an `after_close` event into a
silent one. Nothing is sent when an open period bills the event, when an
unpaid threshold invoice covers it (a void would give it back to the
period), or when a subscription does not check it (below). A subscription
that does not check an event outranks every flag of another (review round
4): that subscription may bill it, so Hardcount found no reason for the
customer as a whole.

**The floor is where the close began to bill** (review round 3). A
subscription's first period starts at midnight of its first day
(ADR-012), and the close bills its usage from there, not from the instant
it started. So the floor of after_close is the start of its earliest
billing interval (`billing.PeriodPlan.BilledFrom`), moved to the trial end
when it had a trial. An event on the first day, before the start instant,
is billed in the open first period, and after_close once that period is
invoiced, not `outside_subscription`. The threshold watermark flags it
too: the close clamps sum and count windows to the watermark from the
period start, so an event there before a paid fire's end is billed
nowhere.

**What is not checked.** Two kinds of time get no status, except
`outside_subscription` from a trial or a scheduled cancel:

- Time at or after the current period's end (review round 3). Its own
  period's plans and pins are not known while the current period's close
  has not run, and that close can be more than one period behind.
- Time at or after a trial's end while the subscription is still trialing
  (review round 4). The trial scan ends the trial on the next billing run
  (hourly by default).

An unpriced event there still gets the close's unpriced-usage WARN and
`hardcount_usage_unpriced_quantity_total` (not for a test-clock subscription).

**Which plan an event is checked against.** The close bills an open
period by plan stretches: each stretch of the period during which an item
was on a plan, from the billing intervals, at that plan's pin. A plan
swapped away from and an item removed in the period keep their stretches.
Ingest reads the same stretches (`billing.PeriodPlans`), so the billing
intervals of every active subscription are read on each open-period read,
not only when an item joined its plan in the period. Checked only against
the current items, an event before a swap or a removal would be called
`not_on_plan` although the close bills it. The prices of every plan of
the period are read at their pins in the one statement that read their
meters before (`pricing.PriceMatchesAt`), before the write. The read is
once per customer per request.

**Which window an event is checked against** (review round 1). Inside a
stretch, the close bills a meter over windows, not the whole stretch: a
window starts no earlier than the trial end or another subscription's
coverage end of the meter (`usageFloors`), and an item added on the
period's first day reaches back only over time no earlier item had
(`oneWindowPerInstant`). Ingest reads the same windows
(`billing.PeriodPlan.UsageWindows`, which reads the other subscriptions'
coverage ends once per active subscription) and checks an event against
the one window holding it. Time a stretch holds but no window of the meter
does is `outside_subscription`; time after a scheduled `cancel_at` is too,
because the cancel's final invoice ends there.

**A pin still ahead draws no flag.** A price saved now is in force at a
pin that has not passed: a trial end, for an event in the future skew
read before it. So `PriceMatchesAt` also says whether each pin had passed
(a wall pin before the read's transaction start; a test-clock pin at or
before the clock's time), and no flag is drawn from a price set whose pin
is ahead.

**Where a present status can be wrong.**

- A price write whose transaction spans a pin and commits after the ingest
  read can make one `no_price` or `not_on_plan` flag wrong (ADR-130 §12).
- The read is not a lock. A plan swap, an item add or a new subscription
  that commits between the read and the write can bill a flagged event.
  The LiteLLM door reads once per `/spend` request, so for it the gap is
  the whole request.

A subscription created or activated later the same day, or an item added
on a period's first day, bills from midnight (ADR-012) and can bill an
event flagged earlier that day. Under the contract this is a later
change, not an exception: the status was true when the event arrived.
`TestBillingStatus_OutsideSubscription_SameDaySubscriptionBillsIt` and
`TestBillingStatus_OutsideSubscription_DraftActivatedLaterThatDay` pin it.

**The answers.** The single and backfill 201 carry `billing_status`. The
batch 201 counts each status (`after_close`, `no_price`, `not_on_plan`,
`outside_subscription`) and returns `results[i]`, each event's `status`
(`ingested` or `deduplicated`) and `billing_status`, at its index in the
request. The LiteLLM answer counts the four statuses. The held-usage
release counts `no_price` beside `not_on_plan`, by the same rule, so a
released row in the current period that no price takes is never
`in_open_period`. A replay or a deduplicated row carries no status.
`hardcount_usage_unbilled_total{reason, origin}` counts every written row by
status, rows the held-usage release writes included (`origin="backfill"`);
only an `after_close` row also logs a WARN line, as before, because the
other three are a setup to fix and can be every event of a customer.

**Decisions on the open items** (main session, 2026-10-27). All accepted
under the contract: same-day reach-back; a trial extended or a scheduled
cancel undone after the trial end; the draft activation day; a sibling
subscription's unchecked period hiding flags; time after a period end not
checked; held rows after the period end counted `in_open_period` without a
price check; an event before the period start being `after_close`
whatever plan priced it then; and the read-to-write race. Refusing
`ExtendTrial` and `ClearScheduledCancel` after the trial end, before the
scan, is a separate item. A stored per-event status (for a Usage list
badge) is PR-8 input: it should come from the close, which knows what it
billed.

## Amendment 2026-11-10: a spend-threshold invoice reads usage one grace late

Replaces, in "What does not wait", "Spend threshold invoices ... are built at
once, as before", and narrows the risk "Usage stamped before a
spend-threshold invoice and arriving after it is billed on no invoice".

That risk was the normal path, not an edge. A fire read usage up to the scan
instant and made that instant the watermark, and every close bills `sum` and
`count` usage only from the watermark on. This ADR's own premise is that
usage arrives some time after it happens. So each fire dropped whatever was
in flight: stamped just before it, stored just after. A fire also happens
while the customer is spending fastest.

Now the scan reads usage up to now less `INVOICE_GRACE_PERIOD`
(`thresholdUsageThrough`, `internal/billing/threshold_scan.go`). The fire
bills the window that ends there, and that end is the invoice's
`billing_period_end` and the watermark. The invoice is still issued, dated
and collected at the fire's own instant.

- Usage that arrives within the grace of its timestamp is after the
  watermark, and the period's own invoice bills it.
- A crossing is seen, and its invoice built, up to one grace later than
  before. An operator who wants the earlier fire sets a shorter grace, which
  shortens the period-end wait with it.
- A scan whose window would not reach past the period's start does nothing.
- A subscription on a test clock gets no grace, as the test-clock run gives
  the period close none.
- Usage more than one grace late is still on no invoice, as at a period's
  end.
- The usage floors (another subscription's coverage end, the trial end) are
  found up to the fire's own instant, and the windows are then cut at the
  window's end. Found only up to the window's end, a coverage end inside the
  grace was missed, and the fire billed usage another subscription had
  billed.
- The credit draw is unchanged: a threshold invoice tests grant expiry at its
  `issued_at`, the fire's instant (ADR-071 §2). That instant is now one grace
  after the window's end, so a grant that expires inside that grace was live
  for all the usage the invoice bills and does not pay it; the card is
  charged. Testing at the window's end instead would need the expiry sweep
  to hold such a grant until the fire.
- A crossing inside the last grace of a period never fires: the window
  cannot reach it before the period ends, and the period's own invoice bills
  it.

Readers of the watermark (`billing_period_end` of the threshold invoice),
each checked against the new value:

- The close and every closer (`meterUsageIntervals`, `commitPeriodClose`):
  `sum` and `count` usage from it on. Correct by design.
- The preview (`internal/billing/preview.go`) and the live balance
  (`live_balance.go`): unbilled usage from it on, so usage in the grace
  counts as unbilled, which it is.
- `ThresholdWatermarks` (`internal/api/adapters.go`): the dashboard's
  "billed through" line shows it.
- The credit draw: does not read it (above).

Not done here: the state-based rule, in which a close bills the full
window's quantity less the quantity on the fire's lines, so that no usage is
dropped at any lateness and the watermark's special cases go away. It
rewrites the window builder, the rater passes and the ladder, and is
planned after the billing-engine changes now in progress.

## References

- ADR-028 (test clocks and wall-clock runs are separate), ADR-097
  (mid-period scheduled cancel), ADR-115 (one closer per period), ADR-119
  (billing failure record).
- ADR-071 §2: the expiry sweep waits for owed draws.
- #961 (late usage), #1038 and #1039 (writes and pauses in the gap).
- `internal/config/config.go` `loadInvoiceGracePeriod`;
  `internal/billing/engine.go` `SetInvoiceGrace`, `RunCycle`,
  `RunCycleForTenant`, `billSubscription`;
  `internal/subscription/postgres.go` `GetDueBilling`,
  `GetDueBillingForTenant`; `internal/api/middleware/metrics.go`;
  `internal/domain/credit_expiry.go` `CreditDrawOwedSQL`.

## Amendment 2026-11-25: no cancel_at arm

A cancel on a chosen date is removed, so the due scans and `billSubscription`
wait the grace after `next_billing_at` only. A subscription scheduled to
cancel at the period's end waits the same grace: its last invoice is that
period's close.

## Amendment 2026-11-29: no pause

Pausing collection is removed, so dunning has no final pause, and no
scheduled resume waits for a close. Dunning's final cancel still waits for
the grace, as the amendment of 2026-10-22 decided.

## Amendment 2026-11-30: no spend-threshold invoice

Billing thresholds are removed (migration 00259). A period bills its usage
once: at its close, or at an immediate cancel. These statements above are no
longer true:

- A spend-threshold invoice closes the ended period at once, and usage
  stamped before one and arriving after it is billed on no invoice (Summary,
  Risks).
- The amendment of 2026-11-10: the fire's usage read one grace late, and
  its readers of the watermark. No closer, preview or live balance reads a
  watermark, and the dashboard's "billed through" line is gone.
- A threshold invoice tests grant expiry at its `issued_at`. Only a period
  close's invoice (`subscription_cycle`) does (ADR-071 §2).
- In the amendment of 2026-10-22: the paid-threshold-invoice case of
  "already invoiced", the unflagged event before an unpaid threshold
  invoice's end (ingest's Unsettled class), and the held release's
  `pending_threshold_invoice` count. Ingest reads no threshold invoices.
- The read of the meter's aggregation on the write's transaction, by
  ingest and by the held release. An event's class no longer depends on the
  aggregation ([ADR-130 amendment](130-usage-prices-belong-to-the-plan.md#amendment-2026-11-30-no-threshold-invoice-to-continue-or-to-read)).

The grace, the after_close flag, the other unbilled statuses and the late
usage rule stay as decided.

## Amendment 2026-12-06: no scheduled cancel

A cancel scheduled for the period's end is removed (migration 00271), so no
cancel waits for the grace: a cancel bills an ended period at once, as the
immediate cancel always did. An event after a canceled subscription's end is
still `outside_subscription`.

## Amendment 2026-12-09: an event is checked against the prices at its own time

A price version can count from now inside a running period (ADR-130,
amendment 2026-12-08). So ingest checks an event against its plan's prices
in force at the event's own time: the prices at the pin, changed by each
`from_now` version up to the event. After a `from_now` removal of a
meter's last price, an event of the meter is `not_on_plan`, as for a meter
the plan never priced.

`PriceMatchesAt` is now `pricing.PricesFromPins`. It returns each pin's
prices with the read's clock, and ingest compares each pin with that clock
(a pin before it had passed).

**Where a present status can be wrong** gains two cases. Each can make a
`no_price` or `not_on_plan` flag wrong; a batch or a LiteLLM delivery
reads the prices once, so it can be every such event of the request.

- A `from_now` price write whose transaction started before the read and
  commits after it, for an event timed after the version's `valid_from`.
  This is the case of a write that spans a pin, for a version inside the
  period.
- A `from_now` version saved after the read, for an event timed after the
  version's `valid_from`. An event can be stamped at most 5 minutes ahead.

Not checking an event timed after the read would close the second case.
But then a sender whose clock runs ahead of the database's, even by
milliseconds, would get no flag on any event. The flags are how an
operator sees usage that no price bills, so the case is stated instead.

Each subscription's floor in the period follows the same parts (ADR-012,
amendment 2026-12-09), and the windows ingest checks against are still the
close's.

## Amendment 2026-12-14: no usage floors

A subscription's first billing interval starts when its plan started
([ADR-012, amendment
2026-12-14](012-day-grade-calendar-billing.md#amendment-2026-12-14-a-plan-bills-usage-from-the-instant-it-starts)),
so the windows an event is checked against start there. `usageFloors` and
the other subscriptions' coverage ends that review round 1 describes are
gone, and `billing.PeriodPlan.UsageWindows` reads no other subscription. An
event before the plan started is in no stretch: `outside_subscription`,
whatever the plan prices.

## Amendment 2026-12-23: one way in for past usage

`POST /v1/usage-events/backfill` is removed, with its audit row and the
`origin` of an event. `POST /v1/usage-events` already took any past time,
from a usage-only key too, so the route's stronger key and its audit row
protected nothing. Usage that arrives after its period's invoice is flagged
as before, and `hardcount_usage_unbilled_total` has one label, `reason`.

`retry-billing` is removed too, with the billing-failure wait
([ADR-119](119-billing-failure-record-keyed-to-the-due-instant.md#amendment-2026-12-23-every-run-tries-again)).
What closes a period without the grace is a move or end of a customer's plan,
and an archive.

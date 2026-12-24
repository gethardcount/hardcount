# ADR-006: Background Scheduler vs. Message Queue

**Date:** 2026-04-15
**Status:** Accepted (amended 2026-10-10, 2026-10-12, 2026-12-16, 2026-12-23, 2026-12-24)

## Status
Accepted

## Date
2026-04-14

## Summary

Background work (billing cycles, dunning, outbox delivery) runs in-process on a ticker in the `hardcount` binary, with no message queue or workflow engine, so jobs need no service beyond PostgreSQL. Each of these loops runs on one replica at a time under a leader lease row ([ADR-114](114-leader-leases-tick-scoped-fencing.md)), so a second replica adds availability, not billing throughput. Amended 2026-10-10: a billing run bills every due subscription, page by page, instead of stopping at a per-tick cap. Amended 2026-10-12: a subscription whose billing fails waits on a retry ladder and parks after eight failures until an operator retries it ([ADR-119](119-billing-failure-record-keyed-to-the-due-instant.md)). Status: active, amended.

## Context
Hardcount needs to run periodic background work: billing cycle execution (find due subscriptions, generate invoices, charge payments), dunning retry processing (retry failed payments on schedule), and outbound webhook delivery (retry failed deliveries). These workloads are periodic, not event-driven — they poll for work on a timer.

The standard enterprise answer is a message queue (RabbitMQ, SQS) or a workflow engine (Temporal). These provide durability, retry semantics, dead-letter queues, and horizontal scaling. They also add operational dependencies, deployment complexity, and infrastructure cost that may not be justified for a v1 product.

## Decision
Hardcount v1 uses a simple `billing.Scheduler` — a goroutine with a `time.Ticker` that runs in the same process as the API server. Every tick, it calls `Engine.RunCycle()` for billing and `DunningService.ProcessDueRuns()` for each tenant.

Work distribution and concurrency safety come from PostgreSQL, not the scheduler:

- `GetDueBilling()` uses `SELECT ... WHERE next_billing_at <= $1 ORDER BY next_billing_at LIMIT $2 FOR UPDATE SKIP LOCKED` — multiple scheduler instances (in a horizontal scaling scenario) will not process the same subscription twice
- `ListDueRuns()` uses the same `FOR UPDATE SKIP LOCKED` pattern for dunning runs
- Credit ledger writes use `SELECT ... FOR UPDATE` to serialize concurrent balance mutations

The scheduler is stateless. If the process crashes, the next tick picks up where it left off — `FOR UPDATE SKIP LOCKED` ensures no double-processing, and idempotent PaymentIntent creation (keyed on invoice ID) prevents duplicate charges.

## Consequences

### Positive
- Zero additional infrastructure: no Redis, no RabbitMQ, no Temporal cluster to operate
- Single binary deployment: `go build` produces one artifact that handles HTTP, billing, dunning, and webhooks
- PostgreSQL is already required — using it as a job queue adds no new failure modes
- `FOR UPDATE SKIP LOCKED` provides safe horizontal scaling without a distributed lock service

### Negative
- Billing cycle throughput is limited to what one goroutine can process per tick (mitigated by batch processing and the SKIP LOCKED pattern allowing multiple replicas)
- No built-in dead-letter queue or retry backoff for the scheduler itself (individual operations like payment and webhook delivery have their own retry logic)
- Observability requires structured logging rather than queue-native dashboards
- No fan-out: a single slow subscription blocks the rest of the batch within that tick

### Trade-offs
- We trade scalability ceiling for operational simplicity. A single Hardcount instance processing 50 subscriptions per tick at 5-minute intervals handles ~600 invoices/hour — sufficient for thousands of customers. When this becomes a bottleneck, adding a second replica with SKIP LOCKED doubles throughput without architecture changes.

## Alternatives Considered
- **Temporal**: Provides durable workflows, automatic retries, and visibility. But it requires a Temporal server cluster (3+ pods), adds ~500ms latency per workflow step, and introduces a significant operational dependency. Rejected for v1 — the complexity is not justified when PostgreSQL SKIP LOCKED provides the core guarantee we need.
- **Redis + worker pool (e.g., Asynq, Faktory)**: Adds Redis as a dependency. Provides faster polling than PostgreSQL but introduces a new failure mode (Redis unavailability). Since our job source-of-truth is already PostgreSQL (subscriptions, dunning runs), adding Redis as an intermediary creates data consistency concerns. Rejected.
- **SQS/PubSub**: Cloud-native but creates vendor lock-in and requires event-driven refactoring. Billing cycles are naturally periodic (run every hour), not event-driven (react to each subscription change). Rejected for poor fit.

## Amendment 2026-10-10 (P27): a tick bills everything due

Two claims above were false.

- **"50 subscriptions per tick at 5-minute intervals handles ~600 invoices/hour."** Production ticks hourly (5 minutes is local dev only), so the cap was 50 invoices per hour per mode. 20,000 subscriptions due on the 1st took about 17 days to invoice.
- **"Adding a second replica with SKIP LOCKED doubles throughput."** Every singleton loop has run on a leader lease since ADR-114. One replica leads billing at a time, and a second replica adds no billing throughput.

**Change.** `RunCycle` now drains: it bills page after page of `batch` due subscriptions until a page comes back empty. `batch` is now the page size, not a per-tick cap. The manual `POST /v1/billing/run` and test-clock Advance use the same loop (`drainDue`), as ADR-065 already did for the threshold scan. Each subscription is attempted at most once per run. A subscription still due after its attempt is excluded from later pages in SQL (`NOT (id = ANY(exclude))`). Without that, a persistently failing subscription is the oldest due row and leads every page, ahead of the healthy ones.

**What a long tick costs.**

- The rest of the billing tick waits for the drain: reconcilers, charge retries and the test-mode pass. The dunning loop is a separate role and keeps running.
- The lease does not expire, because ADR-114 heartbeats every 3 s for the whole tick.
- The replica's liveness stamp (`/health/ready`, `hardcount_scheduler_last_run_timestamp_seconds`) normally fires only between ticks. The drain now stamps it after every page. Without that, a drain longer than 2× the interval reads as a stalled scheduler. A tick wedged inside one subscription completes no page, so it still goes stale. *(Amended 2026-10-13: when this was written a stale stamp also made `/health/ready` answer 503, which on a single replica took the API out of the load balancer. A stale stamp now shows in the `/health/ready` body and in the metric only; the status code stays 200.)* *(Amended 2026-12-24: the stamp, its metric and the `scheduler` line of `/health/ready` are gone. They said a loop was polling, also while billing was paused. `hardcount_leader_last_tick_age_seconds` says when billing last ran.)*
- `hardcount_leader_last_tick_age_seconds{role="billing"}` grows during a long drain, the same as for a wedged tick. `hardcount_billing_due_subscriptions{mode}` tells the two apart: it falls during a drain and stays flat when the tick is wedged.

**No circuit breaker.** A drain does not stop after N consecutive failures. A breaker would bring back the head-of-line block this change removes: a run of failing subscriptions at the front would end the tick before the healthy ones. The broad failures that could make a whole-set drain expensive are already handled. A tax provider outage defers the invoice's tax (`tax_status=pending`) instead of failing the subscription. A database outage fails the page fetch, which ends the drain.

**Deferred: billing subscriptions in parallel.** The drain is serial, and each subscription's close includes its inline charge (a Stripe round trip). Drain time therefore grows with the number of subscriptions due at once. Trigger to revisit: `hardcount_billing_cycle_duration_seconds` p95 approaching the billing interval.

## Amendment 2026-10-12 (ADR-119): a failing subscription waits, then parks

The 2026-10-10 amendment says a subscription still due after its attempt is
left out of later pages of the same run, and is attempted again on the next
run. The first half still holds. The second half changed.

**Change.** A failed attempt on a wall-clock subscription is now saved on the
subscription row ([ADR-119](119-billing-failure-record-keyed-to-the-due-instant.md)).
The due scans skip that subscription until its next attempt is due: 15 minutes
after the first failure, then 1 hour, 4 hours, 12 hours, and 24 hours three
times. The eighth failure parks it, and no run attempts it again until an
operator calls `POST /v1/subscriptions/{id}/retry-billing`.

**What this changes in the text above.**

- "Each subscription is attempted at most once per run" still holds. A failing
  subscription is now also not attempted on every run.
- The in-run exclude list stays. It covers the failures that are not saved: an
  interrupted run, a lost database connection, a serialization or deadlock
  abort, and every subscription on a test clock.
- `POST /v1/billing/run` follows the same rule. It skips waiting and parked
  subscriptions, so it no longer "bills everything due" for a tenant that has
  a failing subscription.
- `hardcount_billing_due_subscriptions` and
  `hardcount_billing_oldest_due_age_seconds` leave out subscriptions with a saved
  failure. Those are counted by `hardcount_billing_failing_subscriptions`.
- **"No circuit breaker" still holds for the run.** A run does not stop after
  N consecutive failures. The bound is per subscription: eight failed attempts
  on one piece of due work. A broad fault parks nothing before 3 days 17 hours.

## Amendment 2026-12-16: the credit ledger's lock

The Decision's line on credit ledger writes no longer holds. Writes for one
customer wait on the customer's credit lock, a transaction-scoped advisory
lock ([ADR-004](004-event-sourced-credit-ledger.md)), and no longer lock the
customer's ledger rows `FOR UPDATE`.

## Amendment 2026-12-23 (ADR-119): a failing subscription is tried on every run

The waits and the parking of the 2026-10-12 amendment are removed
([ADR-119](119-billing-failure-record-keyed-to-the-due-instant.md#amendment-2026-12-23-every-run-tries-again)).
A failing subscription is attempted once per run, as the 2026-10-10 amendment
says, by `POST /v1/billing/run` too.

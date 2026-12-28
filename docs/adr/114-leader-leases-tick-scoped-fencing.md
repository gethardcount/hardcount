# ADR-114: Leader election is a row, not a session — tick-scoped leases with fencing tokens

**Status:** Accepted (2026-08-30) — cutover shipped in PR-D of this arc; PR-E added the PgBouncer transaction-mode CI job and the measured failover numbers (SIGKILL 9.5 s, severed link 9 s — `docs/dev/records/failure-correctness-2026-08.md` §5)
**Date:** 2026-08-30
**Amended:** 2026-08-30 — migration 0175 adds `not_before` (cooldown after a lost tick) so `last_tick_*` means completed ticks only (sweep S5)
**Amended:** 2026-10-08 (a panicked tick is released as not completed).
**Amended:** 2026-10-19 (a panic stops one step, not the tick; a panicked tick waits one full interval).
**Amended:** 2026-11-05 (`invoice.finalized` is queued in the transaction that inserts the invoice).
**Amended:** 2026-11-08 (the boundary plan apply returns every live item, and its audit rows follow the swapped items).
**Amended:** 2026-11-30 (billing thresholds are removed: the billing tick has no threshold scan, fire or `subscription.threshold_crossed` event; see the [amendment](#amendment-2026-11-30-no-threshold-scan-in-the-billing-tick)).
**Amended:** 2026-12-27 (the claims no longer check the fencing token; see the [amendment](#amendment-2026-12-27-the-claims-check-no-token)).
**Partly superseded:** by [ADR-115](115-one-closer-for-the-billing-period.md) on 2026-08-30 (the billing-period watermark compare-and-swap).
**Amends:** ADR-006 (background scheduler; the leader gate it assumed), ADR-072 (transport lease model — unchanged, now composed with a leader fence), ADR-073 (boot contract — `VerifyAdvisoryLockTopology` retired)
**Plan of record:** [docs/dev/records/ha-readiness-2026-07-06.md](../dev/records/ha-readiness-2026-07-06.md) (2026-08-30 header) · velox-ops `ha-program-2026-08-30.md`

## Summary

Five background jobs must run on only one replica at a time: billing, the
webhook and email outbox dispatchers, webhook delivery, and the low-credit
warning. Each job now
has one row in the `leader_leases` table, which a replica claims for one tick
with a single SQL statement on the database clock, renews every 3 s while the
tick runs, and releases when the tick ends. The claim returns a fencing token,
and each job's claim query checks it with `leader_fence`, so a replaced leader
claims nothing; a lost renewal cancels the tick's work. Only those five claim
queries are fenced: work already in flight completes through the existing row
compare-and-set checks and idempotency indexes, so outbound events stay
at-least-once across a takeover. This replaces Postgres session advisory locks,
which tied leadership to a TCP session, had no fencing, and failed behind
PgBouncer transaction mode. Operators pause a job with `leader_pause` and
inspect `leader_status`; a dead leader's job can be claimed within 10 s of its
last heartbeat and is running elsewhere within 15 s.

**Since 2026-12-27 the claims check no token.** The lease, its renewals, the
pause and the 6-second stop are as described; what keeps work from being done
twice is each row's own claim.

## Context

Five singleton roles run once per tick cluster-wide — billing, dunning, the
webhook outbox dispatcher, the email outbox dispatcher, and the webhook
delivery/retry worker. Since ADR-006 each tick is gated by a **session-scoped
Postgres advisory lock** (`pg_try_advisory_lock` on a pinned connection,
`internal/platform/postgres/advisory_lock.go`). That primitive carried three
costs that the N ≥ 2 production posture (decided 2026-08-30) turns from
theoretical into routine:

1. **Liveness is a TCP session.** A leader whose host vanished held the lock
   until TCP keepalives expired — 2h11m on the shipped defaults — and every
   replica skipped every tick with no error (#797, found by analysis; bounded
   to ~90 s by #800 with keepalive tuning plus a 100-line boot prober that
   exists only to detect the primitive's own fragility).
2. **No fencing.** A leader that was superseded (Postgres failover freed its
   lock while its tick kept running on other connections; a frozen process
   that resumed) could keep issuing statements. Money converged through
   row-level CAS and idempotency indexes; non-CAS effect-firers could
   duplicate (HA-readiness hazard 5).
3. **Not pooler-safe.** Session locks strand under PgBouncer transaction mode
   and RDS Proxy — PgBouncer's own feature matrix rates them "Never" — so the
   server refused to boot behind them (`docs/ops/postgres-requirements.md`), a
   real cost for a product sold as "self-host in your VPC".

## Decision

Leadership becomes a **row per role** in a new table, driven by
**single, self-contained SQL statements evaluated on the database clock**,
with a **fencing token** that every leader-only claim statement proves in its
own snapshot.

### Schema (migration 0174 — re-claim the number at PR time)

`leader_leases(role PK CHECK (role IN (…five roles…)), holder_token BIGINT
NOT NULL, holder_id TEXT, acquired_at, expires_at, last_tick_ended_at,
last_tick_holder, paused_at, paused_by, pause_reason)` with CHECKs that a
held row has a holder and an expiry, and a paused row is unheld. Five rows
are seeded with an epoch-millisecond token so a rollback + re-apply reseeds
above any token ever issued. `leader_fence(role, token)` is a `STABLE` SQL
function (`EXISTS … holder_token = token AND paused_at IS NULL AND expires_at
> now()`); `leader_status` is a view for operators; `leader_pause` /
`leader_unpause` are SQL functions callable from any psql session.
`hardcount_app` gets `SELECT, UPDATE` on the table and `EXECUTE` on the
functions — never ownership, never `INSERT/DELETE`. No `tenant_id`: the table
sits outside the RLS fence like `schema_migrations`.

### The four statements (all autocommit; no `SET`, no session state, no `BEGIN`)

- **ACQUIRE** — once per poll: `INSERT … ON CONFLICT (role) DO UPDATE SET
  holder_token = holder_token + 1, holder_id = $2, acquired_at = now(),
  expires_at = now() + TTL WHERE paused_at IS NULL AND (expires_at IS NULL OR
  expires_at <= now()) AND (last_tick_ended_at IS NULL OR last_tick_ended_at
  <= now() - interval) RETURNING holder_token`. Racing replicas
  serialize on the row lock; the loser's `WHERE` re-evaluates against the
  winner's row. 1 row = lead this tick; 0 rows = not due, held, or paused.
- **RENEW** — every 3 s while the tick runs, 2 s statement timeout: `UPDATE
  … SET expires_at = now() + TTL WHERE role = $1 AND holder_token = $2 AND
  holder_id IS NOT NULL`. 0 rows is **definitive loss**
  (takeover, release, or pause) → the work ctx is cancelled with cause
  `ErrLeaseLost`. A statement error is a missed beat, not loss.
- **RELEASE** — after work returns (normal, panicked, or cancelled),
  on a 2 s background ctx: clears the holder; stamps `last_tick_ended_at`
  only if the tick completed, so an interrupted tick leaves the role due —
  with a fixed cooldown (`now() + min(interval, 60 s)`) so a slow database
  cannot turn the hourly tick into a partial tick every few seconds.
- **PAUSE / UNPAUSE** — `SELECT leader_pause('email_outbox', 'who', 'why')`
  nulls the holder and sets `paused_at` in one statement: the fence is false
  from the commit instant, the holder's next RENEW returns 0 rows (≤ 3 s), and
  ACQUIRE is refused cluster-wide. Unpause leaves the role due at the next
  poll. This replaces the psql `pg_advisory_lock(7654000x)` pause trick in
  MANUAL_TEST, which required a session held open.

### Fencing boundary: the five claim funnels

The token travels in ctx (`leader.WithToken`); a leader-only store method
calls `leader.Fence(ctx)` and returns `ErrNoToken` if absent — **no silent
unfenced fallback**. Each of the five claim statements carries `AND
leader_fence($role, $token)` in its innermost `WHERE`, so a stale leader's
claim returns zero rows within the claim's own snapshot:
`subscription.GetDueBilling` (billing), `dunning.ListDueRuns` (dunning),
`webhook.ProcessBatch` claim (webhook_outbox), `email.claimBatch`
(email_outbox), `webhook.ListPendingDeliveries` (webhook_delivery).

Deliberately **not** fenced: completions already in flight (they land through
the existing row CAS — `ErrStaleDeliveryMark`, the outbox marks, the dunning
CAS, `ClaimAutoCharge`'s lease column, `idx_invoices_billing_period_dedup`);
the eight secondary sweeps and reconcilers (CAS/idempotency-guarded or shared
with non-leader callers; fencing them would be a second mechanism for a
closed hazard); operator-path methods (`RunCycleForTenant`, replay).
*(Amended 2026-11-10, #1661: this list named email `markCAS`, a check on
`status = 'pending'` alone. It now names the marks of both outboxes. Each
mark checks the row's status, and none checks the leader token. A retry or
give-up mark also matches the `attempts` its claim returned. The sent and
skip marks do not. See
[ADR-072](072-transport-lease-model.md#amendment-2026-11-10--what-each-mark-may-change).)*
The one
named non-CAS effect-firer reachable from a leader tick —
`ClearPauseCollection` → `subscription.collection_resumed` — becomes a CAS in
PR-B (the clear reports whether it changed the row; the event fires only if
it did), and the subscription period writer is guarded against a resumed
stale leader's in-memory work. *(Amended 2026-10-25, #1384: the
resumers no longer call `ClearPauseCollection`. They clear through
`ResumeLiftedPause`, a CAS on the pause they listed; see the effect-firer
table below.)* *(Amended 2026-08-30, ADR-115: the monotonic
guard this sentence first named — `UpdateBillingCycleTx … AND next_billing_at
< $new` — never shipped and would have been wrong: a plan swap and a
threshold reset truncate a period, moving the watermark backward on purpose.
Every period writer now proves the (status, period start, watermark)
snapshot it read, in the first statement of the transaction that also
inserts the invoice; a truncation from a fresh snapshot is accepted, any
write from a stale one is refused.)*

### Runtime (`internal/platform/leader`, hand-built, ~200 LOC)

Compiled-in constants, like the tick interval: `LeaseTTL = 10 s`,
`HeartbeatEvery = 3 s`, `StatementTimeout = 2 s`, `AbandonAfter = 6 s`,
`MaxPoll = 5 s`; a unit test pins `AbandonAfter + StatementTimeout <
LeaseTTL`. `Manager.Lead(ctx, role, interval, work)` is the parameter
`scheduler.Run` takes (the `scheduler.Gated` refactor's slot): ACQUIRE → run
`work` with a ctx carrying the token, a heartbeat goroutine on its own root
renewing every 3 s → RELEASE on a background ctx so a cancelled parent cannot
skip it. The heartbeat anchors `lastAck` at the RENEW **send** instant on the
monotonic clock and evaluates `AbandonAfter` **before** issuing the next
RENEW, so "no statement of ours starts after the abandon" holds with a real
margin. No app timestamp is ever compared with a DB timestamp. (Until
2026-12-27 both statements also returned `now()`, for a log line about clock
drift that nothing used.)
`hostname:pid:8hex` identifies the holder (observability only; never part of
the fence).

### Role model

Per-role leases, five rows, five independent leaders: operator pause is per
role (pausing the email dispatcher during an SMTP key rotation must not stop
billing), the codebase already runs billing and dunning under separate keys
so one replica can run dunning while another finishes a long billing half,
and tick-scoped leases spread roles across replicas by construction (no
rebalancing to build).

### Observability

`SELECT * FROM leader_status` answers "who leads what, since when, expires
when, paused by whom" from any replica. Prometheus: `hardcount_leader_last_tick_age_seconds{role}`
(cluster fact, scraped from the table by any replica; an error/never-ran
state is exported separately, never as a negative the alert would ignore),
`hardcount_leader_paused{role}`, `hardcount_leader_lease_lost_total{role,reason}`
(the named trigger instrument for revisiting the TTL). Transition-only INFO
logs move into the leader package. No doctor check: every reachable row
state is legal or self-heals (the ACQUIRE upsert recreates a missing row;
pause has an alert).

### Rollout

No transition code. Migration 0174 must precede any new replica
(`CheckSchemaReady` enforces it). Old replicas gate on session keys, new on
the table, neither sees the other — so for THIS one upgrade the documented
procedure is Kubernetes `strategy: Recreate` (or `maxSurge: 0`) / compose
`up -d`; the reference stack is N=1. A transaction-scoped advisory-lock bridge
(~40 LOC) was designed and parked with a trigger (a design partner found on
N ≥ 2 of a pre-ADR-114 release): its cost — an idle-in-transaction connection
per led role for the tick, an `idle_in_transaction_session_timeout` floor on
managed Postgres, and a deletion PR next release — fails the earns-its-place
bar for a defect class with no instance.

## Consequences

- **Failover bound:** a dead leader's role is acquirable ≤ 10 s after its
  last heartbeat and running elsewhere ≤ 15 s; a clean SIGTERM releases
  immediately. Process-death takeover regresses from "<1 ms" (socket EOF) to
  ≤ 10 s — inherent to clock-free, session-free leases; the failure benchmark
  will publish the worse number beside the much better partition number.
- **Pooler support:** the app pool is transaction-pooler safe by
  construction (`set_config(…, true)` RLS GUCs are already transaction-local).
  Only migrations (`LockKeyMigrateHybrid`, session-scoped) and `hardcount migrate`
  keep a direct/session-mode requirement. `VerifyAdvisoryLockTopology`, the
  keepalive bound, the three `Locker` seams and `lock_adapter.go` are
  deleted in PR-D; `docs/ops/postgres-requirements.md` is narrowed, not
  deleted. Proof, not prose: PR-E runs the leadership and claim suites through
  a PgBouncer transaction-mode service container in CI.
- **Split-brain, stated per path:** fenced funnels → the fence; in-memory
  completions → row CAS / idempotency index; the detached collect legs
  (`WithoutCancel` Stripe charge under its own 30 s timeout) → ownership +
  `ClaimAutoCharge` + the attempt-sequence idempotency key. Residual: a
  frozen process that resumes may complete one already-started non-claim
  statement — outbound events remain at-least-once across a takeover
  (documented since ADR-040).
- **Effect-firer audit (owed before hazard 5 reads CLOSED):** every
  `dispatchEvent`/`Enqueue`/audit write reachable from `runBillingCycleForMode`
  and `runCrossModeCleanup`, classified CAS-gated or not, recorded here as
  an amendment by PR-B/PR-D; any non-CAS firer gets a changed-rows gate in
  PR-B's shape.
- **Operators:** pause/unpause is SQL from any session; `leader_status` is the
  first query in the runbook; the partition drill is rewritten around the
  table; MANUAL_TEST's three pause boxes move to `leader_pause`.

## Alternatives considered

- **`cirello.io/pglock`** (121★, 28 importers): read the source — staleness is
  measured on the contender's app clock, not `now()`; `FailIfLocked` (the
  per-tick shape) can never take over from a dead leader; a config typo
  closes the shared pool; lib/pq coupling. It hands back the hard part.
- **River's elector**: internal package, Go ≥ 1.26 from v0.45.0, brings a
  job-queue schema Hardcount does not use.
- **One global leader**: loses per-role pause and the billing/dunning
  independence already relied on; concentrates every tick on one replica.
- **Full token threading through every money writer**: the site-set is every
  store method the five roles touch (~40 functions) and it would make
  completions refuse to land; the existing CAS layer already covers them.
- **Fencing at `BeginTx` / `FOR SHARE` on the lease row**: universal but
  holds a lock across every leader-tick transaction and couples the fence to
  transaction shape; rejected for the five-funnel form.
- **Tighten advisory-lock keepalives** (drill-measured 13–21 s): inside the
  old design, but leaves the pooler refusal and the session-liveness class.

## Test locks (planned; filled in with measured results at PR-C/D/E)

Real Postgres: two managers contend (exactly one leads per role); leader
killed without release → takeover within TTL, measured; stale token claims
nothing on each of the five real stores (one table-driven test, each row
mutation-verifiable by deleting the fence predicate); pause mid-tick cancels
within one heartbeat and refuses acquire; unpause resumes at next poll; clean
shutdown releases immediately; `TestLease_RolesSeededMatchGoConstants` pins
the Go role list to the CHECK constraint. CI: `test-pgbouncer` job
(transaction mode) running the same suites; the advisory-lock tests failing
through it first is the negative control. Drill: `scripts/partition-drill.sh`
rewritten; `docs/dev/records/failure-correctness-2026-08.md` §leader numbers marked
superseded until re-measured.

## Amendment 2026-08-30 (PR-B) — effect-firer audit and the two CAS fixes

The gate condition for hazard 5 reading CLOSED was an enumeration of every
external effect reachable from a leader tick, classified by what stops a
superseded leader from firing it twice. Enumerated from
`billing/scheduler.go` (`runBillingCycleForMode`: reconcilers,
`RetryPendingCharges`, `EnrollStalledForDunning`, `ScanThresholds`,
`ProcessExpiredTrials`, `ProcessExpiredPauseCollections`, `RunCycle`;
`runCrossModeCleanup`; `ProcessDueRuns`):

| Effect | Site | Guard |
|---|---|---|
| `invoice.finalized` webhook (cycle, threshold, cancel-final) | `billing/engine.go` `dispatchInvoiceFinalized` | fires only after the invoice INSERT succeeded; a second creator hits `idx_invoices_billing_period_dedup` → `ErrAlreadyExists` → returns before the dispatch (`threshold_scan.go:812-816`) |
| `subscription.pending_change.applied` webhook + audit | `billing/engine.go` after `ApplyDuePendingItemPlansAtomic` | the store returns ONLY the rows its conditional `UPDATE … RETURNING` transitioned (`subscription/postgres.go`); a stale leader gets an empty slice and fires nothing |
| `subscription.threshold_crossed` webhook + audit | `billing/threshold_scan.go:915` | after the fire-once probe + invoice idempotency index; `ErrAlreadyExists` returns `(false, nil)` before the dispatch |
| `subscription.trial_ended` / lifecycle webhooks | `subscription/postgres.go:854,961` `enqueueLifecycle` | enqueued **in the transition's transaction** (`ActivateAfterTrial` CAS on status; `ErrInvalidState` for the loser) |
| `credit.balance_*`, `credit.commit_retired` | `credit/postgres.go:60-83,1087` | in-tx with the ledger append (`ExpireGrantAtomic` CAS) |
| `invoice.paid`, `payment.succeeded`, `payment.failed` | `invoice/postgres.go:917,1131,1151` | in-tx with the settle CAS (`transitioned` / `firstForThisPI`) |
| `dunning.*` webhooks, warning/escalation emails, timeline rows | `dunning/service.go` (`fireEvent` callers at :398/:1028/:1269; emails :1476/:1505) | every transition is `UpdateRunIfActive(run) (applied bool)` and the effect fires only when `applied` (:621,:764,:968,:992); the one `_`-ignored call (:652) is the transient-skip **rewind**, which fires nothing — and, since ha-8 (2026-08-31), the same write proves the attempt count it was derived from (`AND attempt_count = $expected`), so a superseded tick's stale write can neither record nor rewind an attempt |
| `payment.failed` email + `payment_setup_request` email from the auto-charge sweep | `billing/engine.go` collect legs | per-invoice `ClaimAutoCharge` lease (m0141) + the `NoPMNotifiedAt` marker |
| `subscription.collection_resumed` webhook + audit | `subscription/postgres.go` `clearLiftedPauseTx`, reached by the resumers (`ResumeLiftedPause` from `ProcessExpiredPauseCollections[ForClock]`) and, on the dunning tick, by `SetDunningPause` when the pause it finds has lifted | **was unguarded — fixed in PR-B; changed in #1384:** the clear is a CAS on the pause the caller read (`resumes_at`, still lifted, same setter), and the event and audit row are written in the clear's transaction (ADR-036). A miss writes and announces nothing. *(PR-B's predicate `AND pause_collection_behavior IS NOT NULL` on `ClearPauseCollection` is gone: the operator's clear now takes the row lock first (`lockSubForPauseTx`), and that lock serializes it with every other pause writer.)* |
| `subscription.collection_paused` webhook + audit (dunning's pause) | `subscription/postgres.go` `SetDunningPause`, from the dunning tick's final action | written in the pause's transaction, after the row lock (`lockSubForPauseTx`); only when this call paused (`DunningPauseWritten`). A superseded tick that retries finds the pause in force (`DunningPauseAlreadyHeld`) or the invoice paid (`DunningPauseInvoiceSettled`) and writes nothing (#1384) |
| billing-cycle period write | `billing/engine.go` `commitPeriodClose`, `handleTrialState`; `billing/threshold_scan.go` `fireThreshold`; `subscription/service.go` `applyCrossIntervalPlanSwapTx` | **was unguarded — fixed in PR-B, superseded by ADR-115 (2026-08-30):** every period writer runs `ClosePeriodTx`, one UPDATE that row-locks the subscription and proves the (status, period start, watermark) snapshot the writer read, as the FIRST statement of the transaction that also inserts its invoice. Plan swaps and threshold resets go through the same CAS — they truncate from a fresh snapshot, which the CAS accepts; a stale write is refused. `ErrWatermarkMoved` → the loser wrote nothing (the engine re-reads once; the swap returns 409 `subscription_period_moved`) |
| Stripe calls from reconcilers (tax retry/reversal, payment_unknown, refunds) | `billing/tax_retry.go`, `creditnote/service.go`, `payment/reconciler.go` | idempotency keys per object (`hardcount_tax_rev_<cn>`, `inv_taxrev_<inv>`, attempt-sequence PI keys) + CAS marks; Stripe dedups the second call |
| audit rows | everywhere | evidence, not money; a duplicate row is noise the reader tolerates — deliberately not gated |

Verdict: after PR-B no effect reachable from a leader tick fires without a
conditional write in front of it. Hazard 5 reads CLOSED in the HA-readiness
doc from this PR. The two fixes are pinned by real-Postgres tests
(`TestClearPauseCollection_CASOneWinner` — 20 racing clearers, exactly one
winner; `TestClosePeriodTx_CASOneWinner`, which replaced
`TestAdvanceBillingCycle_StaleWatermarkIsNoOp` at ADR-115) and by
service/engine unit tests, each mutation-verified.

## Amendment 2026-10-08 — a panicked tick is released as not completed

The RELEASE rule above ("stamps `last_tick_ended_at` only if the tick
completed") was not what shipped for panics. The runner recovered the panic
*inside* the work closure, so `Lead` saw a normal return and released the
tick as completed. A tick that panicked on every run (one malformed row with
no per-item recover) therefore stamped a fresh completion each interval:
billing or dunning could halt for every tenant while
`hardcount_leader_last_tick_age_seconds` stayed healthy. Found by the 2026-10-08
lease correctness review (finding L1).

Fix: the runner's `recover` now wraps `gate.Lead`, as this section always
assumed, so the panic unwinds through `Lead`. `Lead` records whether work
returned. If it did not, it releases with outcome 3 (failed), which is the same
SQL branch as a lost lease: `last_tick_*` untouched, `not_before = now() +
min(interval, 60 s)`. It then reports `reason="panicked"` on
`hardcount_leader_lease_lost_total` and lets the panic continue to the runner,
which logs it with the stack. A deterministic panic now retries at most once
per cooldown, pages on the lease-lost counter at once, and ages the stall
gauge. Each retry re-runs the tick's work up to the panic point; every effect
there is CAS- or key-guarded (the effect table above), so the cost is load,
not duplicated money. *(Corrected 2026-10-19: not true for dunning. A retry
records its attempt before the charge, so each rerun spent an attempt, and
charged the card again once a decline had released the hold. See the
amendment of that date.)* A panic in a tick whose lease was already lost reports
only the loss reason, once. The counter's role as the TTL-revisit trigger
(Observability above) counts only the lost-lease reasons: `panicked` is a
code or data defect and `paused` an operator action, so both are excluded. Pinned by `TestLease_PanickedTickIsNotACompletion` (real Postgres) and
`TestRun_PanicUnwindsThroughTheGate`, both mutation-verified.

## Amendment 2026-10-19 — one more `invoice.finalized` site, outside the leader

The effect table (2026-08-30) lists the engine's `invoice.finalized` sites.
Another site sends the same webhook: the proration invoice of a mid-period
upgrade, seat increase or added item (#1279). An API request sends it, not a
leader tick, through `Engine.DispatchInvoiceFinalized` once the item-change
transaction commits. That transaction also writes the finalize audit row.
A retried change hits `idx_invoices_proration_dedup`, returns the invoice
the first attempt made, and sends nothing.

## Amendment 2026-10-19 — a panic stops one step, not the tick

The 2026-10-08 amendment made a panicked tick visible, but the tick still
ended at the panic. The real trigger is a nil dereference on one unusual
row, as in flexprice #1615 (#1299 had to add a nil-client guard "instead of
panicking the tick"). Such a panic stopped every later step, the test-mode
pass and the cleanup, for every tenant. The next tick, 60 s later, panicked on the same
row, so nothing was billed or charged until a hotfix. In dunning it was
worse than load: a retry records its attempt before the charge, so a panic
in the retry skipped both the rewind and the reschedule. Each rerun spent
another attempt, charged the card again once a decline had released the
charge hold, and within minutes exhaust-on-entry fired the final action
(cancel, pause or write-off). Found by the 2026-10-19 loops review (G1).

What changed:

1. **One guard, `scheduler.Panics`.** Each billing step, each reconciler,
   each cleanup call and each dunning tenant runs under it. A step that
   panics stops; the guard logs the panic with its stack and the step or row
   (`step panicked; running the rest`), keeps the first, and the other steps
   run. `runBillingHalf` and `runDunningHalf` raise the first panic again at
   the end, so `Lead` still releases the tick as panicked and the lease-lost
   counter pages. The livemode asserts stay outside the guards. A panic logs
   that line once per guard it passes on the way up; the first has its own
   stack. `Reconciler.Run` and a dunning batch log the errors they
   collected before they raise a panic again, since the panic drops their
   return (the billing run's per-subscription failures are logged where
   they happen, by `attemptSub`). The other three roles are
   unchanged: a panic ends their tick, with the stack on `scheduler panic
   recovered`.
2. **The billing run bills past a panicking subscription.** `attemptSub`
   saves the failure as before; the run (`drainDue`) leaves that
   subscription out, bills the rest, and raises the panic at the end. The
   operator's run and the test-clock catch-up use the same drain.
3. **Each payment-reconciler sweep guards each row.** The stale-hold,
   unknown, processing, parked and hosted-session sweeps all list the least
   recently checked rows first, and stamp a row only once its check is
   done. So a row whose check panicked came back first on every tick and
   stopped the rows behind it. A check that panics now counts as failed, and its
   row is stamped so it rotates. `Reconciler.Run` raises the panic only
   after its last sweep. Every charge claim refuses an `unknown` invoice,
   so this sweep (or a webhook) is its only way out, as it is for a stale
   hold.
4. **A panic in a dunning retry is rewound.** It goes through the guarded
   transient-skip rewind, so the run is as it was listed. It is then raised
   again, after the batch has processed its other runs. This is the same rule as
   "only a definite decline counts", applied to a panic.
5. **A panicked tick waits one full interval.** RELEASE outcome 3 sets
   `not_before = now() + interval`. With 1-4, every other step and row has
   already run in the panicked tick. A 60 s rerun would only re-drive the
   rows that panic: in billing, 60 times the Stripe reads, threshold scans
   and charge-queue writes an hour. An hourly rerun also gives the paged
   operator time to pause the dunning run that panics (the runbook says
   how; pausing the role would stop dunning for every tenant). A lost
   lease keeps `min(interval, 60 s)`, and so does a lost tick whose work
   then panics on the cancelled ctx: `Lead` checks the lost cause first,
   as its single `onLost` report already did. A tick a shutdown cancelled
   is released as interrupted even if its work then panicked, so a deploy
   (often the one with the fix) adds no wait; the panic is still reported.
   Roles faster than 60 s are unchanged.
6. **`hardcount_leader_lease_lost_total{role, reason="panicked"}` starts at 0.**
   The page row is `increase(...[1h]) > 0`, and a series first exported at 1
   has no earlier sample, so the first panicked tick after a start never
   paged. Only `panicked` is created at boot; a `heartbeat_timeout` series
   would page on one timeout, which waits for the heartbeat fix (RL-F2).

After the fix for a panic ships, the role still waits out its `not_before`.
To run it at once: `UPDATE leader_leases SET not_before = NULL WHERE role =
'<role>'`. `leader_unpause` does not clear `not_before`.

Pinned by `TestScheduler_StepPanic_RestOfTheTickRuns`,
`TestBillingFailure_PanicIsRecordedThenRepanics`,
`TestProcessDueRuns_RetryPanic_RewindsAndRunsTheRest`,
`TestStaleHold_PanickingCheck_RestOfTheRunGoesOn`,
`TestReconcile_PanickingRow_RotatesAndTheRestGoesOn`,
`TestLease_PanickedTickIsNotACompletion` and
`TestLease_PanicAfterShutdownReleasesAsInterrupted` (real Postgres), and by
unit tests for the reconcilers, the hosted sweep, the dunning tenants, the
errors a re-raised panic would drop, and the pre-created series.

## Amendment 2026-11-05 — `invoice.finalized` is queued in the insert's transaction

The effect table's `dispatchInvoiceFinalized` and the 2026-10-19
amendment's `Engine.DispatchInvoiceFinalized` are gone. The invoice store
queues `invoice.finalized` on the transaction that inserts an invoice born
finalized (`createWithLineItemsInTx`): the cycle close, the threshold fire,
the cancel's final invoice and the proration invoice alike (P1-01, ADR-040
amendment). The guard is unchanged and now holds by construction. A closer
whose insert fails or rolls back queues nothing, and a closer whose
transaction commits cannot lose the event to a lost lease or a crash after
the commit.

## Amendment 2026-11-08 — the engine's subscription events are queued in their transactions

The effect table's `subscription.pending_change.applied` and
`subscription.threshold_crossed` rows describe a dispatch after the commit,
which is gone, with `Engine.SetEventDispatcher`. The subscription store
queues `pending_change.applied` in `ApplyDuePendingItemPlansAtomic`'s
transaction, one per swapped item, with the plan it left read under the
subscription row lock. The threshold fire queues `threshold_crossed` on its
fire transaction (`SubscriptionReader.EnqueueEventTx`), after the invoice
insert (P1-01, ADR-040 amendment). The guards are unchanged: a stale
leader's apply swaps no row, and its threshold fire rolls back at the period
check or the invoice's unique index, so it queues nothing. A tick whose
transaction commits cannot lose the event to a lost lease or a crash after
the commit.

## Amendment 2026-11-08 — the boundary plan apply returns every item

`ApplyDuePendingItemPlansAtomic` now returns every live item of the
subscription, read on its transaction after the swap, beside the changes it
applied (`subscription.AppliedPlanChanges`). The period close bills those
items, so an item without a due change is no longer left off the invoice
(#1620). The effect table's guard for the audit rows now holds for
`Swapped`: it lists only the rows the swap's `UPDATE … RETURNING` moved, so
a stale leader's apply lists none and writes no audit row. The engine writes
one audit row per entry, naming the plan the item left as read under the
subscription row lock, as the store's events do.

## Amendment 2026-11-09 — the dunning webhooks are queued in their run writes

The effect table's `dunning.*` row names `fireEvent` callers, which are gone,
with `dunning.Service.SetEventDispatcher`. The dunning store queues
`dunning.escalated` in the escalation's transaction (`EscalateRun`), and
`dunning.resolved` in the transaction of the resolve's compare-and-set, for
its winner only (`ResolveRun`) (P1-01, ADR-040 amendment). The guards are
unchanged: a stale tick's escalation write applies to no row, and a resolver
that loses the compare-and-set writes nothing, so neither queues an event. A
tick whose write commits cannot lose its event to a lost lease or a crash
after the commit.

## Amendment 2026-11-11 — a sixth role, `testclock_catchup`

The test-clock catch-up is a leader-leased role
([ADR-140](140-test-clock-catchup-is-a-leader-role.md)). Migration 00226 adds
`testclock_catchup` to `leader_leases`' role CHECK and seeds its row, so
there are six singleton roles where the Context above counts five. Its claim
funnel is `testclock.PostgresStore.ListAdvancingForCatchup`, and its writes
to the clock row (`SaveAdvanceSummary`, `CompleteAdvance`, `MarkFailed`)
also prove the fence. Like the billing role, some of its phase work runs on
detached contexts that can outlive a deposed tick; the per-row guards that
cover a billing takeover cover it the same way.

## Amendment 2026-11-30: no threshold scan in the billing tick

Billing thresholds are removed (migration 00259). The billing tick no
longer runs `ScanThresholds`, so these parts of the effect table and its
amendments are gone: the threshold fire in the `invoice.finalized` row and
in the amendment of 2026-11-05, the `subscription.threshold_crossed` row
and its part of the amendment of 2026-11-08, and `fireThreshold` in the
period-write row. The threshold scans named in the amendment of 2026-10-19
are gone too. The guards of the effects that remain are unchanged.

## Amendment 2026-12-27: the claims check no token

The claim statements no longer carry `leader_fence`, and `leader.WithToken`,
`leader.Fence` and `ErrNoToken` are gone. "Fencing boundary" above describes
what was.

**Why.** The fence covered one case: a process frozen past its lease that
wakes and claims beside its successor. Every claim it guarded is already safe
from two processes at once:

| Claim | What makes it safe | Test |
|---|---|---|
| `email_outbox`, `webhook_outbox`, `webhook_deliveries` | `FOR UPDATE SKIP LOCKED`, and a next-try time moved past the claim | `TestP5_ConcurrentClaimersDisjoint`, `TestOutbox_ProcessBatch_ConcurrentClaimersDisjoint`, `TestOutbox_ProcessBatch_SkipsRowsLockedBySibling`, `TestListPendingDeliveries_ConcurrentClaimersDisjoint` |
| Subscriptions due for billing | The close's compare-and-set on the period (ADR-115) | `TestConcurrentBilling_ExactlyOneInvoice`, `TestExactlyOnce_ConcurrentLeaders` |

The other steps of a billing tick never checked the fence. Each has its own
guard: a charge hold, a locked row read again, or a fixed Stripe key.

**What changes.**

- A woken process can claim new rows until its next renew, about 3 s, or
  about 10 s when the database is slow. No other process can claim those
  rows while its claim lasts. Delivery stays at-least-once, as before.
- A pause stops new claims within the same time, not at once.
- The two outbox loops now stop between rows once their tick is told to stop.
  Before, each remaining row failed at once and was marked: a wait and an
  error, or `failed` without being sent if it was on its last try. Now it
  stays pending and is claimed again when its claim ends. The try counts
  either way, because the claim counts it.
- `credit.balance_low` can go out twice for one fall, if a process wakes with
  an old figure and clears the warning. Accepted.

**What stays.** The lease row, `holder_token` (a renew and a release check
it), the pause, and the stop after 6 s without a renew. The SQL function
`leader_fence` stays in the database, unused: an older server still calls it
during an upgrade, or after a rollback to v0.15.0. A later release can drop
it.

# Contributor glossary

Words from the code, the database and the operations docs. You do not need
them to use Hardcount.

### Database access

- **RLS (Row-Level Security)**: A PostgreSQL feature that keeps each
  tenant's data invisible to the others. Tenants share the same tables, and
  each tenant-owned row has a `tenant_id`. A policy shows only the rows that
  match the transaction's tenant, and on mode-aware tables its live or test
  mode, unless the transaction set the bypass flag.
  [More](../adr/003-postgresql-rls-multi-tenancy.md)
- **TxTenant and TxBypass**: The two ways to open a database transaction
  with `db.BeginTx`. TxTenant sets the tenant (and test or live mode), so
  RLS shows only that tenant's rows. TxBypass turns RLS off, so the query
  must filter by tenant itself. Background jobs, sign-in, public links,
  incoming webhooks, reading a tenant's Stripe keys, one signed-in area and
  the restore commands use it ([list](../architecture.md#design-rules)).
  [More](../adr/003-postgresql-rls-multi-tenancy.md#decision)
- **Table and column names behind the words above**:
  - dimensions: the `properties` column of a usage event.
  - cost table: `provider_cost_rates`.
  - saved cards: `payment_methods`.
  - an invoice's billing timezone: `invoices.billing_timezone`.

### Running Hardcount

- **outbox**: A database table of messages waiting to be sent
  (`webhook_outbox`, `email_outbox`). Every webhook event, and the two
  money emails (payment receipt and payment failed) and the team invite,
  are queued inside the transaction that caused them. Other
  emails are queued right after it commits. A background dispatcher then
  delivers each row, with retries. [More](../adr/040-outbox-always-on.md)
- **leader lease**: A row in the `leader_leases` table that lets exactly
  one copy of Hardcount run one tick of a job that must run once across all
  copies (billing, both outbox dispatchers, webhook delivery and the
  low-credit warning, `credit_warning`).
  It is renewed during the tick and released after it.
  It expires 10 seconds after the last renewal.
  [More](../adr/114-leader-leases-tick-scoped-fencing.md)
- **fencing token**: A number for each job in `leader_leases`
  (`holder_token`) that goes up every time a copy takes the lease. The
  queries that claim due work check it with `leader_fence`, so a former
  leader that stalled claims nothing.
  [More](../adr/114-leader-leases-tick-scoped-fencing.md#fencing-boundary-the-five-claim-funnels)
- **hardcount-doctor**: A read-only command that scans a Hardcount database for
  states no correct code could produce, such as invoice totals that do not
  add up. It exits 1 when it finds a problem, or 2 if a check cannot run or
  it reads no customers and no invoices while accounts exist. It runs in CI.
  It reads every account's rows under any database user that can read the
  tables.
  [More](records/product-stability-plan.md)
- **restore marker and restore catch-up**: After a database restore, a row
  in `restore_catchup` (the restore marker) makes `hardcount serve` refuse
  to start. `hardcount restore catch-up` reads the Stripe events since the
  backup, applies them as webhook deliveries, and then deletes the row.
  [More](../adr/135-restore-refuses-to-serve-until-caught-up.md)

### Working on the code

- **site-set (and effect-firer, gated reader)**: Every place in the code
  that touches one state, such as an invoice status. That means each
  writer and each effect-firer (code that sends an email, a webhook, a
  Stripe call or a ledger write when the state changes). It also means each
  gated reader (code that branches on the state), each caller and callee,
  and each crash point.
  [More](money-path-robustness-playbook.md#list-every-place-first)
- **record (of a customer's plan)**: One subscription row. A customer has
  one active record at a time: ending the plan cancels it, and a move to
  another plan cancels it and creates the next one
  (`internal/subscription/plan_change.go`).

### Credit notes and refunds

- **leg (of a note's issue)**: One of the two calls to Stripe made after a
  credit note's issue commits: the card refund and the tax reversal
  (`runPostIssueExternalLegs` in `internal/creditnote/service.go`). The
  issue leg is the first of them, the note's first refund request.
- **press (of Retry refund)**: One run of Retry refund on a credit note, from
  the dashboard's button or the API (`retryPress`).
- **claim (of a refund)**: The write Retry refund makes just before it sends
  a new refund request. The note's refund moves to `unknown` with the
  request's idempotency key, and of two presses that read the same note,
  only one wins it (`ClaimRefundForRetry`).
- **answer (from Stripe)**: A reply in which Stripe ran the refund request:
  a refund, or a refusal. A timeout, a 5xx or a request Stripe never ran is
  no answer. Recording an answer, or a refund the search at Stripe found,
  moves `refund_attempt_seq`, so the next request goes under a new
  idempotency key.
- **room**: What can still go back on an invoice's payment. The invoice's
  room is its total less what its credit notes, and the refunds made in
  Stripe that no note holds, already returned (`documentsRoom`).
- **take back (credit)**: What a credit note on a paid top-up does to unused
  credit: the credit leaves the customer's balance on the note's transaction.
  An unused credit refund takes the credit asked for (`creditToTakeBack`).
  Money returned outside Hardcount takes the credit it paid for
  (`topupHold.takesBackFor`). A note that returns the last of the payment
  takes all of it.

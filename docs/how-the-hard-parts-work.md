# How the hard parts work

Hardcount bills people with one Go program and one Postgres database. There is no queue broker, no Redis and no workflow engine. This page is for a developer who wants to know how the money stays right anyway.

Each section has the problem, what Hardcount does, where that ends, and links to the code and its test. The rules behind it all, and the evidence for each, are in [How Hardcount is built](ENGINEERING.md).

```mermaid
flowchart LR
    R[API requests] --> P[(Postgres:<br/>billing data, outboxes,<br/>leases, idempotency keys)]
    P <--> J[Five background jobs]
    R --> S[Stripe]
    J --> S
    S -- webhooks --> R
    J --> Y[Your server]
    J --> M[Your mail server]
```

| What can go wrong | What stops it |
|---|---|
| An invoice is paid, but its webhook or credit is lost | [One transaction](#1-a-change-and-everything-it-causes-are-saved-together) |
| A message is saved and never sent | [Transactional outbox](#2-a-message-is-never-lost) |
| Two servers run the same job | [Leader lease](#3-one-copy-runs-each-background-job) |
| Two runs bill the same month, or two invoices spend the same credit | [Locks and conditional updates](#4-two-at-once) |
| Stripe took the money and the answer got lost | [Two-step charge](#5-a-card-charge-whose-answer-got-lost) |
| A crash leaves work half done | [Reconcilers](#6-what-a-crash-left-half-done-is-found-and-finished) |
| A client sends the same request twice | [Idempotency keys](#7-a-request-sent-twice) |
| A gateway needs an answer faster than the database can work it out | [The gate](#8-a-fast-answer-from-a-slow-number) |
| Somebody forgets one of these rules | [Tests that hold them](#9-rules-a-test-holds) |

## 1. A change and everything it causes are saved together

**The problem.** An invoice is marked paid, and the server stops before it queues the webhook. Your system never hears of the payment.

**What Hardcount does.** The change and what follows from it commit in one transaction, or not at all. When a customer pays a top-up (an invoice that sells credit), one function, `payInvoice`, saves all of this together:

- the paid invoice, with its number;
- the credit it sold;
- its webhook events;
- the receipt email.

A payment you record by hand saves its audit row there too, and sends no receipt.

**Nothing calls Stripe while a transaction is open.** A slow answer would hold a connection and its locks for as long as it takes. So Hardcount commits, calls Stripe, and then saves the answer in a new transaction.

**A function that is given a transaction uses only that one.** If it took a second connection, it would wait for the pool while holding the first. With as many of them at once as the pool has connections, none could finish. A test refuses such a call.

**Where it ends.** That test covers functions that are given a transaction. For a function that opens its own, code review holds both rules, and load tests cover a few. One write may also be left out: a payment email that cannot be saved is logged and skipped, and the payment is still recorded.

Code: [`postgres_payment.go`](../internal/invoice/postgres_payment.go) · Tests: [`outbox_in_tx_integration_test.go`](../internal/payment/outbox_in_tx_integration_test.go), [`tx_connection_test.go`](../internal/arch/tx_connection_test.go) · Decision: [ADR-040](adr/040-outbox-always-on.md)

## 2. A message is never lost

**The problem.** The message is saved. Now it has to leave, while servers stop and receivers are down.

**What Hardcount does.** Messages wait in tables: this is the transactional outbox. A job sends them in three steps:

1. **Claim.** A short transaction takes a batch with `FOR UPDATE SKIP LOCKED`, and moves each row's next try into the future. That is the claim's lease.
2. **Send,** after that transaction has ended, so no lock on the row is held.
3. **Mark** the result. A late failure changes nothing once another copy has taken the row, or, for a delivery to your server, once that copy has recorded its result.

If the server dies after step 1, the lease ends and the row is claimed again.

Webhooks pass two tables. The first holds the event, and the second one delivery for each of your endpoints, so one endpoint that is down does not hold up another.

| Message | Tries | Then |
|---|---|---|
| Email | 15, over about 52 hours | Set aside and counted |
| Event, to become deliveries | 15, over about 52 hours | Set aside and counted |
| Webhook delivery, to your server | 6, over about 26 hours 36 minutes | Marked failed, and you can send it again |

An email that can never be sent, such as one to a refused address, is set aside at its first try.

**Where it ends.** Delivery is *at least once*. If a server stops after your endpoint answered and before the mark, you get the event again, with the same event ID. Your receiver must skip an ID it has handled.

Code: [`webhook/outbox.go`](../internal/webhook/outbox.go), [`webhook/service.go`](../internal/webhook/service.go), [`email/outbox.go`](../internal/email/outbox.go) · Tests: [`outbox_claim_fence_integration_test.go`](../internal/webhook/outbox_claim_fence_integration_test.go), [`attempt_cas_integration_test.go`](../internal/webhook/attempt_cas_integration_test.go) · Decision: [ADR-072](adr/072-transport-lease-model.md)

## 3. One copy runs each background job

**The problem.** You run two copies of Hardcount, so that one can fail. Both have the same background jobs.

**What Hardcount does.** Each job has one row in `leader_leases`. A copy takes the row for one run of the job, and the others wait. This is a leader lease.

| Job | How often | What it does |
|---|---|---|
| `billing` | Every hour (5 minutes with `APP_ENV=local`) | The billing run: the list below |
| `webhook_outbox` | Every 2 seconds | Turns queued events into deliveries, and starts the first try of each |
| `webhook_delivery` | Every 30 seconds | Retries failed deliveries |
| `email_outbox` | Every 5 seconds | Sends queued emails |
| `credit_warning` | Every minute | Sends `credit.balance_low` when a customer's credit falls below the account's threshold |

`billing` and `credit_warning` run for live mode, then for test mode. The billing run, in order:

1. finishes what a crash left half done ([section 6](#6-what-a-crash-left-half-done-is-found-and-finished));
2. collects invoices waiting for payment;
3. closes billing periods into invoices;
4. expires credit;
5. withdraws top-ups that customers started from their credit page and left unpaid;
6. reports usage that has no price (`usage.unpriced`).

At the end it deletes old idempotency keys and old sign-in attempts.

- **The times:** a lease lasts 10 seconds and is renewed every 3. A copy that gets no renewal through for 6 to 9 seconds stops its own work, before anyone else can take the lease. Only the database's clock decides when a lease ends, so two servers' clocks need not agree.
- **Why a row and not an advisory lock:** a session lock lives as long as its connection. When a server's network fails, that connection can outlive the server.
- **Why billing repairs first:** a charge that did succeed is marked paid before anything could charge that invoice again.
- **One bad row does not stop the rest.** A subscription that fails or panics is recorded, and the run goes on with the next one.

**Where it ends.** A copy that freezes and wakes up can run beside its successor for a few seconds. So the lease is not what stops double work. Each email and webhook has its own claim, and each billing period closes once: that is the next section.

Code: [`leader/manager.go`](../internal/platform/leader/manager.go), [`billing/scheduler.go`](../internal/billing/scheduler.go) · Tests: [`lease_integration_test.go`](../internal/platform/leader/lease_integration_test.go), [`failover_integration_test.go`](../internal/platform/leader/failover_integration_test.go), [`billing_failure_integration_test.go`](../internal/billing/billing_failure_integration_test.go) · Decision: [ADR-114](adr/114-leader-leases-tick-scoped-fencing.md)

## 4. Two at once

**The problem.** The billing run and an operator who ends a plan reach the same subscription at the same moment. Both would bill the same usage.

**What Hardcount does.** Three guards, one behind the other:

1. **A conditional update.** The first statement of the close moves the period on, but only if the subscription still has the period and status this run read. It also locks the row.
2. **The loser starts over.** It waits for that lock, finds the period moved, and has written nothing. It reads the subscription again.
3. **A unique index** refuses a second invoice for the same period. It is a backstop, in case the first two are ever wrong.

The other money paths use the same tools. Each lock is held until its transaction ends, except the charge hold, which is a time written on the invoice.

| Lock | Taken by | Harm it prevents |
|---|---|---|
| Subscription row | Every write that ends a billing period and bills it | Two runs bill the same usage twice. The second one finds the period already moved and writes nothing. |
| Plan row | A bill, and a price change on that plan | A bill misses a price change that took effect during its period, and charges the old price. |
| Invoice row | A payment, a decline, a void, a refund record, the start of a charge, and the opening of a payment page | One payment is recorded twice, a late decline overwrites a payment, or a card charge and a payment page run at once. |
| Charge hold (5 minutes) | A card charge, before it calls Stripe, and the automatic collection of an invoice | Two charges of one invoice run at once, or an invoice is voided while its card is being charged. |
| Customer's credit | Every write to the customer's credit ledger | Two invoices spend the same credit. |
| Invoice's credit notes | Every new credit note on the invoice | Two refunds each fit the amount left, and together exceed it. |
| Account's number row | Every new invoice and credit note number | Two documents get the same number. |

**The order:** the invoice row, the customer's credit, the number row. Every writer that takes more than one of these three takes them in this order, so none waits for another in a circle. The reasons are on `payInvoice`.

**Where it ends.** No test checks the order for a new writer. Review does.

Code: [`engine.go`](../internal/billing/engine.go), [`subscription/postgres.go`](../internal/subscription/postgres.go) · Tests: [`period_closer_integration_test.go`](../internal/billing/period_closer_integration_test.go), and [four leaders racing, and a leader killed mid-run](../internal/billing/exactly_once_failover_integration_test.go) · Decision: [ADR-115](adr/115-one-closer-for-the-billing-period.md)

## 5. A card charge whose answer got lost

**The problem.** Hardcount asks Stripe to charge a card, and the connection drops. Did the money move? Charging again could take it twice. Not charging could lose it.

**What Hardcount does.** It writes down which payment it is about to make before any money can move. A PaymentIntent is Stripe's object for one payment.

```mermaid
sequenceDiagram
    participant H as Hardcount
    participant D as Postgres
    participant S as Stripe
    H->>D: Take the charge hold
    Note over D: No other charge can start
    H->>S: Create the PaymentIntent, unconfirmed
    S-->>H: Its ID. No money has moved
    H->>D: Write the ID on the invoice: payment unknown
    Note over D: Refused if the hold has ended or<br/>is gone: then no confirm is sent
    H->>S: Confirm the PaymentIntent
    Note over S: Money moves here
    alt Stripe answers
        S-->>H: Paid or declined
        H->>D: Record it
    else No clear answer, or Hardcount crashed
        Note over D: Payment stays unknown:<br/>no new charge can start
        S-->>H: Webhook, or Hardcount reads the PaymentIntent
        H->>D: Record paid or declined
    end
```

The webhook and the read can both report the same payment, in any order. The first one records it, and the second changes nothing.

- **When Hardcount reads the PaymentIntent:** on its first scheduled run after the charge hold ends, 5 minutes after the charge began. One that was never confirmed is canceled at Stripe, and only then can the invoice be charged again.
- **After a crash before the ID is saved:** nothing was confirmed, so no money moved. The next charge can start once the hold ends.

**Where it ends.** An invoice you made can be voided, or take a payment recorded by hand, once the hold ends without an answer. If the card payment then succeeds, it is flagged for you to refund. A top-up waits for Stripe's answer. [Each case](payments.md#cases)

Code: [`payment/stripe.go`](../internal/payment/stripe.go), [`charge_hold.go`](../internal/domain/charge_hold.go) · Tests: [`two_step_charge_integration_test.go`](../internal/payment/two_step_charge_integration_test.go), [`two_step_stamp_races_integration_test.go`](../internal/payment/two_step_stamp_races_integration_test.go) · Decision: [ADR-137](adr/137-charge-stamps-invoice-before-confirming.md)

## 6. What a crash left half done is found and finished

**The problem.** Some work can only happen after a commit, because it is a call to Stripe. A crash in between leaves it undone, with no error anywhere.

**What Hardcount does.** Four sweeps (reconcilers) open every billing run. Each finds unfinished work and finishes it. Running one twice is safe.

| Sweep | What it finds |
|---|---|
| `payment_unknown` | A charge, or a finished Stripe payment page, whose result was not recorded |
| `tax_commit` | An issued invoice whose tax Stripe Tax has not recorded |
| `tax_reversal` | A voided invoice whose recorded tax was not reversed |
| `cn_tax_reversal` | A credit note whose tax was not reversed |

**How a sweep finds its rows is the hard part:** the sign it looks for must survive the same crash. Two kinds do, and one does not.

- **The missing work is the sign.** A voided invoice has a tax record and no reversal time. Nothing extra had to be written, so nothing can be missing.
- **A mark saved with the change.** Issuing a credit note also sets "tax reversal owed", in the same statement.
- **A mark saved afterwards does not survive.** The crash that stops the work can also stop the mark. No sweep relies on one.

**Where it ends.** Stripe Tax accepts an invoice's tax for 90 days after it was worked out. After that, `tax_commit` can no longer record it.

Code: [`reconciler_driver.go`](../internal/billing/reconciler_driver.go), [`payment/reconciler.go`](../internal/payment/reconciler.go) · Tests: [`interrupted_charge_integration_test.go`](../internal/payment/interrupted_charge_integration_test.go), [`postgres_tax_commit_window_integration_test.go`](../internal/invoice/postgres_tax_commit_window_integration_test.go) · Decision: [ADR-062](adr/062-async-obligation-backbone.md)

## 7. A request sent twice

**The problem.** A client sends "charge this customer", gets no answer, and sends it again.

**What Hardcount does.** The client sends an `Idempotency-Key`. Before the handler runs, Hardcount saves the key with one insert, so of many requests at once only one runs. The same request again gets:

| The first request | The answer |
|---|---|
| Has finished | Its stored answer, for 24 hours |
| Is still running | `409` at once. Send it again in a moment |
| Has had no answer for 15 minutes | A different `409`: the outcome is unknown. Check whether the change happened, then use a new key only if it did not |

If the key cannot be saved, the request is refused with `503` and nothing runs. The first request runs to its end even if its client hangs up.

**Where it ends.** A `401`, `403`, `409`, `422` or `503` is not stored, because nothing changed: the same key can be used again. Without a key, a repeated request runs again.

Code: [`idempotency.go`](../internal/api/middleware/idempotency.go) · Test: [`idempotency_integration_test.go`](../internal/api/middleware/idempotency_integration_test.go) · For API users: [Idempotency](api/idempotency.md)

## 8. A fast answer from a slow number

**The problem.** A gateway asks "may this customer be served?" before each AI call. The balance counts usage that is not invoiced yet, so it is slow to work out.

**What Hardcount does.** Each copy keeps every asked customer's last figure in memory, answers from it at once, and works out a new one behind the asks. An ask still reads a few fast facts, such as the newest credit entry. If one has changed, the old figure is not used until a new one was tried, so a customer who just paid is served again soon.

- An ask takes at most 2 seconds.
- No figure older than 5 minutes is given. With none, the answer is `503`, and the gateway decides.
- A figure that is slow to work out is worked out less often: in each copy, one customer uses about a tenth of one connection at most.

**Where it ends.** A customer can go past zero by up to 5 minutes of usage, and by more if the gateway serves on a `503`. Their next credit pays it first.

Code: [`gate.go`](../internal/gate/gate.go) · Test: [`gate_test.go`](../internal/gate/gate_test.go) · Decision: [ADR-142](adr/142-the-server-decides-the-gate.md)

## 9. Rules a test holds

A rule that lives in a habit is lost with the next hurried change. These fail the build:

| Rule | Test |
|---|---|
| One account cannot read another's rows: Postgres row-level security hides them | [`rls_isolation_test.go`](../internal/platform/postgres/rls_isolation_test.go), and [every such table has its policy](../internal/platform/postgres/rls_enumeration_test.go) |
| Code that skips row-level security is on a list | [`txbypass_allowlist_test.go`](../internal/arch/txbypass_allowlist_test.go) |
| A business package imports another only if the list says so | [`boundaries_test.go`](../internal/arch/boundaries_test.go) |
| A function given a transaction takes no second connection | [`tx_connection_test.go`](../internal/arch/tx_connection_test.go) |
| Every function that writes the credit ledger is listed with the callers that take the credit lock | [`ledger_writers_test.go`](../internal/arch/ledger_writers_test.go) |
| The webhook package has no way to queue an event without the caller's transaction | [`webhook_emit_catalog_test.go`](../internal/arch/webhook_emit_catalog_test.go) |
| Every goroutine has a named owner | [`goroutines_test.go`](../internal/arch/goroutines_test.go) |
| Every `scheduler.Run` loop names a leader role, and every role has exactly one loop | [`singleton_loops_test.go`](../internal/arch/singleton_loops_test.go) |

What no test can see in the code, `hardcount doctor` looks for in the data: totals that do not add up, and work that should have happened by now. It only reads, and you can run it on your own database. [`doctor.go`](../cmd/hardcount/doctor.go)

## Next

- [What a crash does to your bills](benchmarks/failure-correctness.md): we stopped the billing server four times.
- [Architecture](architecture.md): the packages, and the path of a request.
- [Contributing](../CONTRIBUTING.md)

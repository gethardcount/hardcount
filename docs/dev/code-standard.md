# Code standard

How Hardcount code differs from standard practice. For the rest we follow [Effective Go](https://go.dev/doc/effective_go), [Go Code Review Comments](https://go.dev/wiki/CodeReviewComments), and the [React](https://react.dev/learn) and [TanStack Query](https://tanstack.com/query/latest/docs/framework/react/overview) docs.

New and changed code follows this page. Older code does not all follow it yet; small cleanup PRs bring it in line. A change to money or a billing state also follows the [money-path playbook](money-path-robustness-playbook.md).

## Go rules a tool checks

[CI runs these](../../CONTRIBUTING.md#what-ci-runs-on-your-pr). forbidigo, nolintlint and sloglint are linters in [`.golangci.yml`](../../.golangci.yml). The rest are tests in [`internal/arch`](../../internal/arch), and each top comment says how to pass.

- In the billing packages, time comes from the clock, not `time.Now()`: `s.clock.Now(ctx)` in a service, `clock.Now(ctx)` in a store. So one piece of work reads one time, and a test can fix it. `.golangci.yml` lists the packages. (forbidigo)
- Production code binds a real instant only by reading a clock: `clock.EnsureEffectiveNow`, or `clock.AtArrival` for a payment's result. `clock.WithEffectiveNow` is for tests; a place that must name an instant says why: `//nolint:forbidigo // real-instant: <reason>`. (forbidigo)
- A context made without a cancel has no deadline, so `context.WithoutCancel`, `Background` and `TODO` are refused outside `internal/platform/run` ([Work that outlives a request](#work-that-outlives-a-request)). A root, such as a command, says why: `//nolint:forbidigo // ctx-root: <reason>`. (forbidigo)
- A database call takes a context: `QueryContext`, not `Query`. (forbidigo)
- A Stripe client comes from `payment.NewStripeClient`, whose errors are safe to log, save and return. (forbidigo) Review checks the rest: read the fields of a `*stripe.Error` found with `errors.As`, and never print it.
- The cancel of a `run.Detach`, `run.Limit` or `run.Record` is used. (`run_cancel_test.go`)
- Every goroutine is listed with its owner. (`goroutines_test.go`)
- A log call with a `ctx` in scope passes it: `slog.InfoContext(ctx, ...)`, so its line carries the request's id and the tenant. (sloglint)
- A lint waiver names its linter and a reason: `//nolint:forbidigo // wall-clock: <reason>`. (nolintlint)
- A calendar date shown to a person is formatted in a named time zone: `t.In(loc).Format(...)`. A real UTC or filename format carries a same-line `//tz:ok`. (`civil_date_timezone_test.go`)
- `internal/api/respond` writes every error response and decodes every request body Hardcount defines. Return an `errs.DomainError`, and `respond.FromError` picks the status and error code. (`error_writes_test.go`, `respond_error_args_test.go`; request bodies: `internal/api/strict_bodies_integration_test.go`)
- The SQL behind a list route has no fixed `LIMIT`: it takes `limit` and `offset` from `respond.ParsePage`. (`sql_row_caps_test.go`)
- Every setting the code reads has a row in [settings.md](../settings.md), and the ones `config.Load` owns are read only in `internal/config`. (`settings_doc_test.go`, `config_env_reads_test.go`)

## Go rules checked in review

### Names

- **One word for one thing** in code, the API, the database and logs: the [glossary](../glossary.md)'s word.
- **Interfaces with the same methods have the same name** in every package: `AuditLogger` (`Log`), `AuditTxLogger` (`LogInTx`), `OutboxEnqueuer`, `SettingsReader`, `CustomerReader`. Each stays in the package that needs it.
- **A bool for test or live is `livemode`,** and `domain.ModeName` turns it into "test" or "live".
- **A log field has the API's name for the thing:** `stripe_payment_intent_id`, `stripe_payment_method_id`. The mode is `mode`, "test" or "live".
- **Write an ID's name out:** `customerID`, `subscriptionID`, `creditNoteID`, `paymentIntentID`. A card has two: ours is `paymentMethodID`, and Stripe's `pm_...` is `stripePaymentMethodID`.
- **An error type ends in `Error`;** an error variable starts with `Err` or `err`.
- **A store method that runs in the caller's transaction ends in `Tx`.**

### Money, tenants and the API

- **Money is `int64` cents, in a field named `..._cents`.** Never a float, even to print it. Round with `internal/platform/money`, which rounds half to even.
- **Tenant data goes through a tenant transaction:** `db.BeginTx(ctx, postgres.TxTenant, tenantID)`. The exceptions are in [Architecture](../architecture.md#design-rules).
- API JSON fields are `snake_case`, and an ID carries its type: `postgres.NewID("hc_cus")` gives `hc_cus_...`.
- A store returns `errs.ErrNotFound` for a missing row. `sql.ErrNoRows` never leaves the store.
- **Work binds its one instant before it reads the clock:** the API binds a request's, and other work calls `clock.EnsureEffectiveNow`. A job reads the clock once before any bind, for the cutoff of its due list only, and each row it then works binds its own.

### Wiring and config

- A constructor takes every dependency: a nil field that means "skip this step" skips work in silence. Use a `Set...` method only to break a real construction cycle.
- Only `internal/config` and the commands in `cmd/` read the environment. Each setting is parsed there once, with its default, and code that receives it adds no fallback.
- A compose file does not repeat a default: write `${VAR:-}`, so the default in Go applies.
- No code exists only for a test: no branch, flag, constructor or package variable that a test flips. Tests use the interfaces production uses.

### Errors, state and structure

- If you drop an error, write `_ =` and the reason on the same line. A deferred `rows.Close()` or `tx.Rollback()` needs no comment.
- **Guard a state change in the write itself.** Name the states the row may come from (`WHERE status = ANY($1)`), not the ones it may not (`status <> 'voided'`): a deny-list lets in a state added later. Then check the row count: zero means another writer won. A check read before the write can be stale. See also [playbook item 5](money-path-robustness-playbook.md#d-race).
- Keep a function under about 200 lines and a file under about 3,000. Split money code only in a PR that changes nothing else.
- **Write a flow so it reads top to bottom.** One main function calls its steps in order, and each step returns its result. Hand a function to another function only when it has to be, such as for a lock or a second try, and only one level deep. A long function that reads top to bottom is fine, within the limit above.
- Pass a service straight in where it fits the caller's interface. Write an adapter, in `internal/api/adapters.go`, only when the types differ.
- Delete what no production path reaches, even if a test calls it: code, scripts, configs.
- A new dependency needs a reason in the PR.
- Log with `slog.InfoContext` and its siblings when you have a context: the log handler adds `request_id` and `tenant_id`.

### Work that outlives a request

A run is work that goes on after the request or the job that started it has ended, or one row of a job. It has one deadline, set where it starts ([internal/platform/run](../../internal/platform/run/run.go)). A run inside another ends with it, so limits never add up.

| You have | Use |
|---|---|
| Steps after a commit, or a transaction whose steps must follow | One `run.Detach(ctx, limit)`: ctx's values, no cancel. It starts before the first of them. A function that calls Stripe between two of its transactions, such as a refund, detaches before the first transaction. |
| One write that saves what already happened: a mark, a stamp, a hold's release, an audit row | `run.Record(ctx)`: 10 seconds wherever it runs, also after its run has ended. |
| A goroutine that a request or a job leaves running | `run.Detach` before the `go`, with its cancel called in the goroutine. |
| One row of a job: what it commits alone, such as one period's close | `run.Limit(ctx, rowBudget)`: a shutdown or a lost lease still ends it, and a stuck row does not hold the job and its lease. What it detaches ends with it. What has to be saved about the row after that is a `run.Record`. |

```go
ctx, cancel := run.Detach(ctx, stepsBudget) // the commit has happened; the caller may leave
defer cancel()
```

- **Each limit is a named constant beside its run,** with a line that says what it has to cover. Steps after a commit have 5 minutes, above three Stripe calls at their limit (92 seconds each). A test runs past a limit by passing a shorter one in, by starting its work inside a shorter run, or in virtual time with `testing/synctest`.
- **An end during COMMIT can apply the commit and still return an error.** Detaching keeps the caller's cancel out; the run's own end can still fall there. So the steps after a commit have a sweep that repeats them, or read the row back.
- **Nothing is sent that the run has no time to hear of and save,** such as a card charge (`chargeLimit` and `settleRoom` in `internal/billing`).

Work that runs through many rows after its request has answered also drops the request's instant (`clock.WithoutInstant`), so each row binds its own.

Every goroutine has an owner that waits for it at shutdown, a job that repeats its work, or an operator who can. A test lists each with which one it is (`internal/arch/goroutines_test.go`).

## Frontend (web-v2)

- New API calls use the client and types from orval, the generator `make gen` runs on `api/openapi.yaml` ([workflow](openapi-workflow.md)). A PR that changes how a page fetches data moves the whole page to that client. Add nothing to `src/lib/api.ts`.
- **Never show a guessed value.** No `?? 'USD'` or `|| 'UTC'` on a required field, and no `catch` that returns an empty list. Show the loading or error state.
- Decisions live in pure functions in `src/lib`, each with a Vitest test: labels, dates, money, who may do what.
- Type a status with its generated union and handle every value, so a new status fails `tsc -b`.
- A money dialog keeps its double-click guard and its [idempotency key](../glossary.md#pricing-and-usage).
- A hand-written request uses `fetchWithTimeout` from `src/lib/api.ts`, never a raw `fetch`.
- Do not disable the react-hooks eslint rule or hide an unused export from knip (the unused-code checker).

## Scripts and CI

- A new CI check fails the build, unless its PR says it only annotates, as `doc-style` does.
- A workflow follows GitHub's [secure use guide](https://docs.github.com/en/actions/reference/security/secure-use). Every job has `timeout-minutes`, and every image is pinned to a version tag.
- An image is scanned and signed before any public tag points at it.

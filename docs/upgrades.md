# Upgrade Hardcount

An upgrade moves Hardcount to a newer release. Its database changes
(migrations) run as part of the upgrade. Take a backup first: once a migration
has run, it is the only way back.

## Before you upgrade

1. **Read the notes** for every release between yours and the new one. A
   release with steps to take lists them in the [changelog](../CHANGELOG.md)
   under **Before upgrading**, and in its
   [GitHub release](https://github.com/gethardcount/hardcount/releases) under
   **Before you upgrade**. What a release may change: [Versioning](versioning.md).
2. **Take a backup.** On one VM, run `sudo hardcount-backup`
   ([set it up](production-one-vm.md#7-back-up-every-night)) and wait for
   `Verified:  yes`. With a managed Postgres, take a snapshot, or note the
   time if it has point-in-time restore.
3. **See the plan.** Run `hardcount migrate status` with the new release. It
   only reads: it shows the database's version, the migrations the new
   release would apply, and whether a migration is running now. If it says
   `no migration record`, stop: the upgrade will not run
   ([why](ops/runbook/migration-failed-midway.md#tables-but-no-migration-record)).
   An install older than v0.11.0 upgrades to v0.11.0 first, then onward
   ([how](#coming-from-a-release-before-v0110)).

### Upgrade a quick start

A quick start keeps running the version its `.env` names. A newer
`quickstart.sh` says so and does not change the `.env`. The steps below take no
backup, because a quick start holds trial data. When the new release has
migrations, there is no way back after step 5 except to delete the install and
start again.

1. In `deploy/compose`, stop it: `./quickstart.sh stop`. You see "Stopped.
   Your data is kept."
2. Get the new release. Replace `v0.X.Y` with its number:
   `git fetch --tags && git checkout v0.X.Y`
3. In `deploy/compose/.env`, change the version at the end of two lines. If
   you started with `./quickstart.sh --build`, the file does not have them:
   skip this step, and run `./quickstart.sh --build` in step 5.

   ```bash
   HARDCOUNT_IMAGE=ghcr.io/gethardcount/hardcount:v0.X.Y
   HARDCOUNT_DASHBOARD_IMAGE=ghcr.io/gethardcount/hardcount-dashboard:v0.X.Y
   ```

4. If `deploy/compose/.env` has no `DASHBOARD_BASE_URL`, add this line, with
   your port if it is not 8080. Without it, you cannot
   [add a person or reset a password](ops/email-setup.md#reset-a-password-without-email).

   ```bash
   DASHBOARD_BASE_URL=http://localhost:8080
   ```

5. Start it: `./quickstart.sh`. You see "Starting Hardcount v0.X.Y from the
   published images." The upgrade of the database runs as it starts, and
   your login, keys and data stay the same.

### Coming from a release before v0.11.0

Releases after v0.11.0 start from v0.11.0's database schema. An install of
an earlier release upgrades to v0.11.0 first, then onward: two upgrades,
each one as this page says. The steps under
[Upgrade to v0.11.0](#upgrade-to-v0110) apply to the first one. A later
release started on a database from before v0.11.0 changes nothing:
`hardcount migrate status` says `no migration record` and where the
database's record stops, and `hardcount migrate` stops with a message that
names v0.11.0.

### Coming from Velox

Hardcount was called Velox before v0.9.0. v0.9.0 installs fresh only: it
refuses a database made by Velox, a 0.8.x release or a build of Velox's
`main` ([why](ops/runbook/migration-failed-midway.md#tables-but-no-migration-record)).
A Velox install on one VM does not get that far: its `.env` names `VELOX_*`
settings, so `docker compose pull` (or `build`, from source) stops with
`required variable HARDCOUNT_APP_DB_PASSWORD is missing a value`.
A backup made by Velox cannot be restored into Hardcount either:
`hardcount migrate status` reports `no migration record`.

Install Hardcount fresh, with an empty database: a new VM, or a new Compose
data volume. Start from [Install a pinned release](production-one-vm.md#1-install-a-pinned-release).

### If the upgrade stops with a refusal

Some migrations stop the upgrade while the database holds something the
release removes and that could still change a bill. The error names each
row and links the migration's section on this page. When one stops:

- Every migration before it has already been applied and stays applied.
  Only the refusing migration's own file changed nothing.
- Whether the previous release still runs on that database depends on what
  those earlier migrations dropped: the refusal's section says.
- Nothing has been billed differently: the upgrade stopped before the change.

Then go on one of two ways:

1. **Fix the named rows by hand** with the statement the refusal's section
   gives, where it gives one, as the database owner, and start this release again. The section
   says what the statement changes for the customer.
2. **Restore the backup** taken before the upgrade, start the previous
   release, do the steps the section gives, and upgrade again.

## Upgrade to the next release

This release has one migration, 00329, which refuses nothing. There is no
setting to change and nothing to add in Stripe. v0.16.1 does not run on the
upgraded database, which has lost columns it reads. To go back, restore the
backup ([Going back](#going-back)).

### Migration 00329: a subscription's code and a line's pricing mode are removed

Since v0.13.0 both said nothing: a new subscription's `code` repeated its `id`,
and a new usage line's `pricing_mode` was always `per_unit`. No bill changes.

- **`code` is gone from a subscription,** in the API and in the
  `subscription.created` and `subscription.canceled` webhook events. Read `id`
  instead. `?search=` on `GET /v1/subscriptions` still finds a subscription by
  its id.
- **`pricing_mode` is gone from an invoice line and from a preview line.** Every
  usage line bills its quantity times its unit price.
- **The audit log shows a plan's name where it showed a subscription's id,** for
  example "Started a customer's plan: Acme Pro". An entry written before the
  upgrade keeps the id or code it was saved with.

**Before you upgrade, save any code you still use.** v0.12.0 and earlier let you
set one. The migration deletes them. As the database owner, on the release you
run now:

```sql
SET app.bypass_rls = 'on';
SELECT id, tenant_id, livemode, code FROM subscriptions WHERE code <> id;
```

**You see:** one row for each subscription with a code of its own, or
`(0 rows)`. Lines from those releases can also say `graduated` or `package` in
`pricing_mode`. Their amounts stay; the word goes.

### The subscriptions CSV is removed

`GET /v1/exports/subscriptions.csv` answers `404`. No page of the dashboard used
it. Read `GET /v1/subscriptions` instead, which gives the same fields a page at a
time.

### The cost dashboard's answer loses two fields

`GET /v1/public/cost-dashboard/{token}` no longer returns `projected_total_cents`
and `tenant_id`.

- **Read `totals` in place of `projected_total_cents`.** It has one amount for
  each currency. For a customer billed in one currency, `totals[0].amount_cents`
  is the same number. When `totals` is empty, the amount is 0.
- **`tenant_id` has no replacement.** It was your own account's ID.

## Upgrade to v0.16.1

v0.16.1 has no migration and no setting change, and there is nothing to add in
Stripe.

- **From v0.16.0,** it is a change of images: follow
  [Upgrade on one VM](#upgrade-on-one-vm). Several copies can be upgraded one at
  a time.
- **From v0.15.0,** go straight to v0.16.1, but do the ten steps of
  [Before you upgrade to v0.16.0](#before-you-upgrade-to-v0160) first. The eleven
  migrations of v0.16.0 run as v0.16.1 starts, and all of
  [Upgrade to v0.16.0](#upgrade-to-v0160) applies to you.
- **Going back to v0.16.0** needs no restore, as the database is the same
  ([how](#when-no-release-in-between-had-a-migration)).

If your code reads `GET /v1/customers/{id}/overview`: `outstanding_balance` has a
new field, `credit_applied`. It is `true` when credit paid part of any invoice in
the balance.

## Upgrade to v0.16.0

v0.16.0 has eleven migrations, 00318 to 00328. One of them, 00326, can stop
the upgrade: start with
[Before you upgrade to v0.16.0](#before-you-upgrade-to-v0160). v0.15.0 does
not run on the upgraded database, which has lost columns it reads. To go
back, restore the backup ([Going back](#going-back)). There is nothing to add
in Stripe.

### Before you upgrade to v0.16.0

On v0.15.0, in this order:

1. **Check your settings** against [Settings that are gone](#settings-that-are-gone).
   Set `HOSTED_INVOICE_BASE_URL` if you had only `CUSTOMER_PORTAL_URL`, and
   `DATABASE_URL` if you had only `DB_HOST` and the others. On Compose, delete
   any `redis` lines from your own `docker-compose.override.yml` when you get
   the new release's files, before you pull its images.
2. **Run [00326's query](#migration-00326-usage-drafts-and-invoices-without-their-tax)**
   and do its step for each row. Any row it still lists stops the upgrade.
3. **Record each lost dispute that has no credit note**
   ([query](#lost-disputes-on-a-top-up-with-no-credit-note)). After the
   upgrade there is no button or route for it.
4. **Release the LiteLLM usage still held,** on the **Usage** page in each
   mode ([how](#held-litellm-usage-is-removed)). The upgrade deletes the rest.
   A released call from before the customer's plan started is not billed:
   charge it on a one-off invoice.
5. **List the invoices Stripe refused as below its minimum charge**
   ([query](#invoices-stripe-refused-as-below-its-minimum-charge)), and keep
   the list. The upgrade drops what marks them. Run the three queries under
   [Invoices you create](#invoices-you-create) too, and do their steps.
6. **If your code calls the API, or you have alerts on Hardcount's metrics,**
   read the sections below that name a route, field or metric you use, and
   change it with the upgrade.
7. **If you added your own price for Claude Opus 5.6 or Sonnet 5.6,** add the
   same prices again, counting **From now**, for the names `claude-opus-5.6`
   and `claude-sonnet-5.6`. LiteLLM calls arrive under those names once the new
   release starts, and are not billed without them
   ([why](#claude-opus-56-and-sonnet-56-press-update-prices)).
8. **Stop every copy of v0.15.0,** even a single copy whose deploy starts the
   new process before it stops the old one. On Compose, run
   `docker compose stop hardcount-api`, and leave Postgres running: the next
   step needs it.
9. **Take the backup** ([step 2](#before-you-upgrade)), then run 00326's query
   once more.

   **You see:** no rows. With every copy stopped first, nothing is recorded
   after the backup, so a restore loses nothing.
10. **Upgrade,** as [Upgrade on one VM](#upgrade-on-one-vm) or
    [Upgrade two or more copies](#upgrade-two-or-more-copies) says.

Right after it:

- **Press Update prices** on each plan made from the AI price list
  ([why](#claude-opus-56-and-sonnet-56-press-update-prices)).
- **Send the usage from while Hardcount was stopped.** LiteLLM tries for a
  minute or so, then drops it: find those calls and send them again
  ([how](ops/runbook/litellm-spend-gap.md)). If your own code sends usage, send
  again what failed.

### Claude Opus 5.6 and Sonnet 5.6: press Update prices

The AI price list moves to version 2.2.0, with prices for Claude Opus 5.6
and Claude Sonnet 5.6. A plan made from the list gets them when you press
**Update prices** on its page
([how](ai-pricing.md#update-a-plan-from-the-list)). Pick **From now**, and
do it right after upgrading. Until then, their usage is recorded but not
billed, and it does not lower a customer's credit. **Home** lists it as
usage no price bills.

**If you added a price for either model yourself, it stops taking new
calls.** It names the model as Home showed it, such as `claude-opus-5-6` or
`anthropic/claude-opus-5-6`. LiteLLM calls now arrive under the list's
names, `claude-opus-5.6` and `claude-sonnet-5.6`.

- On a plan made from the list, press **Update prices** as above. If you
  charge your own rate, change the new prices to it afterwards.
- On a plan you made by hand, which has no **Update prices**, add prices for
  the two new names, counting from now
  ([how](ai-pricing.md#change-a-price)).
- On either, add them before you upgrade, and no call in between goes
  unbilled.

Leave the old price in place: it still bills the calls from before the
upgrade.

**A provider cost you saved under the old name still applies** to calls
LiteLLM sends under exactly that name, ahead of the list's cost. Delete it
to use the list's. This changes your margin report, not an invoice.

Usage that no price billed before the update stays unbilled. To bill it,
send a one-off invoice
([find how much](ops/runbook/usage-with-no-price.md)).

### Settings that are gone

Hardcount no longer reads these. One still set does nothing, so check your
`.env` or deployment before you upgrade.

| Setting | Now |
|---|---|
| `CUSTOMER_PORTAL_URL` | `HOSTED_INVOICE_BASE_URL`. Set it if you had only the other: without it, setup links are refused with `return_address_not_set`. A customer who saves a card from a setup link returns to that address. |
| `DB_HOST`, `DB_NAME`, `DB_USER`, `DB_PASSWORD`, `DB_PORT`, `DB_SSLMODE` | `DATABASE_URL`, as `postgres://USER:PASSWORD@HOST:5432/NAME?sslmode=require`. Percent-encode special characters in the password, such as `@` as `%40`. Without `DATABASE_URL`, start-up stops. **If you set both,** Hardcount ignored `DATABASE_URL` until now: check that it names the same database before you start this release, or it runs on, and may migrate, another one. |
| `REDIS_URL` | Nothing: Hardcount no longer uses Redis ([below](#redis-is-gone-and-so-are-the-limits-on-api-calls)). |
| `HARDCOUNT_RATE_LIMIT_GENERAL_PER_MIN`, `HARDCOUNT_RATE_LIMIT_INGEST_PER_SEC`, `HARDCOUNT_RATE_LIMIT_GATE_PER_SEC` | Nothing: calls with an API key or a dashboard session have no limit. Set one in your proxy if you want it ([how](api/rate-limits.md#set-your-own-limit)). |
| `HARDCOUNT_RATE_LIMIT_AUTH_PER_MIN` | Fixed: 200 requests a minute for each client address, shared by sign-in, password reset, `/v1/bootstrap` and the public pages. |
| `DB_MAX_IDLE_CONNS`, `DB_CONN_MAX_LIFETIME_MIN`, `DB_CONN_MAX_IDLE_TIME_SEC` | Fixed: 5 idle connections, replaced after 5 minutes (it was 30), closed after 2 minutes idle. |
| `DB_PING_TIMEOUT_SEC`, `DB_QUERY_TIMEOUT_MS` | The first is fixed at 5 seconds. The second limited one lookup; a request's own time limit covers it. |
| `OTEL_EXPORTER_OTLP_ENDPOINT`, `OTEL_SERVICE_NAME`, `OTEL_TRACES_SAMPLER`, `OTEL_TRACES_SAMPLER_ARG`, and any other `OTEL_*` | Nothing: Hardcount sends no traces. Your collector gets no more spans from it, so move any alert or dashboard that reads them. For request counts and times use `/metrics` ([monitoring](ops/runbook/monitoring.md)). For one request, search the logs for the ID in its `Hardcount-Request-Id` header. |

`DB_MAX_OPEN_CONNS` below 1 now stops start-up. It logged a warning, and 0
meant no limit.

### Redis is gone, and so are the limits on API calls

Hardcount used Redis only to count requests. It now counts, in its own
memory, only the requests to sign-in, first setup and the public pages
([Rate limits](api/rate-limits.md)).

- **On the Compose stack,** first delete any `redis` lines from your own
  `docker-compose.override.yml`. Then, in step 4 of
  [Upgrade on one VM](#upgrade-on-one-vm), `--remove-orphans` removes the old
  Redis container, which held no billing data. The flag removes every
  container of this Compose project that its files do not name. If you run
  others under the same project name (by default the folder's name,
  `compose`), leave the flag out and remove only Redis with `docker rm -f`.
- **With a Redis of your own,** keep it running and keep `REDIS_URL` set
  while you may still go back: v0.15.0 in production does not start without
  both. Switch it off once no copy runs an older release.
- **Going back on Compose** needs nothing extra: v0.15.0's own
  `docker-compose.yml` starts Redis again.
- **If you relied on a limit for each API key,** set one in your proxy or load
  balancer.
- **If your code reads the `X-RateLimit-*` headers,** remove that: they are
  gone. A `429` still has `Retry-After`.
- **`POST /v1/customers/{customer_id}/payment-methods/send-setup-email` no
  longer answers `429` `cooldown_active`.** Each call that succeeds sends an
  email, so send an `Idempotency-Key` when you retry.
- **If you run several copies,** each counts on its own, so three copies let
  one address send up to 600 requests a minute.

### `hardcount-doctor` is now `hardcount doctor`

The check of the money rules is a command of the server's own program, so the
release image has it. Change a script or a cron line that runs
`go run ./cmd/hardcount-doctor`. The checks and the exit codes are the same.
On Compose, after the upgrade, run it in `deploy/compose`:

```bash
docker compose run --rm hardcount-api doctor
```

Elsewhere, run `hardcount doctor` with `DATABASE_URL` set.

### A person is added on the server, not by an emailed invite

**Settings → Team** still lists the members and removes one. To add one, run
[`hardcount password-link --add EMAIL`](ops/email-setup.md#add-a-person-to-the-team)
on the server and send them the link it prints.

- **An invite that nobody has accepted stops working.** Add that person with
  the command instead. An invite email still waiting to be sent is marked
  skipped, and not sent, by migration 00328.
- **These routes are gone and answer `404`:** `POST /v1/members/invite`,
  `DELETE /v1/members/invitations/{id}`, `GET /v1/auth/invite/{token}` and
  `POST /v1/auth/accept-invite`.
- **These fields are gone:** `can_send_invites` on `GET /v1/whoami` and
  `GET /v1/settings/email`, `invitations` on `GET /v1/members`, and
  `revoked_invitation_ids` on the audit row of a removal.
- **Members and the audit log stay as they are.** Old invites still show in
  the log, with their address.

### The Paid chart is gone from Home

The **Paid** figure and the other three stay. `GET /v1/analytics/revenue-chart`,
which only the dashboard used, answers `404`. For what was paid by day, export
the invoices.

### The health check no longer reports the billing scheduler

`GET /health/ready` answers only `api` and `database`. Its `scheduler` line
said `ok` while billing was paused. The metric
`hardcount_scheduler_last_run_timestamp_seconds` is gone too. Alert on
`hardcount_leader_last_tick_age_seconds{role="billing"}` instead
([monitoring](ops/runbook/monitoring.md)), or run `SELECT * FROM leader_status`.

### Credit a credit note removes is "revoked"

A credit note on a paid top-up removes the unused credit its money paid for.
The API, the webhooks and the database called that credit "retired"; they now
say "revoked". No amount changes. Change the code that reads these names when
you upgrade: the old ones are gone.

| Where | v0.15.0 | Now |
|---|---|---|
| Webhook event | `credit.commit_retired` | `credit.revoked` |
| That event's `data` | `retired_cents` | `revoked_cents` |
| Credit balance, in the API and in every `credit.*` event | `total_retired` | `total_revoked` |
| Credit grant (`GET /v1/credits/grants/{customer_id}`) | `retired_cents` | `revoked_cents` |
| Credit note | `commit_retired_cents` | `revoked_credit_cents` |
| Metadata of the audit row `credit_note.issued`, and of the `create` row of a lost dispute's credit note | `credit_taken_back_cents` | `revoked_credit_cents` |
| Column of `credit_notes` | `commit_retired_cents` | `revoked_credit_cents` |
| Column of `customer_credit_ledger` | `cn_retired_cents` | `revoked_cents` |
| `reason` in a ledger entry's metadata | `commit_refund_retire` | `credit_revoked` |

In the API, a build of `main` made after v0.15.0 may say "taken back" instead:
`total_taken_back`, `taken_back_cents` and `credit_taken_back_cents`.

Migration 00327 renames what is stored, so you have no database step:

- **Webhook endpoints** that list `credit.commit_retired` list
  `credit.revoked` instead, and keep getting the event.
- **Stored events,** sent or waiting, get the new names. One sent or replayed
  after the upgrade arrives as `credit.revoked`, with its ID unchanged.
- **Old audit rows and the text of old ledger entries stay as written.** Read
  both names in audit rows from before the upgrade.
- **A request repeated with an `Idempotency-Key` from before the upgrade**
  gets its stored reply, with the old names.

### Recipes are now price lists

What the API and the dashboard called a recipe is now a price list, and you
make plans from it. Nothing is installed any more: the first plan and the
tenth are the same call. These steps matter only if your code calls
`/v1/recipes`. Every route under it now answers `404`.

| Before | Now |
|---|---|
| `GET /v1/recipes`, `GET /v1/recipes/{key}` | `GET /v1/price-lists` |
| `POST /v1/recipes/{key}/instantiate`, `POST /v1/recipes/{key}/plans` | `POST /v1/price-lists/{key}/plans` |
| `POST /v1/recipes/{key}/preview` | None. The list has every rate; make the plan and read it. |
| `GET /v1/recipes/instances` | `GET /v1/plans/{id}`: `price_list` names the list a plan was made from. No route lists them all: read each plan of `GET /v1/plans`. |

- **The choices are top-level fields.** `overrides.plan_name` is `name`,
  `overrides.plan_code` is `code`, and `currency` and `markup_percent` move
  up beside `providers` and `default_for_new_customers`. `name` and `code`
  are now required, and `overrides` is an unknown field (`422`). If you sent
  neither, you got `AI API` and `ai_api_pro`: send your own.
- **The answer is the plan,** as `GET /v1/plans/{id}` gives it, not an install
  record.
- **A repeat is refused.** `instantiate` returned the first install again.
  Now a code another plan has answers `409` `already_exists`, and nothing is
  made. To send a call twice safely, use an
  [`Idempotency-Key`](api/idempotency.md).
- **An empty `providers` is refused** with `422`. `instantiate` took it as
  every provider: leave the field out for that.
- **`GET /v1/price-lists` has the prices at the top level:** `prices`, not
  `plans[0].prices`. `overridable`, `replaces`, `creates` and `instantiated`
  are gone.

The upgrade (migration 00324) changes no plan, price or cost. It deletes the
install records, whose plans keep their own record of the list. A plan made
from `anthropic_style` or `openai_style` now names `ai_models` as its list,
with the version it was made at, until you
[update it](ai-pricing.md#update-a-plan-from-the-list). In the audit log, a
plan made from a list is a row on the plan, whose metadata has `price_list`
and `price_list_version` where it had `recipe_key` and `recipe_version`.
Rows of old installs stay.

### Three routes, a field and a parameter are removed

These matter only if your code uses them.

| Gone | Use instead |
|---|---|
| `GET /v1/webhook-endpoints/endpoints/stats`, and the success rate in the dashboard | `GET /v1/webhook-endpoints/endpoints/{id}/deliveries`: each delivery with its `status` |
| `GET /v1/analytics/usage` | `GET /v1/usage-events/aggregate`: the events and quantities in a period, with a total for each meter |
| `GET /v1/audit-log/filters` | Nothing. `GET /v1/audit-log` takes the same `action` and `resource_type` as before. The dashboard's menus no longer offer values that only an earlier release wrote; a link that filters on one still works |
| `request_payload_sha256` in `GET /v1/webhook_events/{id}/deliveries` | Nothing: a resend always sends the same data |
| `order` on `GET /v1/audit-log` | Leave it out: it now answers `422`. The list is newest first, as before |

### An `@` in the database name

If the name of your database holds an `@`, write it as `%40` in `DATABASE_URL`
and `APP_DATABASE_URL`: `postgres://USER:PASSWORD@HOST:5432/my%40db`. Written
as `@`, it now stops start-up.

### Updating a plan from its price list

These matter only if your code calls these routes or reads their audit rows.

- **`follows_list` is gone** from `prices` and `costs` in the answers of
  `POST /v1/plans/{id}/update-prices` and its `/preview`. It listed the
  prices and costs already at the list's rate that an update would only
  record as the list's. An update still records them. To know whether an
  update has anything to write, read `up_to_date`: it stays `false` until
  they are recorded.
- **`marked_price_ids` and `marked_provider_cost_ids` are gone** from the
  audit rows. The row of a new plan lists those costs in
  `provider_cost_ids`. The row of an update does not name a price or cost
  whose rate did not change. Recording a cost as the list's now moves its
  `updated_at`.

### Lost disputes on a top-up with no credit note

From this release a lost dispute on a top-up is recorded with its credit note
or not at all, and `POST /v1/invoices/{id}/disputes/{dispute_id}/record-loss`
is removed. v0.15.0 could save a loss without its note and leave it to
record-loss.

Before you upgrade, on v0.15.0, run this as the database owner to list those
losses:

```sql
SET app.bypass_rls = 'on';
SELECT d.tenant_id, d.livemode, d.invoice_id, i.status, d.id AS dispute_id, d.amount_cents, d.currency
FROM invoice_disputes d
JOIN invoices i ON i.id = d.invoice_id
WHERE d.status = 'lost' AND d.credit_note_id IS NULL
  AND i.billing_reason = 'topup'
  AND (i.status = 'draft'
       OR (i.status = 'paid' AND d.stripe_payment_intent_id = i.stripe_payment_intent_id))
  AND upper(d.currency) = upper(i.currency);
```

No rows means there is nothing to do. Record each one with record-loss before
you upgrade. A row whose `status` is `draft` is a top-up whose payment is not
recorded yet: wait until it is `paid`, then record its loss. A `409` that says
the payment has already been returned in full means that loss needs no note.

Until such a loss is recorded, do not refund that top-up's unused credit. This
release no longer refuses that refund. After the upgrade, its notice says that
no credit note records the loss, and only
[the by-hand way](ops/runbook/card-disputes.md#a-top-ups-loss-is-not-recorded)
is left.

### Refunds on invoices paid partly with credit

A release before v0.13.0 could pay an invoice partly with credit and partly by
card. Before and after you refund such an invoice in Stripe, check its credit
notes. This release no longer flags a refund larger than its records leave on
the card, so the refund can get a credit note beside one you already issued for
the same money.

### Invoices you create

The three points below matter only if your code calls the API: the dashboard
already does all of it. Run the queries after them in either case.

- **`POST /v1/invoices` needs `line_items`,** at least one, and an invoice's
  lines no longer change after it is made.
  `POST /v1/invoices/{id}/line-items` answers `404`. To correct a draft, void
  it and create another.
- **`line_type` on a line and `subscription_id` are unknown fields** (`422`).
  Leave them out. Every line of an invoice you create is an `add_on` line. One
  sent as `usage` counted as usage in the overview's figures; lines already
  stored keep their type.
- **These response fields are gone:** `recovery_warning` on an invoice,
  `doc_url` in `attention`, and `metadata` on a line. The last two were always
  absent. The error codes `invoice_lines_changed` and `invoice_not_manual`,
  which only the removed route and its race gave, are gone too.

A draft made with no lines can no longer be finalized. Void it. This lists
them, as the database owner:

```sql
SET app.bypass_rls = 'on';
SELECT tenant_id, livemode, id, invoice_number FROM invoices i
WHERE status = 'draft'
  AND NOT EXISTS (SELECT 1 FROM invoice_line_items l WHERE l.invoice_id = i.id);
```

Two notices on an invoice are gone, and both need rows an old release wrote.
Run these the same way. No rows means there is nothing to do.

An open invoice the automatic charge does not take. Use **Collect payment** on
it, or record its payment. The list also names a finalized invoice for $0.
Send `POST /v1/invoices/{id}/collect` for it, which marks it paid: the
dashboard has no button for that, and until you do, each billing run logs an
error for it or its customer is emailed an invoice for nothing.

```sql
SET app.bypass_rls = 'on';
SELECT tenant_id, livemode, id, invoice_number, amount_due_cents FROM invoices
WHERE status = 'finalized' AND payment_status = 'pending'
  AND COALESCE(billing_reason, 'manual') = 'manual'
  AND (NOT auto_charge_pending OR amount_due_cents = 0);
```

An invoice written off before v0.2.0, whose tax was reversed in Stripe then.
Recording a payment on it does not report that tax again: correct it in Stripe.

```sql
SET app.bypass_rls = 'on';
SELECT tenant_id, livemode, id, invoice_number, tax_amount_cents FROM invoices
WHERE status = 'uncollectible' AND tax_provider = 'stripe_tax'
  AND tax_amount_cents > 0 AND tax_reversed_at IS NOT NULL;
```

### Two actions in an invoice's notice have new names

This matters only if your code reads `attention.actions` of an invoice. The
two codes now say what the action does:

| Old code | New code | What it does |
|---|---|---|
| `send_reminder` | `email_payment_link` | emails the customer the invoice with its payment link |
| `connect_tax_provider` | `connect_stripe` | opens Settings → Payments, to connect Stripe or update its key |

Change the code that matches the old names when you upgrade. No stored data
changes.

### Finalize works the tax out and issues the invoice in one step

`POST /v1/invoices/{id}/finalize` now issues the invoice with its tax, or
changes nothing. Before, a finalize that could not work the tax out saved the
failure on the draft. This matters if your code calls the API or reads our
webhook events or metrics.

- **The refusal has the status a top-up's has.** It was `409` for every
  cause. `tax_customer_data_invalid` and `tax_jurisdiction_unsupported` are
  now `422`; `tax_provider_outage`, `tax_provider_auth`,
  `tax_provider_not_configured` and `tax_unknown` are `503`. The codes are the
  same. When Hardcount itself fails, the code is now `tax_unavailable`, `503`
  ([what to do on each](ops/tax-calculation.md#when-tax-cannot-be-worked-out)).
- **An invoice has no `tax_status`, `tax_pending_reason`, `tax_deferred_at` or
  `tax_error_code`,** in the API and in webhook events. An issued invoice has
  its tax; a draft you made does not yet.
- **The tax notices are gone.** `attention.reason` is never
  `tax_calculation_failed` or `tax_location_required`, `attention` has no
  `param`, and the actions `edit_billing_profile`, `wait_provider`,
  `rotate_api_key` and `review_registration` are never offered.
- **`hardcount_tax_outcome_total` counts a failure as `outcome="refused"`;** it
  was `deferred`. The log line is `stripe tax failed, refusing the request`.
  Change alerts that read either.
- **`hardcount doctor` has no check `invoice_finalized_tax_coherence`.**

A draft of yours that was waiting for tax becomes an ordinary draft: finalize
it once the cause is fixed. To list such drafts, with the cause, run the query
in [A draft waiting for tax is no longer retried](#a-draft-waiting-for-tax-is-no-longer-retried)
before you upgrade.

### Migration 00326: usage drafts and invoices without their tax

**The upgrade stops, changing nothing, while the database holds one of these:**

- **a usage invoice that is still a draft.** Only a release before v0.13.0
  made one. Finalize now issues only invoices an operator made;
- **a finalized, paid or written-off invoice whose tax is pending.** Its total
  lacks the tax. No release issues or pays one, so it is a row changed by
  hand.

Run this before you upgrade, in `psql` as the database owner. No rows means
there is nothing to do:

```sql
SET app.bypass_rls = 'on';
SELECT tenant_id, livemode, id, invoice_number, status, tax_status,
       total_amount_cents, currency
FROM invoices
WHERE (status = 'draft'
       AND COALESCE(billing_reason, '') NOT IN ('', 'manual', 'topup'))
   OR (status IN ('finalized', 'paid', 'uncollectible') AND tax_status = 'pending')
ORDER BY tenant_id, invoice_number, id;
```

**For each draft,** finalize or void it on the release you run now, before you
upgrade. On v0.12.0 or earlier, Finalize charges the customer's saved card for
what their credit does not cover. From v0.13.0 on, only credit pays a usage
invoice.

**For each issued invoice,** check its total. If it is what the customer
should pay, accept it with this statement. Its amounts do not change. If the
tax is missing and should have been charged, accept it too, and bill the tax
on an invoice you make.

```sql
SET app.bypass_rls = 'on';
UPDATE invoices SET tax_status = 'ok' WHERE id IN ('hc_inv_…');
```

**If the upgrade stopped here,** with `migration 00326 stops on these
invoices`, this migration's file changed nothing and the ones before it stay
applied. They dropped columns the release you came from reads, so that release
does not run on this database.

- For an issued invoice, run the statement above on this database and start
  this release again.
- For a draft, restore the backup you took before the upgrade and start the
  release you came from. Finalize or void the draft there, then upgrade again.

### LiteLLM calls with a call ID over 249 characters

From this release Hardcount bills an embedding, chat or text completion whose
LiteLLM call ID is over 249 characters. v0.11.0 to v0.15.0 refused it. Releases
before v0.11.0 stored it under a longer key than this release builds, so such a
call is billed a second time if you send it again and its period's invoice is
not built yet.

This matters only if the install ever ran a release before v0.11.0. Run this as
the database owner:

```sql
SET app.bypass_rls = 'on';
SELECT count(*) FROM usage_events WHERE char_length(idempotency_key) > 255;
```

At 0 there is nothing to do. Otherwise, when you
[send a window's calls again](ops/runbook/litellm-spend-gap.md#fix) and the
window starts before your upgrade to v0.11.0, add this to the `WHERE` of
`replay.sql`:

```sql
AND NOT (char_length(request_id) > 249 AND call_type IN
  ('completion', 'acompletion', 'chat', 'chat.completion',
   'embedding', 'aembedding', 'text_completion', 'atext_completion'))
```

### Invoices Stripe refused as below its minimum charge

Such an invoice was `pending`, with a notice of its own. A refusal now leaves
it `failed`, as any charge Stripe refuses. One refused before the upgrade
stays `pending` and reads as an invoice nobody has charged yet. Nothing
charges it on its own. Void an invoice, or withdraw a top-up (a `draft`), or
record a payment. With a card on file, **Collect payment** asks Stripe again,
and a refusal then marks it `failed`.

List them before you upgrade: migration 00320 drops the column that marks them.
Run this on v0.15.0 as the database owner, and keep the result:

```sql
SET app.bypass_rls = 'on';
SELECT tenant_id, id, invoice_number, amount_due_cents, currency
FROM invoices
WHERE status IN ('finalized', 'draft') AND payment_status = 'pending'
  AND below_minimum_at IS NOT NULL;
```

No rows means there is nothing to do.

### Payments Stripe is still working on

`payment_status` loses the value `processing`: such a payment is `unknown`, as
every charge whose result is not known yet. Migration 00318 rewrites the
invoices that hold it, and the reconciler asks Stripe about each one on its
first run. Code that reads `processing`, or sends it as the invoice list's
`payment_status` filter, reads or sends `unknown` instead.

A failed invoice now leaves the automatic charge's queue, and 00318 takes the
earlier ones out: their `auto_charge_pending` becomes false. **Collect payment**
charges them, as before. A failed usage invoice stays queued, for credit to pay.

Stop every copy of v0.15.0 before the first new one starts. v0.15.0 does not
run on the upgraded database, which refuses `processing` and has no
`below_minimum_at` column. To go back, restore
the backup.

### Held LiteLLM usage is removed

Hardcount no longer holds a LiteLLM call whose customer or meter does not
exist. It refuses the call, and you send it again once the customer exists
([what to do](integrations/litellm-reference.md#usage-for-a-customer-hardcount-does-not-know-yet)).
Migration 00322 deletes the usage still held.

Before you upgrade, open the **Usage** page in each mode. For each customer it
lists as held, create the customer and click **Release**, or leave it to be
deleted. To bill a deleted call later,
[send it again](ops/runbook/litellm-spend-gap.md#send-refused-calls-again)
from LiteLLM's spend log.

- **A call you discarded is billed if you send it again.** The record that
  stopped it goes with the table.
- **A call whose whole prompt was read from the cache** can be stored with no
  `input` event by an earlier release. If you send such a call again from a
  spend-log row without cache counts, its prompt is billed a second time. Leave
  those calls out.
- **v0.15.0 does not run on the upgraded database.** Stop every copy of it
  before the first new one starts. To go back, restore the backup.

### The backfill route and an event's `origin` are removed

- **Send past usage to `POST /v1/usage-events`.** It takes the same body and any
  past `timestamp`, and a usage-only key can send it. It writes no audit row.
  `POST /v1/usage-events/backfill` answers `404`.
- **`origin` is gone** from the event answer and from the usage CSV export, which
  loses that column. Code that reads the CSV by position must move by one after
  `idempotency_key`. Migration 00323 drops the stored value.
- **`hardcount_usage_unbilled_total` loses its `origin` label,** and
  `hardcount_usage_late_event_total` is gone. For usage that missed its invoice,
  watch `hardcount_usage_unbilled_total{reason="after_close"}`.
- **A LiteLLM body `{"events": [...]}` is refused** with `400`. No LiteLLM log
  format sends it. If something of yours does, send the records as a JSON array.

### The invoice preview and usage below zero

- **Breaking for API callers: `POST /v1/invoices/create_preview` takes only
  `customer_id`.** A body with `subscription_id` or `period` is refused. The
  preview is always of the customer's next invoice, and the code
  `subscription_has_no_cycle` is gone. For the cost of another
  window, call `GET /v1/customers/{id}/usage` with `from` and `to`.
- **The audit row `subscription.net_negative_usage` is no longer written.** If
  you watch for it, watch the server log for `usage below zero` instead
  ([runbook](ops/runbook/usage-below-zero.md)). The dashboard shows an old row
  as "Recorded in an earlier release".

### Failed billing is retried on every run

**Breaking for API callers: `POST /v1/subscriptions/{id}/retry-billing` is
removed.** It answers `404`. Fix the cause and wait for the next hourly run,
or call `POST /v1/billing/run`.

- **The first run after the upgrade tries every failing subscription.** v0.15.0
  made them wait, and stopped trying (`parked`) after eight failures. One
  whose cause is fixed is billed for every period it missed, one invoice per
  period. To see them before you upgrade, read
  `GET /v1/subscriptions?billing=failing`.
- **`billing_failure` keeps `last_error` and `failed_at`.** `attempts`,
  `max_attempts`, `next_attempt_at` and `parked` are gone, and so is the
  error code `billing_not_failing`.
- **`hardcount_billing_failing_subscriptions` has no `state` label.** Alert
  on `{mode="live"}` above 0 for 2 hours in place of `state="parked"`.
- **Stop every old copy before you upgrade.** Migration 00325 drops the
  columns `billing_failure_count` and `billing_next_attempt_at`, which
  v0.15.0 reads with every subscription.

## Upgrade to v0.15.0

v0.15.0 has ten migrations, 00308 to 00317, and no setting change. Three of
them can stop the upgrade: start with
[Before you upgrade to this release](#before-you-upgrade-to-this-release).
The previous release does not run on the upgraded database: 00308 and 00313
drop columns it reads. To go back, restore the backup
([Going back](#going-back)).

### Before you upgrade to this release

Three migrations stop the upgrade while the database holds rows that an
earlier release, or a change by hand, left. Each one's section below has a
query that lists those rows, and a step for each row. Run them on v0.14.0,
as the database owner, in this order:

1. **Run [00308's query](#migration-00308-a-subscription-is-due-at-its-period-end)**
   and do its step for each row it lists.
2. **Run [00311's two queries](#migration-00311-usage-counts-from-the-plans-start)**
   and do their steps. The first lists usage the upgrade stops billing, for
   you to charge another way; the second lists the plans that stop the
   upgrade.
3. **Run [00312's query](#migration-00312-a-subscription-is-billed-on-its-one-plan)**
   and do its step for each row it lists.
4. **Stop every copy of v0.14.0,** even a single copy whose deploy starts
   the new process before it stops the old one
   ([why](#a-charge-hold-ends-on-its-own)).
5. **Take the backup** ([step 2](#before-you-upgrade)), then run 00308's
   query, 00311's second query and 00312's query once more.

   **You see:** no rows from any of them. With every copy stopped first,
   nothing is recorded after the backup, so a restore loses nothing.
6. **Upgrade,** as [Upgrade on one VM](#upgrade-on-one-vm) or
   [Upgrade two or more copies](#upgrade-two-or-more-copies) says.

### Migration 00308: a subscription is due at its period end

A subscription's `next_billing_at` is removed: from the API, the
`subscription.created` and `subscription.canceled` payloads and the
subscription CSV export. Read `current_billing_period_end` instead: it is
the same instant, and it is already in each of them. The subscription list
sorts with `sort=current_billing_period_end`; `sort=next_billing_at` is a
`422`.

**The upgrade stops while an active subscription's `next_billing_at` is not
its period end.** Every release from v0.10.0 on kept the two equal, so only
a row changed by hand, or one an earlier release left, stops it.
`hardcount-doctor` on v0.14.0 reports each one too, under
`live_sub_cycle_stamps_complete_and_watermark_aligned`.

**Before you upgrade, run the query below,** on v0.14.0 and as the database
owner. It lists those subscriptions, and how far their invoices reach:

```sql
SET app.bypass_rls = 'on';
SELECT s.tenant_id, CASE WHEN s.livemode THEN 'live' ELSE 'test' END AS mode,
       s.id, s.customer_id, s.current_billing_period_start AS period_start,
       s.current_billing_period_end AS period_end, s.next_billing_at,
       (SELECT max(i.billing_period_end) FROM invoices i
         WHERE i.subscription_id = s.id AND i.status <> 'voided') AS billed_to
FROM subscriptions s
WHERE s.status = 'active'
  AND s.next_billing_at IS DISTINCT FROM s.current_billing_period_end
ORDER BY s.tenant_id, mode, s.id;
```

**You see:** no rows, or one row for each such subscription. `billed_to` is
the latest period end an invoice bills, voided invoices aside. If it is
after `period_start`, an invoice already bills time in this period, and
closing the period would bill that time again, or fail on that invoice, on
either release. Change nothing on that row, and ask in
[GitHub Discussions](https://github.com/gethardcount/hardcount/discussions)
with the query's row. For each other row:

- **`next_billing_at` is another time:** the period end is the right
  instant. A period's invoice bills the usage from `period_start` to
  `period_end`, and the next period starts at `period_end`;
  `next_billing_at` only decided when the invoice was built and the date it
  carries. Give the row its period end, below. The first billing run once
  the invoice grace after `period_end` has passed bills the period; if
  `period_end` is past, the next run bills it and each period that ended
  since.
- **`next_billing_at` is empty:** no billing run picks this subscription up
  on v0.14.0, so no run has billed this period. Once the row has its period
  end, it is due at `period_end`, and its first invoice bills the whole
  period, from `period_start`. If `period_end` is months back, the same run
  bills each period that ended since, one invoice for each period with
  usage. Before you let it bill, check:
  1. that the customer should still be on this plan, on their page in the
     dashboard;
  2. that their usage since `period_start` is usage they owe: the customer's
     usage view shows it.

  Then give the row its period end, below. If a check fails, let the run
  bill the ended periods all the same. Then end the plan if they should no
  longer be on it (**End plan** on their page, or
  `DELETE /v1/customers/{id}/plan`), and give back what they do not owe as
  credit, with **Grant credit** on their page or `POST /v1/credits/grant`.
- **`period_end` is empty:** the row has no period, so neither release
  bills it: v0.14.0's billing run refuses it on each try. Give it its period
  end, below, which empties `next_billing_at`. Then end its plan, which
  bills nothing, and put the customer on a plan again if they should have
  one.

On v0.14.0, End plan refuses a listed row with `unbilled_period` once its
`period_end` has passed. Give it its period end first.

To give a row its period end, run as the database owner on v0.14.0, with
the row's `id`:

```sql
SET app.bypass_rls = 'on';
UPDATE subscriptions SET next_billing_at = current_billing_period_end
WHERE id = '<id>' AND status = 'active';
```

**You see:** `UPDATE 1`. When the query shows no rows, go on to
[00311's queries](#migration-00311-usage-counts-from-the-plans-start).

**If the upgrade stopped here,** with `migration 00308 bills a subscription
at its period end, and these active subscriptions are due at another time`,
it changed nothing, and the migrations before it stay applied: the database
is at migration 00307, v0.14.0's own. Start v0.14.0 again on it, do the
steps above for each subscription the error names, and upgrade again. There
is no backup to restore.

### Migration 00311: usage counts from the plan's start

A plan bills usage from the instant it starts, not from 00:00 that day.
Usage stamped before a customer's plan started is billed by the plan they
had then, or by no one. Its answer says `outside_subscription`, and a held
call released into the customer counts under `outside_open_period`. To
charge for it, take it from the customer's credit
(`POST /v1/credits/adjust`) or put it on an invoice you make. The first
period shown and printed still runs from 00:00 to the 1st.

On v0.14.0, a plan started during the day billed that day's usage from
00:00, except for a meter that another plan of the customer billed earlier
that day: that meter it billed from where the other plan stopped.

**What the upgrade changes.** A plan in its first period that started on
the day another plan of the customer ended, at or before its start (a move,
or an end and a new plan the same day), bills its usage from its start. On
v0.14.0 its first invoice also billed:

- the usage between the other plan's end and its start;
- the usage before the other plan's end, of a meter the other plan did not
  bill.

Neither is billed after the upgrade. A plan in its first period with no
other plan ended that day still bills that day from 00:00, until its first
invoice. Ended plans and plans past their first period with the same shape
change too, and no invoice changes: the usage and margin views over that
day count their usage from their start. Time an earlier release put on two
plans at once is not changed: over invoiced time, those views count it
under both plans, where v0.14.0 counted it under one.

**Before you upgrade, run the query below,** on v0.14.0 and as the database
owner. It lists each plan that bills less, and by meter, the usage it bills
on v0.14.0 and not after the upgrade:

```sql
SET app.bypass_rls = 'on';
WITH moved AS (
  SELECT s.tenant_id, s.livemode, s.id, s.customer_id, s.started_at, f.plan_id,
         f.starts_at AS row_start,
         (SELECT max(b.ends_at) FROM subscriptions o
            JOIN billing_intervals b ON b.subscription_id = o.id
           WHERE o.customer_id = s.customer_id AND o.id <> s.id
             AND o.current_billing_period_start IS NOT NULL
             AND o.current_billing_period_end IS NOT NULL
             AND b.ends_at > b.starts_at AND b.ends_at > f.starts_at
             AND b.ends_at <= s.started_at) AS other_end
  FROM subscriptions s
  JOIN LATERAL (SELECT plan_id, starts_at FROM billing_intervals
                 WHERE subscription_id = s.id ORDER BY starts_at LIMIT 1) f ON true
  WHERE s.status = 'active' AND f.starts_at < s.started_at
    AND s.current_billing_period_start <= f.starts_at
)
SELECT m.tenant_id, CASE WHEN m.livemode THEN 'live' ELSE 'test' END AS mode,
       m.id, m.customer_id, m.other_end, m.started_at, me.name AS meter,
       u.properties AS labels,
       sum(u.quantity) FILTER (WHERE u."timestamp" >= m.other_end) AS after_other_end,
       sum(u.quantity) FILTER (WHERE u."timestamp" < m.other_end) AS before_other_end
FROM moved m
JOIN usage_events u ON u.customer_id = m.customer_id
 AND u."timestamp" >= m.row_start AND u."timestamp" < m.started_at
JOIN meters me ON me.id = u.meter_id
WHERE m.other_end IS NOT NULL
  AND EXISTS (SELECT 1 FROM plan_prices p
               WHERE p.plan_id = m.plan_id AND p.meter_id = u.meter_id)
GROUP BY m.tenant_id, m.livemode, m.id, m.customer_id, m.other_end, m.started_at, me.name, u.properties
ORDER BY m.tenant_id, mode, m.id, meter, u.properties::text;
```

**You see:** no rows, or one row for each such plan, meter and set of
labels (the events' `dimensions`), in the meter's units. `other_end` is
when the other plan stopped billing, and `started_at` when this one
started. A row's amount times the plan's price for its labels is the money.

- `after_other_end` is the usage between them. v0.14.0 bills it on this
  plan's first invoice; after the upgrade, no plan bills it.
- `before_other_end` is the usage from 00:00 to the other plan's end.
  v0.14.0 bills on this plan's first invoice the part after the other plan
  stopped billing the meter: all of it for a meter the other plan did not
  price, from the removal for one whose price it removed from now, and
  none for one it priced to its end (its final invoice lists those). After
  the upgrade, this plan does not bill it.

The query lists every meter the plan has a price for. A price added after
the plan started, or removed before, billed nothing there: the plan's
invoice preview on v0.14.0 (`POST /v1/invoices/create_preview`) shows what
it bills.

To keep v0.14.0's billing for a plan, upgrade after its first invoice is
built: its period ends at the next 1st, and the invoice follows one
invoice grace later. Otherwise charge the amount yourself after the
upgrade, from the customer's credit or on an invoice you make
([late usage](concepts/usage-events.md#late-usage)).

**The upgrade stops while an active plan has time not invoiced yet that
another plan of the customer billed.** Without the change, that time is
billed once; after it, it would be billed on both. It comes only from
v0.14.0 and earlier releases: a plan v0.12.0 canceled to pass
[00282](#migration-00282-a-customer-has-one-plan) while another kept
running, a plan that started while an end was being written, which this
release refuses, or a plan with no `started_at`, which
`hardcount-doctor` on v0.14.0 reports under
`live_sub_cycle_stamps_complete_and_watermark_aligned`. Run this
query on v0.14.0 too:

```sql
SET app.bypass_rls = 'on';
SELECT s.tenant_id, CASE WHEN s.livemode THEN 'live' ELSE 'test' END AS mode,
       s.id, s.customer_id, s.started_at, s.current_billing_period_start AS period_start,
       s.current_billing_period_end AS period_end,
       o.id AS other_id, max(b.ends_at) AS other_billed_to
FROM subscriptions s
JOIN subscriptions o ON o.customer_id = s.customer_id AND o.id <> s.id
JOIN billing_intervals b ON b.subscription_id = o.id
WHERE s.status = 'active'
  AND s.current_billing_period_start IS NOT NULL
  AND o.current_billing_period_start IS NOT NULL
  AND o.current_billing_period_end IS NOT NULL
  AND b.ends_at > b.starts_at
  AND b.ends_at > GREATEST(s.current_billing_period_start, s.started_at)
GROUP BY s.tenant_id, s.livemode, s.id, s.customer_id, s.started_at,
         s.current_billing_period_start, s.current_billing_period_end, o.id
ORDER BY s.tenant_id, mode, s.id, o.id;
```

**You see:** no rows, or one row for each such plan and the other plan.
A test-mode plan stops the upgrade too. For each one, do either:

- **End the plan and put the customer on it again,** on their page or with
  `DELETE /v1/customers/{id}/plan` then `POST /v1/customers/{id}/plan`. The
  final invoice bills the usage so far as v0.14.0 does, and is collected
  as any other; the new plan starts now, after every other end. It sends
  `subscription.canceled` and `subscription.created`, and the usage
  between the two calls is billed by neither. The new plan is then a row
  of the first query.
- **Wait for its period's invoice:** once the billing run has billed the
  period that ends at `period_end`, the row is gone.

When the query shows no rows, go on to
[00312's query](#migration-00312-a-subscription-is-billed-on-its-one-plan).

**If the upgrade stopped here,** with `migration 00311 bills a plan's usage
from the instant it started`, it changed nothing. The migrations before it
stay applied: the database is at migration 00310, and v0.14.0 does not run
on it, because 00308 dropped `next_billing_at`, which v0.14.0 reads.
Nothing was billed differently. Restore the backup taken before the
upgrade, start v0.14.0, do the steps above for each plan the error names,
and upgrade again.

### Migration 00312: a subscription is billed on its one plan

A subscription bills its usage on one plan, the one it is on, from where
its billing started to where it ended. Releases before v0.13.0 could split
a subscription's billing intervals inside a period: a plan, item or
quantity change in the middle of it, up to v0.10.x, or a plan change at its
end, in v0.11.x and v0.12.x. They billed each part on its own plan.

**What the upgrade changes.** No invoice and no bill. The usage and margin
views over invoiced time count a subscription's usage on its one plan, at
its current period's prices, as they already did for a plan that was never
changed. Over a period an earlier release split, they can differ from the
invoice, which stays as it was issued.

**The upgrade stops while:**

1. an active subscription's time not invoiced yet holds a billing interval
   an earlier release split off: one on another plan, or one that starts
   after the later of the subscription's period start and its start;
2. a canceled subscription's billing interval is still open. Every cancel
   ends it.

**Before you upgrade, run the query below,** on the release you run now and
as the database owner. It lists each billing interval that stops the
upgrade. It reads `subscriptions.plan_id`, which v0.12.0 added: from
v0.11.x, upgrade to v0.14.0 first, where the queries of 00308 and 00311 run
too.

```sql
SET app.bypass_rls = 'on';
SELECT 'unbilled time has another row' AS what, s.tenant_id,
       CASE WHEN s.livemode THEN 'live' ELSE 'test' END AS mode, s.customer_id, s.id,
       s.current_billing_period_end AS period_end, bi.plan_id, bi.starts_at, bi.ends_at
FROM subscriptions s JOIN billing_intervals bi ON bi.subscription_id = s.id
WHERE s.status = 'active'
  AND (bi.ends_at IS NULL OR bi.ends_at > s.current_billing_period_start)
  AND (bi.plan_id <> s.plan_id OR bi.starts_at > GREATEST(s.current_billing_period_start, s.started_at))
UNION ALL
SELECT 'canceled with an open row', s.tenant_id,
       CASE WHEN s.livemode THEN 'live' ELSE 'test' END, s.customer_id, s.id,
       s.current_billing_period_end, bi.plan_id, bi.starts_at, bi.ends_at
FROM subscriptions s JOIN billing_intervals bi ON bi.subscription_id = s.id
WHERE s.status = 'canceled' AND bi.ends_at IS NULL
ORDER BY 2, 3, 5, 8;
```

**You see:** no rows, or one row for each such billing interval. For each
row:

- **`unbilled time has another row`:** wait for the subscription's period
  to be invoiced. It ends at `period_end`, which can be a day other than
  the 1st for a period an earlier release opened, and the billing run
  bills it once the invoice grace period has passed. A period whose close
  failed waits until you retry it: `POST /v1/subscriptions/{id}/retry-billing`,
  or **Retry billing** in the dashboard. Once the period is invoiced, its
  rows are gone from the query. A subscription an earlier release changed is
  listed with each of its rows in that time: the one before the change and
  the one after.
- **`canceled with an open row`:** time does not clear it. Give the row the
  end every cancel writes, with the statement below. It changes no invoice:
  no release bills a canceled subscription's usage after its cancel.

  ```sql
  SET app.bypass_rls = 'on';
  UPDATE billing_intervals bi
     SET ends_at = GREATEST(bi.starts_at, LEAST(s.canceled_at, s.current_billing_period_end))
    FROM subscriptions s
   WHERE s.id = bi.subscription_id AND s.status = 'canceled' AND bi.ends_at IS NULL;
  ```

  **You see:** `UPDATE` and the number of rows the query listed as
  `canceled with an open row`.

When the query shows no rows, the checks are done: do steps 4 to 6 of
[Before you upgrade to this release](#before-you-upgrade-to-this-release).
Stop every copy of the release you run, take the backup, run the three
queries once more, and upgrade.

**If the upgrade stopped here,** with `migration 00312 reads each
subscription's billing intervals as one plan's`, it changed nothing. The migrations before it
stay applied: the database is at migration 00311. The release you ran
before does not run on it, because 00308 dropped `next_billing_at`, which
it reads. Nothing was billed differently. Go on one of two ways:

1. **If every interval the error names is a canceled subscription's,** run
   the statement above on this database, as the database owner, and start
   this release again.
2. **Otherwise,** restore the backup taken before the upgrade, start the
   release you ran before, do the steps above, and upgrade again.

### A draft waiting for tax is no longer retried

Hardcount no longer calculates a draft's failed tax again by itself. The
draft waits until you finalize it: Finalize works the tax out again, and
issues the invoice if that works.

**On v0.15.0 or earlier, run the query below** as the database owner. Later
releases do not have the columns it reads. It lists the drafts waiting for tax:

```sql
SET app.bypass_rls = 'on';
SELECT tenant_id, CASE WHEN livemode THEN 'live' ELSE 'test' END AS mode,
       invoice_number, id, customer_id, tax_error_code, tax_deferred_at
FROM invoices
WHERE status = 'draft' AND tax_status = 'pending'
ORDER BY tenant_id, mode, invoice_number;
```

**You see:** no rows, or one row for each such draft. `tax_error_code`
names the cause. On `provider_outage` or `unknown`, finalize the draft
again; on the others, fix the cause first ([what each code
means](ops/tax-calculation.md#when-tax-cannot-be-worked-out)).

### Migration 00313: `tax_retry_count` is removed

The invoice in the API and in webhook events no longer has
`tax_retry_count`: it counted the tries of the removed tax retry. Drop code
that reads it. The migration drops the column and its values, and the
index the retry listed drafts by. It clears `tax_next_retry_at` on drafts,
which nothing retries now. On an invoice past draft that field still says
when a failed tax commit or reversal is tried next, and stays.

### Retry tax is removed; Finalize works the tax out

`POST /v1/invoices/{id}/retry-tax` answers `404`, and `retry_tax` leaves the
codes in an invoice notice's `actions`. Once a draft's tax problem is fixed,
call `POST /v1/invoices/{id}/finalize`: it works the tax out again, and
issues the invoice if that works. Audit-log rows with action `retry_tax`
stay, and `GET /v1/audit-log?action=retry_tax` still finds them.

After the upgrade, reload open dashboard tabs: a tab loaded before it still
shows a Retry tax button, which now fails, and may keep Finalize disabled on
a draft waiting for tax.

### An invoice's notice has no `next_attempt_at`

`attention.next_attempt_at` leaves invoice responses: only the automatic tax
retry set it. Drop code that reads it.

### Every tax notice on a draft is `critical`

A tax notice on a draft was a `warning`, or `info` once Stripe was
connected, while Hardcount retried the tax by itself. Now every one is
`critical`, since nothing calculates the tax again until someone finalizes.
Code that filters notices by severity sees more `critical` ones.

### Connecting Stripe or saving a billing profile retries no tax

`POST /v1/settings/stripe` no longer starts a tax retry of the drafts whose
tax waited because Stripe was not connected or its key was rejected, and its
answer has no `retries_queued`. Saving a customer's billing profile no longer
retries the tax of their drafts. Nothing to do before you upgrade. After it,
once a draft's tax problem is fixed, finalize it: Finalize works the tax out
again. Drop code that reads `retries_queued`.

### Finalize's tax refusal names the cause

`POST /v1/invoices/{id}/finalize` on a draft whose tax cannot be calculated
still answers `409`, now with a code that starts `tax_` in place of
`invalid_state`; [Tax calculation](ops/tax-calculation.md#when-tax-cannot-be-worked-out)
says what to do on each. Nothing to do before you upgrade. After it, change code that matched
`invalid_state` for this refusal.

### A charge hold ends on its own

A charge holds its invoice for 5 minutes. Once that hold has ended, the
next charge takes the invoice, and void, offline payment and the hosted page
work again. The reconciler no longer clears ended holds, and the metric
`hardcount_stale_charge_hold_resolutions_total` is gone: remove alerts and
dashboards that read it.

**Stop every old copy before the first new one starts**
([Upgrade two or more copies](#upgrade-two-or-more-copies)). That holds for
a single copy too, when your deploy starts the new process before it stops
the old one. While an old copy and a new one run at once, a charge on the
old one and a hosted-page payment on the new one can, rarely, both take the
money for one invoice. It needs three things at once: a charge on the old
copy that stalls while it records its payment, across the moment its hold
ends; a click on **Pay** whose request is still running at that moment; and
a second click on **Pay** after the hold has ended, before that charge has
recorded its payment. Hardcount flags the second payment
(`payment.duplicate_charge`) for you to refund in Stripe.

The same overlap can refund a customer twice. Two presses of **Retry
refund** on one credit note, one served by an old copy and one by a new
copy, send its card refund under two idempotency keys, and Stripe can make
both refunds. The second one may not be flagged: check the payment's refunds in
Stripe for any credit note retried during the upgrade.

## Upgrade to v0.14.0

v0.14.0 has no migration and no setting change: from v0.13.2 it is a change
of images ([Upgrade on one VM](#upgrade-on-one-vm)), then a press of
**Update prices**, as below. From v0.13.1, the same holds: v0.13.2 had no
migration. From v0.13.0, the v0.13.1 section below applies first.

### OpenAI billed right: press Update prices

The AI price list moves to version 2.0.0, with OpenAI's prices of
2026-12-13. A plan made from the list keeps its prices until you press
**Update prices** on its page
([how](ai-pricing.md#update-a-plan-from-the-list)). Press it on each such
plan right after upgrading. Until then:

- **OpenAI cache writes reported by lifetime are not billed.** From
  LiteLLM 1.111.0, a `/v1/responses` call to GPT-5.6 or later carries its
  cache writes as `cache_write_30m` and `cache_write_12h`. Before this
  release they billed as `input`. Until the plan has their prices, they
  show on **Home** as usage no price bills, and the hourly webhook names
  them.
- **Eight OpenAI names are not billed:** `gpt-5-codex`, `gpt-5-chat`,
  `gpt-5-chat-latest`, `gpt-5.1-codex`, `gpt-5.1-codex-max`,
  `gpt-5.1-codex-mini`, `gpt-5.1-chat` and `gpt-5.1-chat-latest`. They were
  billed as `gpt-5` or `gpt-5.1`: seven at their own rates, and
  `gpt-5.1-codex-mini` at five times its rate. Each has its own price in
  the list now.
- **A prompt over 272,000 tokens bills at the short rate,** as before. The
  long-context prices come with the update.

The usage above that arrives before the update stays unbilled: the new
prices count from the update, or from each customer's next billing period.
On a plan customers use, pick **From now** in the dialog. To bill what came
before, send a one-off invoice
([runbook](ops/runbook/usage-with-no-price.md)).

Update prices changes only the list's own prices. Two cases need a step by
hand:

- **OpenAI prices you set yourself.** On a plan you made by hand, or for a
  price the update marks **Set by you**, **Removed by you** or **Provider
  not taken**, add the prices yourself: `cache_write_30m` and
  `cache_write_12h` for each GPT-5.6 model, and a price for each of the
  eight names.
- **A price you added with `model_raw` or `provider`** on one of the
  models with long-context prices. Update prices leaves that model's
  long-context price out as **Would clash with another price**, so long
  prompts stay at the short rate. Before you press it, add
  `context_tier: prompt_up_to_272k` to your price.

Some OpenAI names are no longer priced as the model their name starts
with. They have no price in the list, and none until you add one
([how](ai-pricing.md#price-a-model-the-list-does-not-cover)):

- **Names that were billed at the wrong rate,** such as `gpt-5-pro`
  (billed as `gpt-5`), `gpt-5.5-cyber`, and the
  `-audio-preview`, `-search-preview` and `-deep-research` names.
- **Names that were billed at their own token rates:** `gpt-5-search-api`,
  which the list leaves out with the other search models, and
  `gpt-4-turbo-preview` and `o1-preview`, which neither OpenAI's pricing
  page nor LiteLLM's price map lists any more.
- **An Azure deployment named after a model,** such as `gpt-4o-eu`.

## Upgrade to v0.13.2

v0.13.2 has no migration and no setting change: from v0.13.1 it is a change
of images ([Upgrade on one VM](#upgrade-on-one-vm)). From v0.13.0, the
v0.13.1 section below applies first.

## Upgrade to v0.13.1

These sections apply on the way to v0.13.1, to an install on v0.13.0.

### Migration 00306: a refund's tax goes to Stripe Tax line by line

If you run two or more copies, stop every old copy before the first new
one starts ([Upgrade two or more copies](#upgrade-two-or-more-copies)). An
old copy can send a credit note's tax reversal the old way, and Stripe can
then refuse a later note for the same invoice
([what to do](ops/runbook/credit-note-tax-reversal-failing.md)).

Credit notes on invoices whose tax Stripe Tax recorded before the upgrade
still reverse it as a flat refund, so Stripe's figure can differ from the
note's by a few cents
([why](ops/tax-calculation.md#a-refunds-tax-at-stripe-tax)).

### Migration 00307: a failed tax reversal waits for its next try

It adds two empty columns. A note whose tax reversal already fails is
tried at the first sweep after the upgrade, then waits before each next
try, up to 12 hours.

## Upgrade to v0.13.0

These sections apply on the way to v0.13.0, to an install on v0.12.0.

### Your API keys stop working

**Every API key made since v0.9.3 stops working when you upgrade.** A
request with one answers `401`. Hardcount now stores a key as SHA-256 of
the key and finds it by that hash. Those keys were stored with a salt, so
they are not found. The upgrade marks them revoked: they stay in the key
list as revoked, and no audit entry is written for it. Keys the setup
command made in v0.9.3 or earlier were stored without a salt and keep
working ([why](adr/141-api-key-storage-and-rotation.md#amendment-2026-12-06-no-salt)).

**After the upgrade:**

1. Sign in to the dashboard, open **API keys**, and create each key you
   need again, in the same mode and of the same type (secret or usage only).
2. Put each new key where the old one was:
   - the LiteLLM callback's or plugin's usage key, `HARDCOUNT_INGEST_KEY`
     ([LiteLLM](integrations/litellm.md));
   - a gateway's key, for `GET /v1/gate`;
   - your own code and scripts;
   - on a quick start install, `deploy/compose/quickstart-credentials.json`.

Until step 2 is done, usage that LiteLLM sends is refused, and the gate
answers `401` to a gateway that asks with an old key.

### The subscription create and cancel routes are removed

After the upgrade, `POST /v1/subscriptions` answers `405`, since `GET`
stays on that path, and `POST /v1/subscriptions/{id}/cancel` answers
`404`. Nothing to do before you upgrade. After it, change
any code or script that calls them:

| You called | Call instead |
|---|---|
| `POST /v1/subscriptions` for a new customer | `POST /v1/customers` with `plan_id` |
| `POST /v1/subscriptions` for a customer with no plan | `POST /v1/customers/{id}/plan` with `plan_id` |
| `POST /v1/subscriptions/{id}/cancel`, then a create on another plan | `POST /v1/customers/{id}/plan` with the new `plan_id`: one call, which bills the old plan's usage so far on a final invoice |
| `POST /v1/subscriptions/{id}/cancel` | `DELETE /v1/customers/{id}/plan`; its answer's `final_invoice_id` names the final invoice |

The new plan's record is named after the plan; its `code` is its own ID.
Reading subscriptions, `retry-billing`, the timeline and the
`subscription.created` and `subscription.canceled` events are unchanged.
The code `customer_has_no_subscription` is now `customer_has_no_plan`.

In the dashboard, the Subscriptions pages are gone. A customer's plan, its
past plans, **Move**, **End plan**, a billing failure and **Retry billing**
are on the customer page. Home counts the customers whose billing is
failing and opens them in the customer list, where the Subscriptions page
had a **Billing failing** tab. A plan's page lists the customers on it.

### Credit pays usage invoices only

**A customer's prepaid credit no longer pays an invoice you make.** It pays
only their usage invoices, the ones their plan's billing makes. An invoice
you make by hand is paid in money: **Collect payment** charges the
customer's card for the whole amount, and answers `409` `no_payment_method`
when they have no card. Before, it applied their credit first, and each
billing run applied credit that arrived later. A top-up is paid by card, as
before. Credit already applied to an invoice stays applied.

**Before you upgrade, run this query,** on v0.12.0 and as the database
owner. It lists each unpaid invoice you made whose customer holds credit in
its currency. After the upgrade, that credit does not pay it:

```sql
SET app.bypass_rls = 'on';
SELECT * FROM (
  SELECT i.tenant_id, i.livemode, c.external_id AS customer, i.invoice_number,
         i.amount_due_cents, i.currency,
         (SELECT COALESCE(sum(l.amount_cents), 0) FROM customer_credit_ledger l
           WHERE l.tenant_id = i.tenant_id AND l.customer_id = i.customer_id
             AND UPPER(l.currency) = UPPER(i.currency)) AS credit_cents
  FROM invoices i
  JOIN customers c ON c.id = i.customer_id
  WHERE i.status = 'finalized'
    AND COALESCE(i.billing_reason, '') IN ('', 'manual')
    AND i.payment_status IN ('pending', 'failed')
    AND i.amount_due_cents > 0
) unpaid
WHERE credit_cents > 0
ORDER BY tenant_id, livemode DESC, customer, invoice_number;
```

**You see:** one row per invoice, with the customer's credit in
`credit_cents`. To have their credit pay one, collect it on v0.12.0 before
you upgrade: `POST /v1/invoices/{id}/collect`, or **Collect payment** on its
page when the customer has a card. It applies their credit first, then
charges their card for the rest. With no card it answers `409`
`no_payment_method`, and the credit it applied stays applied.

### A top-up can be paid for 60 days

**An unpaid top-up made more than 60 days before you upgrade can no longer
be paid.** **Collect payment** and **Record a payment** answer `409`
`topup_too_old`, and its page says the offer has expired. A payment already
started on it still goes through. Withdraw it and sell the credit again
([tax on prepaid credit](ai-pricing.md#tax-on-prepaid-credit)).

### Migrations 00303 to 00305: usage keeps when it arrived

**The `usage.unpriced` webhook reports usage sent after the upgrade.**
Each usage event now keeps when it reached Hardcount (`ingested_at`), and
the webhook reports by it. Events stored before carry none, so no event
reports them; Home's list still shows them. The upgrade adds the column,
which does not rewrite `usage_events`, and builds an index on the rows no
price bills. The index does not block writes, but it reads the whole table:
about 6 seconds for 5 million rows.

### Migrations 00300 to 00302: usage keeps what Hardcount found

**Home's list of usage no price bills starts empty.** Each usage event now
keeps the `billing_status` Hardcount answered when it arrived, and the list
(Home's **Usage no price bills** card and `GET /v1/usage/unpriced`) reads
it. Events stored before the upgrade carry none, so the list shows usage
sent after it, and a replay of an older event still answers no
`billing_status`. The upgrade adds two columns to `usage_events`, checks
every row against a new constraint and builds an index. Neither the check
nor the index blocks writes, but each reads the whole table, so on a large
one they take a while.

### Migration 00299: usage drafts waiting for tax

**A usage invoice still a draft because its tax is pending becomes untaxed
when you upgrade, as a usage invoice made now is.** Its tax status turns ok,
its lines read that credit pays them, and no amount changes. Migration 00294
stops on such a draft only in live mode on an account that charges tax, so
this meets the ones left in test mode and on an account that has stopped
charging tax. After the upgrade, only **Finalize** on the draft's page (or
`POST /v1/invoices/{id}/finalize`) issues it: a tax retry no longer
finalizes an invoice. Nothing flags it for attention after the upgrade, so
list the drafts first with the query below.

**The upgrade stops, changing nothing, and names each usage draft that
holds a tax it would mishandle.** That is one whose tax is pending and that
holds a tax amount or a tax calculation. In live mode, it is also one that
holds a Stripe Tax calculation not recorded at Stripe, since finalize no
longer checks its expiry. Restore the backup you took before the upgrade and start v0.12.0.
There, finalize or void each listed draft, then upgrade again. Click
**Retry tax** first if its tax is pending or **Finalize** asks for it.

Run this in `psql` as the database owner on v0.12.0:

```sql
SET app.bypass_rls = 'on';
SELECT i.tenant_id, i.livemode, i.invoice_number, i.id, i.tax_status,
       i.tax_amount_cents, i.tax_calculation_id,
       i.tax_status <> 'pending'
         OR i.tax_amount_cents <> 0 OR i.tax_calculation_id <> ''
         OR EXISTS (SELECT 1 FROM invoice_line_items li
                     WHERE li.invoice_id = i.id AND li.tax_amount_cents <> 0) AS stops_upgrade
FROM invoices i
WHERE i.status = 'draft'
  AND COALESCE(i.billing_reason, '') NOT IN ('', 'manual', 'topup')
  AND (i.tax_status = 'pending'
       OR (i.livemode AND i.tax_calculation_id <> ''
           AND COALESCE(i.tax_transaction_id, '') = ''))
ORDER BY i.tenant_id, i.livemode DESC, i.invoice_number;
```

**You see:** one row per usage draft the upgrade changes or stops on. Where
`stops_upgrade` is true, finalize or void the draft on v0.12.0 first. The
others the upgrade makes untaxed: finalize each on its page afterwards.

If you priced tax-inclusive on Stripe Tax with v0.9.2 or earlier, run the
check in
[Invoices an earlier version under-billed](ops/tax-calculation.md#invoices-an-earlier-version-under-billed)
first: after this upgrade it no longer finds such a draft.

In test mode, a usage draft can carry tax with a Stripe Tax calculation
never recorded at Stripe. It now finalizes with no expiry check, so if the
calculation has expired, its tax is not recorded with Stripe.

### Migration 00297: the low-credit warning follows the live figure

**If your code tops up on `credit.balance_low`, deploy the guide's new
handler before you upgrade.** The event now comes when the live figure falls
below your threshold, while the settled balance is usually still above it.
A handler that reads `GET /v1/credits/balance/{customer_id}` again finds the
balance above the threshold and does nothing. It then tops up only on
`credit.balance_depleted`, when an invoice draws the credit, after the gate
has refused the customer. Read `GET /v1/credits/balance/{customer_id}/live`
instead, and compare `estimated_remaining_cents`, in its `balances` list,
with the threshold
([the handler](guides/automatic-top-up.md)).
The new handler works with the event before and after the upgrade.

After the upgrade:

- A customer who holds credit and whose live figure is already below the
  threshold is warned once, even one warned before the upgrade. Their
  settled balance can be well above the threshold, so expect a round of
  warnings, and of top-ups if your handler makes them.
- The first check reads the customers whose usage or credit moved in the
  last hour. The others are checked at their next usage or credit change.
- `reason` on those first warnings looks back an hour, so a refund from
  before that reads as `usage`.

### Migration 00294: the tax moves to the credit purchase

**A top-up now carries the tax, and a usage invoice carries none.** When
you sell Bob $100.00 of credit and your account charges 20% VAT, he pays
$120.00: $100.00 plus $20.00 VAT. The top-up, its page, its email and its
PDF show all three. The $100.00 of credit pays his usage invoices, which
show no tax and say "Paid from prepaid credit. Any tax was charged when the
credit was bought." A top-up's price is always before tax, even when your
prices include tax. Invoices you make by hand are taxed as before.

**On an account that charges tax, the upgrade stops while it holds, in live
mode, something the new rule would tax twice or not at all,** and names
each:

- credit with no tax that can still pay usage: credit sold on v0.12.0, and
  credit a credit note or a void gave back. Expired credit counts while a
  period close still owes it;
- an unpaid top-up with no tax;
- a usage invoice that carries tax and that credit can still pay: one with
  an amount due, or one written off with credit applied;
- a usage draft whose tax is pending or charged.

An account charges tax when it uses Stripe Tax, or the manual provider at a
rate above 0. Credit and top-ups of a customer marked exempt or reverse
charge do not stop it, and neither does test mode. Credit nobody bought
does not stop it either: promotional credit, a grant with no kind, and a
positive adjustment. After the upgrade it pays usage with no tax, as new
promotional credit does. If a customer paid you for such credit, deduct it
and refund it as in step 5.

**Before you upgrade, run this query,** on v0.12.0 and as the database
owner. It lists what stops the upgrade:

```sql
SET app.bypass_rls = 'on';
WITH charging AS (
  SELECT tenant_id FROM tenant_settings
  WHERE tax_provider = 'stripe_tax' OR (tax_provider = 'manual' AND tax_rate > 0)
)
SELECT g.tenant_id, 'credit with no tax' AS kind, c.external_id AS customer,
       NULL AS invoice, sum(g.amount_cents - g.consumed_cents) AS cents, g.currency
FROM customer_credit_ledger g
JOIN charging USING (tenant_id)
JOIN customers c ON c.id = g.customer_id
LEFT JOIN customer_billing_profiles bp ON bp.customer_id = g.customer_id
WHERE g.livemode AND g.amount_cents > g.consumed_cents
  AND COALESCE(bp.tax_status, 'standard') NOT IN ('exempt', 'reverse_charge')
  AND ((g.grant_kind = 'commit'
        AND NOT EXISTS (SELECT 1 FROM invoice_line_items li
                         WHERE li.invoice_id = g.source_invoice_id
                           AND li.commit_granted_cents IS NOT NULL AND li.tax_amount_cents > 0))
       OR g.source_credit_note_id IS NOT NULL
       OR g.source_invoice_reversal_id IS NOT NULL)
  AND (g.expires_at IS NULL OR g.expires_at >= now()
       OR EXISTS (SELECT 1 FROM subscriptions s
                   WHERE s.tenant_id = g.tenant_id AND s.customer_id = g.customer_id
                     AND s.status = 'active' AND s.next_billing_at <= g.expires_at)
       OR EXISTS (SELECT 1 FROM invoices d
                   WHERE d.tenant_id = g.tenant_id AND d.customer_id = g.customer_id
                     AND d.billing_reason = 'subscription_cycle' AND d.issued_at <= g.expires_at
                     AND (d.status = 'draft' OR d.auto_charge_pending)))
GROUP BY g.tenant_id, c.external_id, g.currency
UNION ALL
SELECT i.tenant_id, 'unpaid top-up with no tax', c.external_id, i.id,
       i.total_amount_cents, i.currency
FROM invoices i
JOIN charging USING (tenant_id)
JOIN customers c ON c.id = i.customer_id
LEFT JOIN customer_billing_profiles bp ON bp.customer_id = i.customer_id
WHERE i.livemode AND i.billing_reason = 'topup' AND i.status = 'draft'
  AND i.tax_amount_cents = 0
  AND COALESCE(bp.tax_status, 'standard') NOT IN ('exempt', 'reverse_charge')
UNION ALL
SELECT i.tenant_id,
       CASE i.status WHEN 'finalized' THEN 'usage invoice with tax, amount due'
                     WHEN 'uncollectible' THEN 'usage invoice with tax, written off'
                     ELSE 'usage draft with tax' END,
       c.external_id, i.invoice_number,
       CASE i.status WHEN 'finalized' THEN i.amount_due_cents
                     WHEN 'uncollectible' THEN i.credits_applied_cents END,
       i.currency
FROM invoices i
JOIN charging USING (tenant_id)
JOIN customers c ON c.id = i.customer_id
WHERE i.livemode
  AND COALESCE(i.billing_reason, '') NOT IN ('', 'manual', 'topup')
  AND ((i.status = 'finalized' AND i.tax_amount_cents > 0 AND i.amount_due_cents > 0)
    OR (i.status = 'uncollectible' AND i.tax_amount_cents > 0 AND i.credits_applied_cents > 0)
    OR (i.status = 'draft' AND (i.tax_status = 'pending' OR i.tax_amount_cents > 0)))
ORDER BY 1, 2, 3, 4;
```

**You see:** one row per customer's credit or per invoice, with what it is
in `kind`. For credit, `cents` is what is left; for a top-up, its total;
for an invoice written off, the credit applied to it. Clear them on
v0.12.0, in this order:

1. Sell no credit until the upgrade: credit sold on v0.12.0 is sold without
   tax. On each unpaid top-up, use **Withdraw**.
2. On each draft whose tax is pending, use **Retry tax** once the provider
   answers. **Finalize** each other draft. Each is then finalized and
   collected as before.
3. Void each written-off invoice. The credit applied to it comes back, and
   the query lists it as credit.
4. Collect payment on each invoice with an amount due, or record a payment
   for money the customer sent you. If you void one instead, bill its
   usage on an invoice you make by hand: voiding drops what it charged.
5. Give back the credit each listed customer has left. Refund credit sold
   on a top-up with a credit note with a `commit_relief` block on that
   top-up ([how](guides/refund-unused-credit.md)). It
   keeps back what the customer's usage not yet billed will draw. Take the
   rest, and credit a credit note or a void gave back, with **Credits →
   Deduct**, and pay the customer for it outside Hardcount. Deduct takes
   promotional credit first: if the query still lists the customer, deduct
   what is left too, and grant the promotional part back after the
   upgrade. Expired credit can't be deducted: the period close that owes it
   draws it. Wait for that close, then collect what it bills.

A period close on v0.12.0 bills tax as before, so it can add rows. Run the
query again just before you upgrade, and upgrade once it returns no row.
After the upgrade, usage the customer had not been billed for is paid from
credit they buy then, with tax.

**If your prices include tax,** lower each usage price by your rate after
the upgrade, counted from now: divide it by 1 plus the rate. At 20%, $1.20
becomes $1.00. On the plan's page, change each price and pick **From now**,
or send `"effective": "from_now"` to `PATCH /v1/plans/{id}/prices/{price_id}`
([how](ai-pricing.md#change-a-price)). Usage before the change keeps the
old price, so change it right after the upgrade. Until you do, $1.20 of
Bob's usage takes $1.20 of credit, which cost him $1.44. That includes his
usage since his last period close: the next close bills it with no tax.

**If the upgrade stopped here,** with `migration 00294 moves tax from usage
invoices to credit purchases`, it changed nothing, and the migrations before
it stay applied. v0.12.0 does not run on this database, and no statement
can stand in for these steps. Restore the backup you took before the
upgrade, start v0.12.0, do the steps above, and upgrade again.

### Migration 00289: the recipe saves provider costs

Applying `ai_models` now also saves your provider costs: the list price of
each model, without the markup. Nothing to do. The upgrade changes no
cost. A cost you saved before counts as yours, unless it is exactly the
list price: applying the recipe or updating a plan from the list records
that one as the list's, so a later list changes it.
Any other cost you saved is left alone, and the preview lists it as
yours. A plan's price at exactly the list's rate counts the same way.

### Migration 00288: one recipe for Anthropic and OpenAI

This describes the release that made the change. In a later one, recipes
[are price lists](#recipes-are-now-price-lists).

The recipes `anthropic_style` and `openai_style` are now one, `ai_models`,
with a block of prices for each provider. When you apply it, you choose
the providers: Anthropic, OpenAI or both. Nothing to do before you
upgrade. The upgrade changes no plan, price or customer.

- **If you applied one of the two,** **Pricing → Recipes** shows "AI
  models token pricing" as installed, with the settings that install was
  given, such as its plan name, currency and markup. A setting it was not
  given took the old recipe's default and shows empty. Applying
  `ai_models` returns that install and creates nothing.
- **If you applied both,** you keep both plans, each with its own prices,
  and each customer stays on their plan. **Pricing → Recipes** shows "AI
  models token pricing" as installed, with the settings of the
  `anthropic_style` install.

Either way, `GET /v1/recipes/instances` lists each install under the key
it was made with. A call to `/v1/recipes/anthropic_style/…` or
`/v1/recipes/openai_style/…` answers `404`. Call
`/v1/recipes/ai_models/…` instead, with `"providers": ["anthropic"]` or
`["openai"]` for the prices the old recipe gave. The upgrade also notes,
for each plan the two recipes made, the rate the recipe wrote for each
price: the rate before the price's first change in the audit log, or its
rate now if it never changed. A price whose first change it cannot read
exactly, such as one that became graduated, gets no rate and will count
as yours. Nothing you see changes.

### Migrations 00285 and 00286: the default plan for new customers

A plan can be the one each new customer starts on
([how](concepts/subscriptions.md#a-plan-from-the-customer-create)). After the
upgrade no plan has that role, so a customer created with no `plan_id`
starts with no plan, as before. Nothing to do before you upgrade.

### Migration 00282: a customer has one plan

A customer now has one active subscription at a time, so one plan, set,
moved and ended by the customer's plan routes
([above](#the-subscription-create-and-cancel-routes-are-removed)). A price
write no longer answers `409` `meter_overlap`, and nothing answers
`already_on_plan`: neither can happen with one plan per customer.

**The upgrade stops while any customer has two or more active
subscriptions.** Which plan they keep is your decision.

**Before you upgrade, run this query,** on v0.12.0 and as the database
owner. It lists each customer with more than one:

```sql
SET app.bypass_rls = 'on';
SELECT s.tenant_id, s.livemode, s.customer_id, c.external_id,
       string_agg(s.code, ', ' ORDER BY s.code) AS active_subscriptions
FROM subscriptions s
JOIN customers c ON c.id = s.customer_id
WHERE s.status = 'active'
GROUP BY s.tenant_id, s.livemode, s.customer_id, c.external_id
HAVING count(*) > 1
ORDER BY s.tenant_id, s.livemode DESC, c.external_id;
```

**You see:** no rows, or one row for each customer with more than one
active subscription. For each one, on v0.12.0, do one of these:

- **Keep one plan:** cancel the other subscriptions. Each cancel bills that
  subscription's usage so far on a final invoice.
- **Keep billing every meter:** make a plan that holds the prices of all
  the customer's plans. Then cancel the customer's subscriptions and put
  them on the new plan. The final invoices bill the usage up to the
  cancels, and the new plan bills it from then on.

When the query shows no rows, stop every copy of v0.12.0 and upgrade.

**There is no statement to fix this by hand.** A subscription canceled in
SQL gets no final invoice, so its usage since its period began is never
billed.

**If the upgrade stopped here,** with `migration 00282 gives each customer
one active subscription, and these customers have more`, it changed
nothing, and the migrations before it stay applied. v0.12.0 does not run on
this database. Restore the backup you took before the upgrade, start
v0.12.0, do one of the steps above for each customer the error names, and
upgrade again.

### Migration 00281: credit notes only record refunds

A credit note no longer lowers what an invoice asks for or adds credit to a
customer's balance, and you can no longer make one that refunds the card of
an invoice that is not a top-up. **Each of those has another way now:**

- **A usage invoice that billed too much:** give the customer the amount as
  credit, with **Grant credit** on the customer's page or
  `POST /v1/credits/grant`. If the invoice is still open, the next billing
  run pays it from that credit.
- **An invoice you made by hand that is wrong and not paid:** void it and
  make a new one.
- **An invoice you made by hand that was paid by card:** refund the payment
  in Stripe. Hardcount records the refund as a credit note on the invoice,
  or flags it for you to link (`POST /v1/credit-notes` with its
  `stripe_refund_id`).
- **Money you paid back for an invoice paid outside Stripe:** record it in
  your own books. A top-up paid that way still refunds its unused credit.
- **A lost dispute on an invoice that is not a top-up:** record the loss in
  your own books. Hardcount leaves the invoice paid.

`POST /v1/credit-notes` makes two kinds of note: a top-up's refund of unused
credit (`commit_relief`) and a refund made in Stripe (`stripe_refund_id`). A
body with neither answers `422`. `POST /v1/credit-notes/{id}/issue`,
`POST /v1/credit-notes/{id}/void` and `POST /v1/invoices/{id}/refund` answer
`404`. The dashboard's credit notes list stays, and the invoice page has no
**Issue credit note**.

Credit notes issued before keep their documents. A card refund of one that
failed can still be retried or marked as returned another way.

**The upgrade stops while any credit note is a draft:** this release cannot
issue or void one, and a draft is your decision to finish.

**Before you upgrade, run this query,** on v0.12.0 and as the database
owner. It lists each draft:

```sql
SET app.bypass_rls = 'on';
SELECT cn.tenant_id, cn.livemode, cn.credit_note_number, i.invoice_number,
       cn.total_cents, cn.currency, cn.stripe_refund_id, cn.refund_status
FROM credit_notes cn
LEFT JOIN invoices i ON i.id = cn.invoice_id
WHERE cn.status = 'draft'
ORDER BY cn.tenant_id, cn.livemode DESC, cn.credit_note_number;
```

**You see:** no rows, or one row for each draft. For each one, open it on
v0.12.0 under **Credit notes** and issue it or void it. A draft with a
`stripe_refund_id`, or a `refund_status` of `succeeded`, already refunded the
card: issue it, which sends no second refund. Void refuses it. When the query
shows no rows, upgrade.

**There is no statement to fix a draft by hand.** A status changed in SQL
skips what issuing or voiding does: the credit or lower amount due a draft
gives, its tax reversal, and the refund limit that a draft with a refund
already made still counts.

**If the upgrade stopped here,** with `migration 00281 ends draft credit
notes, and these are drafts`, it changed nothing, and the migrations before
it stay applied. v0.12.0 does not run on this database. Restore the backup
you took before the upgrade, start v0.12.0, issue or void each draft the
error names, and upgrade again.

### Migration 00280: invoices are no longer written off

Hardcount no longer marks an invoice uncollectible. **To stop collecting an
invoice, void it; for a customer who paid another way, record the
payment.** `POST /v1/invoices/{id}/mark-uncollectible` answers `404`, the
invoice's page has no **Mark uncollectible**, and
`invoice.marked_uncollectible` is no longer sent. If your own code calls the
route, call `POST /v1/invoices/{id}/void` instead.

Invoices written off before keep their `uncollectible` status and date. You
can still void one or record a payment on it, and a card payment Stripe
takes for one still pays it.

**A card charge with no answer from Stripe** (payment status `unknown`) can
now be voided or paid another way once the charge's 5-minute hold on the
invoice ends; it could only be written off before. If Stripe took the
payment after all, it is flagged for you to refund:
`payment.received_on_voided_invoice` after a void,
`payment.duplicate_charge` after a recorded payment.

**The upgrade also** removes `invoice.marked_uncollectible` from each
webhook endpoint's events, and switches off an endpoint left with none.
`invoice.*` and `*` stay. To list the endpoints it changes, run on v0.12.0,
as the database owner:

```sql
SET app.bypass_rls = 'on';
SELECT tenant_id, livemode, id, url, events
FROM webhook_endpoints
WHERE events ? 'invoice.marked_uncollectible'
ORDER BY tenant_id, livemode, id;
```

After a recorded payment, the reconciler keeps reading that charge until
Stripe answers. It does so for an invoice paid outside Stripe before the
upgrade too, if its charge attempt is still open (`pending` or `unknown`):
within a few runs, a charge that succeeded is flagged as
`payment.duplicate_charge`, a charge that never finished is canceled, and a
PaymentIntent Stripe cannot show logs a `reconciler error` line on each
run. To list those invoices, run on v0.12.0, as the database owner:

```sql
SET app.bypass_rls = 'on';
SELECT i.tenant_id, i.livemode, i.id, i.paid_at, a.stripe_payment_intent_id, a.outcome
FROM invoices i
JOIN invoice_charge_attempts a ON a.tenant_id = i.tenant_id AND a.invoice_id = i.id
WHERE i.status = 'paid' AND i.paid_out_of_band
  AND a.outcome IN ('pending', 'unknown') AND a.stripe_payment_intent_id <> ''
ORDER BY i.tenant_id, i.livemode, i.id;
```

### Migration 00279: usage invoices are paid from credit only

**No card is charged for an invoice a subscription's billing makes.** The
customer's prepaid credit pays it: each billing run applies their credit to
it, and what credit does not cover is taken from their next credit purchase.
Until then the invoice stays open, and its page has no **Pay** button.
Credit is the only thing that pays it: to take money the customer sent for
it, sell them a top-up whose credit is the amount due, priced so its total
with tax is what they sent, and record the payment on the top-up. Its
credit pays the invoice. Or void it. Invoices you make
by hand, and top-ups, are charged to a card as before. A Stripe payment page
a customer opened on v0.12.0 closes an hour after it opened; a payment made
on it before then pays the invoice, once.

**The upgrade puts each open usage invoice back in line for credit:** one a
bank declined, and one taken out of collection. The first billing run after
the upgrade, within the hour, applies the customer's credit to it:

- Acme has a declined invoice for $40.00 and $100.00 of credit. After the
  run, the invoice is paid and Acme has $60.00 of credit. Acme's live
  balance shows $60.00 from the upgrade on.
- Bolt has a declined invoice for $40.00 and $10.00 of credit. After the
  run, Bolt has $0.00 and the invoice has $30.00 due. Bolt's next purchase
  of $50.00 of credit pays it, and leaves Bolt $20.00.

No customer's access changes on the day: on v0.12.0 no customer has **Stop
when credit runs out** on (migration 00264 adds it, off for every customer
there is). Once you switch it on for Bolt, the gate counts the $30.00
against Bolt's credit, and refuses Bolt until a purchase leaves more than
$30.00.

That first run also emails the invoice once to the customer of each one
that credit does not pay in full and that was never emailed, saying their
next credit purchase pays it. An invoice credit pays in full is marked paid, with no email.

**Before you upgrade, run this query,** on v0.12.0 and as the database
owner. It lists each invoice the upgrade puts back in line, with its
customer's credit today in the invoice's currency. An empty
`invoice_emailed_at` means the customer is emailed if credit does not pay
it all:

```sql
SET app.bypass_rls = 'on';
SELECT i.tenant_id, i.livemode, c.external_id AS customer, i.invoice_number,
       i.amount_due_cents, i.currency, i.payment_status, i.invoice_emailed_at,
       (SELECT COALESCE(sum(l.amount_cents), 0) FROM customer_credit_ledger l
         WHERE l.tenant_id = i.tenant_id AND l.customer_id = i.customer_id
           AND l.currency = i.currency) AS credit_cents
FROM invoices i
JOIN customers c ON c.id = i.customer_id
WHERE i.status = 'finalized'
  AND COALESCE(i.billing_reason, '') NOT IN ('', 'manual', 'topup')
  AND (i.payment_status = 'failed' OR (i.payment_status = 'pending' AND NOT i.auto_charge_pending))
ORDER BY i.tenant_id, i.livemode DESC, c.external_id, i.invoice_number;
```

For an invoice you do not want paid from credit, void it or record its
payment on v0.12.0 before you upgrade.

**Check too that no card payment on a usage invoice waits for Stripe's
answer,** on v0.12.0. The upgrade stops while one does: after it, a decline
would leave the invoice failed, where no credit pays it.

```sql
SET app.bypass_rls = 'on';
SELECT count(*) FROM invoices
WHERE status = 'finalized'
  AND COALESCE(billing_reason, '') NOT IN ('', 'manual', 'topup')
  AND payment_status IN ('processing', 'unknown');
```

**You see:** a `count` column with one number. Above 0, leave v0.12.0
running and count again later: a card payment is answered within about an
hour, and a bank debit can take days. At 0, upgrade. If Stripe cannot be
asked at all, because the key was revoked or the PaymentIntent is gone from
the account, the count does not fall: on v0.12.0, **Mark uncollectible** on
that invoice. After the upgrade you can void it or record a payment on it.

**If the upgrade stopped here,** with `migration 00279 stops charging cards
for usage invoices, and these wait for a card payment's answer`, it changed
nothing, and the migrations before it stay applied. v0.12.0 does not run on
this database, and no statement can stand in for Stripe's answer. Restore
the backup you took before the upgrade, start v0.12.0, and upgrade again
once the count is 0.

### Migration 00278: automatic payment retries are removed

Hardcount no longer retries a declined payment on a schedule, sends payment
reminders, or cancels the subscription or marks the invoice uncollectible
when retries run out. **A declined invoice stays unpaid until you act:**
**Collect payment** on the invoice's page charges the card again, **Record
payment** records money received another way, and **Void invoice** cancels
it. Home shows a line for the open invoices with a failed payment, which
opens the list. The customer still gets one payment-failed email for each declined
charge, with a **Pay invoice** button when `HOSTED_INVOICE_BASE_URL` is set.
This is for an invoice you made by hand: a declined usage invoice is paid
from the customer's credit after this upgrade
([Migration 00279](#migration-00279-usage-invoices-are-paid-from-credit-only)).

**Before you upgrade, list the invoices still being retried,** on v0.12.0
and as the database owner. After the upgrade nothing charges them again on
its own:

```sql
SET app.bypass_rls = 'on';
SELECT r.tenant_id, r.livemode, i.invoice_number, r.invoice_id,
       r.attempt_count, r.next_action_at
FROM invoice_dunning_runs r
JOIN invoices i ON i.id = r.invoice_id
WHERE r.state = 'active'
ORDER BY r.tenant_id, r.livemode, r.next_action_at;
```

If your retry policy canceled the subscription or marked the invoice
uncollectible at the end, do it by hand once you stop collecting one of
these: **End plan** on the customer's page, **Void invoice** on the
invoice's page (invoices are no longer written off:
[Migration 00280](#migration-00280-invoices-are-no-longer-written-off)).

**The upgrade also:**

- marks a payment reminder or final notice still queued as failed. Sent ones
  keep their activity lines, and the charges the retries made stay in each
  invoice's history;
- removes `dunning.started`, `dunning.escalated`, `dunning.resolved` and
  `dunning.*` from each webhook endpoint's events, and switches off an
  endpoint left with none. To list the endpoints it changes, run on v0.12.0:

  ```sql
  SET app.bypass_rls = 'on';
  SELECT tenant_id, livemode, id, url, events
  FROM webhook_endpoints
  WHERE events ?| ARRAY['dunning.started', 'dunning.escalated', 'dunning.resolved', 'dunning.*']
  ORDER BY tenant_id, livemode, id;
  ```

- drops the retry policies, the runs and their events
  (`dunning_policies`, `invoice_dunning_runs`, `invoice_dunning_events`) and
  the `dunning` job's row in `leader_leases`. The `/v1/dunning` routes are
  gone and answer `404`; the API changes are listed in the
  [changelog](../CHANGELOG.md).

**After the upgrade,** remove any alert or dashboard panel on
`hardcount_dunning_active_runs` or `hardcount_dunning_runs_processed_total`:
both metrics are gone.

### Migration 00277: graduated and package prices are removed

Every price bills its usage at one rate per unit, `unit_amount_cents`. For
a lower rate at volume, put the customer on a plan of their own. For an
allowance, such as the first million tokens free, grant credit each period.

**Before you upgrade, run this query,** on v0.12.0 and as the database owner.
It lists each graduated or package price version that can still price
usage, with its plan and meter. That is a price's latest version, on any
plan, since a plan no one is on can be subscribed to; or a version that ends
after the start of an active subscription's period not billed yet, on the
subscription's plan or on an earlier plan with time not billed yet.

```sql
SET app.bypass_rls = 'on';
WITH billed AS (
  SELECT plan_id, current_billing_period_start AS at FROM subscriptions WHERE status = 'active'
  UNION
  SELECT b.plan_id, s.current_billing_period_start
  FROM billing_intervals b JOIN subscriptions s ON s.id = b.subscription_id
  WHERE s.status = 'active' AND (b.ends_at IS NULL OR b.ends_at > s.current_billing_period_start)
), versions AS (
  SELECT v.*, lead(v.valid_from) OVER (PARTITION BY v.price_id ORDER BY v.valid_from) AS ends_at
  FROM plan_price_versions v
)
SELECT v.tenant_id, CASE WHEN v.livemode THEN 'live' ELSE 'test' END AS mode,
       v.id AS version_id, v.price_id, p.code AS plan, m.event_name AS meter, pp.dimension_match,
       v.mode AS price_mode, v.valid_from, v.ends_at
FROM versions v
JOIN plan_prices pp ON pp.id = v.price_id
JOIN plans p ON p.id = pp.plan_id
JOIN meters m ON m.id = pp.meter_id
WHERE v.mode IN ('graduated', 'package')
  AND (v.ends_at IS NULL OR EXISTS (SELECT 1 FROM billed WHERE billed.plan_id = p.id AND billed.at < v.ends_at))
ORDER BY v.tenant_id, v.livemode DESC, p.code, v.price_id, v.valid_from;
```

On v0.11.0, a subscription's plans are on its items, so run this instead:

```sql
SET app.bypass_rls = 'on';
WITH billed AS (
  SELECT i.plan_id, s.current_billing_period_start AS at
  FROM subscription_items i JOIN subscriptions s ON s.id = i.subscription_id
  WHERE s.status = 'active' AND i.deleted_at IS NULL
  UNION
  SELECT b.plan_id, s.current_billing_period_start
  FROM billing_intervals b JOIN subscriptions s ON s.id = b.subscription_id
  WHERE s.status = 'active' AND (b.ends_at IS NULL OR b.ends_at > s.current_billing_period_start)
), versions AS (
  SELECT v.*, lead(v.valid_from) OVER (PARTITION BY v.price_id ORDER BY v.valid_from) AS ends_at
  FROM plan_price_versions v
)
SELECT v.tenant_id, CASE WHEN v.livemode THEN 'live' ELSE 'test' END AS mode,
       v.id AS version_id, v.price_id, p.code AS plan, m.event_name AS meter, pp.dimension_match,
       v.mode AS price_mode, v.valid_from, v.ends_at
FROM versions v
JOIN plan_prices pp ON pp.id = v.price_id
JOIN plans p ON p.id = pp.plan_id
JOIN meters m ON m.id = pp.meter_id
WHERE v.mode IN ('graduated', 'package')
  AND (v.ends_at IS NULL OR EXISTS (SELECT 1 FROM billed WHERE billed.plan_id = p.id AND billed.at < v.ends_at))
ORDER BY v.tenant_id, v.livemode DESC, p.code, v.price_id, v.valid_from;
```

- **No row:** there is nothing to do. The upgrade deletes the graduated and
  package versions left: earlier versions of a price, which no period not
  billed yet reads.
- **A row:** the migration stops and names the price and the version. After
  the upgrade, that usage would lose its price: it would bill at an earlier
  version's rate, at another price of the plan, or not at all. Do one of
  these first, on v0.12.0:
  - **Bill a rate per unit from the next period:** a row with no `ends_at`
    is a price's latest version. Change the price to `per_unit` with
    `PATCH /v1/plans/{id}/prices/{price_id}`, or remove it. On a plan no one
    has used, the change applies at once and the row goes. On a used plan,
    the period in progress keeps the old price, and the row then has an
    `ends_at`, the time of the change. A row with an `ends_at` needs no
    change: the version prices only the time before it, and on a removed
    price the API refuses one. Upgrade once every period that starts before
    its `ends_at` has ended and is billed. The query lists the version until
    then.
  - **Bill the period in progress at a rate per unit too:** run the
    statement below for each `version_id` the query lists, with the rate in
    cents. It works on v0.12.0 too. The period in progress, and an ended
    period not billed yet, then bill at that rate.

**If the upgrade already stopped here,** the database is at migration 00276,
and v0.12.0 does not run on it: 00266 dropped `meters.aggregation`, 00269
the keys' salt, 00270 the scheduled plan changes, 00271 the base fees, 00272
a plan's billing interval, 00273 `tax_on_failure`, 00274 the card-update
links, 00275 bounce tracking and 00276 customer price overrides
([why](#if-the-upgrade-stops-with-a-refusal)). To let it go on, run this as
the database owner for each version the error names, with a rate in cents,
then start this release again. What the version prices and is not billed
yet, the period in progress included, then bills at that rate:

```sql
SET app.bypass_rls = 'on';
UPDATE plan_price_versions
SET mode = 'per_unit', unit_amount_cents = <rate>, tiers = NULL, package_size = NULL, package_amount_cents = NULL
WHERE id = '<version_id>';
```

To keep the old prices for the period in progress, restore the backup taken
before the upgrade instead, do the steps above on v0.12.0, and upgrade
again.

Code that calls the API stops sending `mode`, `tiers`, `package_size` and
`package_amount_cents`, and sends `unit_amount_cents` on every price.

### Migration 00276: customer price overrides are removed

A customer pays its plan's prices. To charge one customer less, put them on
a plan of their own, or grant them credit.

**Before you upgrade, run this query,** on v0.12.0 and as the database owner.
It lists each customer price override that can still price usage not billed
yet, with each active subscription it prices. That is an override with no
end, or one that ends after its own start and after the start of the
subscription's period not billed yet, whose price is on the subscription's
plan or on an earlier plan with time not billed yet.

```sql
SET app.bypass_rls = 'on';
SELECT DISTINCT o.tenant_id, CASE WHEN o.livemode THEN 'live' ELSE 'test' END AS mode,
       o.id AS override_id, c.external_id AS customer, p.code AS plan,
       s.id AS subscription_id, s.code, s.current_billing_period_start, o.deactivated_at
FROM customer_price_overrides o
JOIN customers c ON c.id = o.customer_id
JOIN plan_prices pp ON pp.id = o.price_id
JOIN plans p ON p.id = pp.plan_id
JOIN subscriptions s ON s.customer_id = o.customer_id AND s.status = 'active'
WHERE (o.deactivated_at IS NULL OR o.deactivated_at > greatest(o.created_at, s.current_billing_period_start))
  AND (p.id = s.plan_id OR p.id IN (
    SELECT b.plan_id FROM billing_intervals b
    WHERE b.subscription_id = s.id AND (b.ends_at IS NULL OR b.ends_at > s.current_billing_period_start)))
ORDER BY o.tenant_id, mode, customer, override_id, s.code;
```

On v0.11.0, a subscription's plans are on its items, so run this instead:

```sql
SET app.bypass_rls = 'on';
SELECT DISTINCT o.tenant_id, CASE WHEN o.livemode THEN 'live' ELSE 'test' END AS mode,
       o.id AS override_id, c.external_id AS customer, p.code AS plan,
       s.id AS subscription_id, s.code, s.current_billing_period_start, o.deactivated_at
FROM customer_price_overrides o
JOIN customers c ON c.id = o.customer_id
JOIN plan_prices pp ON pp.id = o.price_id
JOIN plans p ON p.id = pp.plan_id
JOIN subscriptions s ON s.customer_id = o.customer_id AND s.status = 'active'
WHERE (o.deactivated_at IS NULL OR o.deactivated_at > greatest(o.created_at, s.current_billing_period_start))
  AND p.id IN (
    SELECT i.plan_id FROM subscription_items i WHERE i.subscription_id = s.id AND i.deleted_at IS NULL
    UNION
    SELECT b.plan_id FROM billing_intervals b
    WHERE b.subscription_id = s.id AND (b.ends_at IS NULL OR b.ends_at > s.current_billing_period_start))
ORDER BY o.tenant_id, mode, customer, override_id, s.code;
```

- **No row:** there is nothing to do. The upgrade deletes the overrides
  left: they price no usage not billed yet. A customer whose override is
  deleted that way pays the plan's prices if they subscribe to its plan
  again. Customer usage and the cost dashboard over an earlier window are
  estimates, and after the upgrade they price it without overrides.
- **A row:** the migration stops and names the override and the
  subscription. After the upgrade, that usage would bill at the plan's
  price, the period in progress included, and `GET /v1/gate` would count it
  at that price. Do one of these first, on v0.12.0:
  - **Keep the rate to the end of the period in progress:** end the
    override now, with `DELETE /v1/price-overrides/{id}` or **End override**
    in the customer's **Price overrides** card. The period in progress still
    bills the rate. Upgrade once that period has ended and is billed: the
    query lists the override until then. An override whose
    `deactivated_at` is in the future was ended by the removal of its
    price, and the route and the card no longer show it. It stops at that
    time on its own: wait the same way, or delete it as below.
  - **Keep a lower price after the upgrade:** end the override as above,
    and after the upgrade give the customer a plan of their own, or grant
    them credit for the difference each period with
    `POST /v1/credits/grant`. To move them without waiting, create a plan
    with the customer's prices, cancel the subscription now, which bills its
    usage so far at the override's rate, and create a subscription for the
    customer on the new plan. The query then no longer lists the override.
  - **Charge the plan's price for the period in progress too:** delete the
    override, once for each `override_id` the query lists. The period in
    progress, and an ended period not billed yet, then bill at the plan's
    price.

    ```sql
    SET app.bypass_rls = 'on';
    DELETE FROM customer_price_overrides WHERE id = '<override_id>';
    ```

  On v0.11.0, a plan on a subscription's second item becomes a subscription
  of its own when you upgrade (migration 00260). The refusal names it by its
  new code, the old code with `-2` added, and a new ID.

**If the upgrade already stopped here,** the database is at migration 00275,
and v0.12.0 does not run on it: 00266 dropped `meters.aggregation`, 00269
the keys' salt, 00270 the scheduled plan changes, 00271 the base fees, 00272
a plan's billing interval, 00273 `tax_on_failure`, 00274 the card-update
links and 00275 bounce tracking
([why](#if-the-upgrade-stops-with-a-refusal)). To let it go on, run this as
the database owner, then start this release again. It deletes every
override. Each customer named pays the plan's prices from then on: for the
period in progress, and for an ended period not billed yet. The gate counts
their usage at those prices.

```sql
SET app.bypass_rls = 'on';
DELETE FROM customer_price_overrides;
```

To keep a rate to the end of the period in progress, restore the backup
taken before the upgrade instead, do the steps above on v0.12.0, and
upgrade again.

The release with migration `00276_drop_customer_price_overrides` removes
customer price overrides and the `/v1/price-overrides` routes.

### Migration 00275: bounce tracking is removed

Hardcount no longer records that a customer's address bounced or marked an
email as spam, and **emails those addresses again**. Turn on your email
provider's suppression list (a do-not-send list) so it stops sending to them
([Email setup](ops/email-setup.md#bounces-and-spam-complaints)). An address
the SMTP server rejects while Hardcount is connected still ends that email
failed at once.

**Before you upgrade, list the customers marked,** on v0.12.0 and as the
database owner, if you want to fix or remove their addresses first:

```sql
SET app.bypass_rls = 'on';
SELECT tenant_id, livemode, id, external_id, email_status,
       email_last_bounced_at, email_bounce_reason
FROM customers
WHERE email_status IN ('bounced', 'complained')
ORDER BY tenant_id, livemode, external_id;
```

**The upgrade also:**

- removes `customer.email_bounced`, `customer.email_complained` and
  `customer.*` from each webhook endpoint's events, and switches off an
  endpoint left with none. To list the endpoints it changes, run on v0.12.0:

  ```sql
  SET app.bypass_rls = 'on';
  SELECT tenant_id, livemode, id, url, events
  FROM webhook_endpoints
  WHERE events ?| ARRAY['customer.email_bounced', 'customer.email_complained', 'customer.*']
  ORDER BY tenant_id, livemode, id;
  ```

- drops `customers.email_status`, `email_last_bounced_at`,
  `email_bounce_reason` and `email_bidx`, and `email_outbox.delivery_state`.
  The customer API and its CSV export no longer return the email status, and
  a sent email no longer says delivered, bounced or marked as spam: it says
  sent.

**After the upgrade:**

1. In Postmark, delete the webhook that points at `/v1/webhooks/postmark`:
   that route is gone and answers `404`.
2. Remove `POSTMARK_WEBHOOK_USER`, `POSTMARK_WEBHOOK_PASS` and
   `HARDCOUNT_EMAIL_BIDX_KEY` from your `.env`: nothing reads them.

### Migration 00274: the card-update link is removed

Hardcount no longer emails a customer with no card a link to add one. It
emails them the invoice, once, as it already did without Stripe. With Stripe
connected and `HOSTED_INVOICE_BASE_URL` set, the email of an invoice you
make has a **View & pay invoice** button that opens the hosted invoice
page, where paying saves their card. A usage invoice's email links its
page with no Pay button: credit pays it. Without `HOSTED_INVOICE_BASE_URL` the email has no payment link. To
send a link that only adds a card, use **Add payment method** on the
customer's page.

**Links already sent stop working.** A link lasted 24 hours, so only those
sent in the last day are affected; the customer lands on the dashboard's
sign-in page. To list them, run this query on v0.12.0 as the database owner,
then send each customer a link from their page after the upgrade:

```sql
SET app.bypass_rls = 'on';
SELECT tenant_id, livemode, customer_id, invoice_id, expires_at
FROM payment_update_tokens
WHERE used_at IS NULL AND expires_at > now()
ORDER BY tenant_id, livemode, expires_at;
```

**The upgrade also:**

- marks a card-update email still queued as failed, without its link. Sent
  ones keep their activity lines;
- records an invoice whose card-update email went out as emailed, so its
  customer is not emailed the invoice too;
- drops the tokens and `invoices.no_pm_notified_at`.

**After the upgrade,** remove `PAYMENT_UPDATE_URL` and
`PAYMENT_UPDATE_RETURN_URL` from your `.env`: nothing reads them. If
`HOSTED_INVOICE_BASE_URL` is not set, set it to your hosted invoice page's
address ([Email setup](ops/email-setup.md#what-breaks-when-a-setting-is-missing)),
so the email of an invoice you make can be paid online.

### Migration 00272: yearly plans and anniversary billing are removed

**Before you upgrade, run this query,** on v0.12.0 and as the database owner.
It lists each active subscription on a yearly plan.

```sql
SET app.bypass_rls = 'on';
SELECT s.tenant_id, CASE WHEN s.livemode THEN 'live' ELSE 'test' END AS mode,
       s.id AS subscription_id, s.code, p.code AS plan, s.current_billing_period_end
FROM subscriptions s JOIN plans p ON p.id = s.plan_id
WHERE s.status = 'active' AND p.billing_interval = 'yearly'
ORDER BY s.tenant_id, mode, s.code;
```

On v0.11.0, a subscription's plans are on its items, so run this instead:

```sql
SET app.bypass_rls = 'on';
SELECT s.tenant_id, CASE WHEN s.livemode THEN 'live' ELSE 'test' END AS mode,
       s.id AS subscription_id, s.code, p.code AS plan, s.current_billing_period_end
FROM subscriptions s
JOIN subscription_items i ON i.subscription_id = s.id AND i.deleted_at IS NULL
JOIN plans p ON p.id = i.plan_id
WHERE s.status = 'active' AND p.billing_interval = 'yearly'
ORDER BY s.tenant_id, mode, s.code;
```

- **No row:** there is nothing to do.
- **A row:** the migration stops and names the subscription. After the
  upgrade, its year in progress would still be billed at its end, but each
  period after it would be a calendar month: a monthly invoice where the
  customer agreed to a yearly one, with prices sized for a year applied to
  each month. Do one of these first, on v0.12.0:
  - **Bill the year so far now:** cancel the subscription, which bills its
    usage so far, and create a subscription for the customer on a monthly
    plan.
  - **Bill the year at its end, then monthly:** run the statement below.
    Each subscription on a yearly plan keeps its year, and is billed for it
    at its end. The period after it runs from the year's end to the next
    1st, and each one after that is a calendar month. A price applies to
    each month then, so change the plan's prices first if they are sized
    for a year: a change applies from each subscriber's next period.

  If [00271](#migration-00271-base-fees-and-scheduled-cancels-are-removed)
  also lists the subscription, do its steps first, and make the plan you
  move the customer to monthly.

  On v0.11.0, a yearly plan on a subscription's second item becomes a
  subscription of its own when you upgrade (migration 00260). The refusal
  names it by its new code, the old code with `-2` added, and a new ID.

**Anniversary billing goes without a refusal.** A subscription billed on
the day it started keeps its period in progress. Its close opens a short
period to the next 1st, and each period after that is a calendar month. The
short period has no fee, since migration 00271, but it is a period of its
own, with its own invoice. A yearly plan with no active subscription
becomes a monthly plan: check its prices before a customer goes on it.

**If the upgrade already stopped here,** the database is at migration 00271,
and v0.12.0 does not run on it: 00266 dropped `meters.aggregation`, 00269
the keys' salt, 00270 the scheduled plan changes and 00271 the base fees
([why](#if-the-upgrade-stops-with-a-refusal)). To let it go on, run this as
the database owner, then start this release again. It makes every yearly
plan monthly. A subscription on one keeps its year, and is billed for it at
its end, as before. The period after it runs to the next 1st, each one
after that is a calendar month, and the plan's prices apply to each: change
them before the year ends if they are sized for a year.

```sql
SET app.bypass_rls = 'on';
UPDATE plans SET billing_interval = 'monthly' WHERE billing_interval = 'yearly';
```

To bill the year so far now instead, move the customer to a monthly plan
after the upgrade (`POST /v1/customers/{id}/plan`), which bills the old
plan's usage so far.

The release with migration `00272_drop_yearly_and_anniversary_billing`
removes yearly plans and anniversary billing: every period ends at 00:00 on
the 1st of a month, in the account's billing time zone.

### Migration 00271: base fees and scheduled cancels are removed

**Before you upgrade, run this query,** on v0.12.0 and as the database owner.
It lists each active subscription that is on a plan with a base fee or
billed in advance, that has time not billed yet on an earlier plan with a
base fee, or that has a cancel scheduled for its period's end. A row
names the subscription's plan (`current_plan` true) or the earlier plan.

```sql
SET app.bypass_rls = 'on';
SELECT s.tenant_id, CASE WHEN s.livemode THEN 'live' ELSE 'test' END AS mode,
       s.id AS subscription_id, s.code, p.code AS plan, p.id = s.plan_id AS current_plan,
       p.base_amount_cents, p.currency, p.base_bill_timing,
       s.cancel_at_period_end, s.current_billing_period_end
FROM subscriptions s
JOIN plans p ON p.id = s.plan_id OR p.id IN (
  SELECT b.plan_id FROM billing_intervals b
  WHERE b.subscription_id = s.id AND (b.ends_at IS NULL OR b.ends_at > s.current_billing_period_start))
WHERE s.status = 'active'
  AND (p.base_amount_cents <> 0
       OR (p.id = s.plan_id AND (p.base_bill_timing = 'in_advance' OR s.cancel_at_period_end)))
ORDER BY s.tenant_id, mode, s.code, current_plan DESC, plan;
```

On v0.11.0, a subscription's plans are on its items, so run this instead:

```sql
SET app.bypass_rls = 'on';
SELECT s.tenant_id, CASE WHEN s.livemode THEN 'live' ELSE 'test' END AS mode,
       s.id AS subscription_id, s.code, p.code AS plan, p.base_amount_cents, p.currency,
       p.base_bill_timing, s.cancel_at_period_end, s.current_billing_period_end
FROM subscriptions s
LEFT JOIN plans p ON p.id IN (
  SELECT i.plan_id FROM subscription_items i WHERE i.subscription_id = s.id AND i.deleted_at IS NULL
  UNION
  SELECT b.plan_id FROM billing_intervals b
  WHERE b.subscription_id = s.id AND (b.ends_at IS NULL OR b.ends_at > s.current_billing_period_start))
WHERE s.status = 'active'
  AND (p.base_amount_cents <> 0 OR p.base_bill_timing = 'in_advance' OR s.cancel_at_period_end)
ORDER BY s.tenant_id, mode, s.code;
```

- **No row:** there is nothing to do.
- **A plan with a base fee, or billed in advance (`current_plan` true):**
  the migration stops and names the subscription. After the upgrade, the fee would not be billed. A
  plan billed in advance has also invoiced its period in progress already,
  under that period's dates, so that period's close would fail on every
  try. A used plan's fee cannot change, so do this first, on v0.12.0:
  1. Create a plan with the same prices and no base fee.
  2. Cancel the subscription now. That bills its usage so far, and a fee
     billed in arrears for the days so far; a fee billed in advance is kept.
     To bill a whole period's fee in arrears first, cancel right after that
     period's invoice is made.
  3. Create a subscription for the customer on the new plan.
- **An earlier plan with a base fee (`current_plan` false):** part of the
  time not billed yet was on that plan. A plan change an earlier release
  made in a period still open leaves this, and so does a scheduled change
  that applied before the ended period was billed. The migration stops and
  names the subscription: after the upgrade, that fee would not be billed.
  On v0.12.0:
  - **If its period has ended** (`current_billing_period_end` is past),
    retry billing for the subscription, with
    `POST /v1/subscriptions/{id}/retry-billing` or **Retry billing** on its
    page, so the ended period is billed. Then run the query again. If
    billing keeps failing, see
    [Billing is failing](ops/runbook/billing-failing.md).
  - **If its period is in progress,** cancel the subscription now, which
    bills that fee for the days so far, and create a subscription for the
    customer on a plan with no fee. Or upgrade once the period has ended
    and is billed.
- **A cancel scheduled for the period's end:** the migration stops and
  names the subscription. After the upgrade, the cancel would never take
  effect, and the customer would go on being billed. Do one of these first,
  on v0.12.0:
  - **End it now:** cancel the subscription now, which bills its usage so
    far.
  - **Keep it:** undo the cancel, with
    `DELETE /v1/subscriptions/{id}/scheduled-cancel` or **Undo** on the
    subscription's page.
  - **End it at the period's end:** upgrade once the period has ended and
    the cancel has taken effect.

**The `subscription.cancel_scheduled` and `subscription.cancel_cleared`
events are gone:** the upgrade takes them off each webhook endpoint's list,
and an endpoint that listed only those is turned off, not deleted (its URL
and secret stay). Before you stop v0.12.0, let the events already queued go
out: wait until this query, as the database owner, returns 0.

```sql
SET app.bypass_rls = 'on';
SELECT count(*) FROM webhook_outbox WHERE event_type IN ('subscription.cancel_scheduled', 'subscription.cancel_cleared') AND status = 'pending';
```

**If the upgrade already stopped here,** the database is at migration 00270,
and v0.12.0 does not run on it: 00266 dropped `meters.aggregation`, 00269
the keys' salt and 00270 the scheduled plan changes
([why](#if-the-upgrade-stops-with-a-refusal)). To let it go on, run this as
the database owner, then start this release again. It takes the fee off
every plan and drops every scheduled cancel:

- No base fee is billed again: not for the period in progress, and not for
  an ended period not billed yet. A fee billed in advance for the period in
  progress stays billed, and its invoice is not changed.
- A subscription on a plan billed in advance has usually invoiced its
  period in progress already, under that period's dates. If the period has
  usage, its close fails on those dates on every try. Once the period has
  ended, the plan cannot be ended or moved either: either bills the ended
  period first. So move the customer to a plan with no fee after the
  upgrade, before its period ends, which bills its usage so far. If its period has already ended, do not
  run the statement: restore the backup, as the end of this section says.
- A subscription that was to cancel at its period's end stays active and
  goes on billing its usage. End the customer's plan after the upgrade when
  it should end (`DELETE /v1/customers/{id}/plan`): the end takes effect at
  once and bills its usage so far.

```sql
SET app.bypass_rls = 'on';
UPDATE plans SET base_amount_cents = 0, base_bill_timing = 'in_arrears' WHERE base_amount_cents <> 0 OR base_bill_timing = 'in_advance';
UPDATE subscriptions SET cancel_at_period_end = false WHERE cancel_at_period_end;
```

To bill the fees, to end those subscriptions at their period's end, or
when the period of a subscription billed in advance has already ended,
restore the backup taken before the upgrade instead, do the steps above on
v0.12.0, and upgrade again.

The release with migration `00271_drop_base_fees_and_scheduled_cancels`
removes a plan's base fee and the cancel scheduled for a period's end: a
plan bills only its usage prices, at the end of each period, and a cancel
takes effect at once.

### Migration 00270: scheduled plan changes are removed

**The `subscription.pending_change.scheduled`, `.applied` and `.canceled`
events are gone:** the upgrade takes them (and a `subscription.pending_change.*`
entry) off each webhook endpoint's list, and an endpoint that listed only those
is turned off, not deleted (its URL and secret stay). Before you stop v0.12.0,
let the events already queued go out: wait until this query, as the database
owner, returns 0.

```sql
SET app.bypass_rls = 'on';
SELECT count(*) FROM webhook_outbox WHERE event_type LIKE 'subscription.pending_change.%' AND status = 'pending';
```

**Before you upgrade, run this query,** on v0.12.0 and as the database owner.
It lists the subscriptions with a plan change scheduled.

```sql
SET app.bypass_rls = 'on';
SELECT tenant_id, CASE WHEN livemode THEN 'live' ELSE 'test' END AS mode,
       id AS subscription_id, code, plan_id, pending_plan_id, pending_plan_effective_at
FROM subscriptions
WHERE pending_plan_id IS NOT NULL
ORDER BY tenant_id, mode, code;
```

On v0.11.0, where a change is kept on the subscription's item, query
`subscription_items` instead: `SELECT s.tenant_id, s.id, s.code,
i.pending_plan_id, i.pending_plan_effective_at FROM subscription_items i JOIN
subscriptions s ON s.id = i.subscription_id WHERE i.pending_plan_id IS NOT
NULL AND s.status = 'active';`, after `SET app.bypass_rls = 'on';`.

- **No row:** there is nothing to do.
- **A row:** the migration would stop and name it. Dropped, the change would
  never apply, and the customer would go on being billed on the old plan. Do
  one of these first, on v0.12.0:
  - **Keep the current plan:** cancel the change, with
    `DELETE /v1/subscriptions/{id}/scheduled-plan-change` or **Cancel change**
    on the subscription's page.
  - **Move now:** cancel the subscription now, which bills its usage so far,
    and create a new subscription on the new plan.
  - **Move at the period's end:** upgrade after the period's invoice is made:
    the change has then applied.

**If the upgrade already stopped here,** the database is at migration 00269,
and v0.12.0 does not run on it: 00266 dropped `meters.aggregation` and 00269
the keys' salt ([why](#if-the-upgrade-stops-with-a-refusal)). To keep each
named customer on the current plan, run this as the database owner, then start
this release again. It drops every scheduled plan change: the customer stays
on the current plan, and nothing is billed or credited.

```sql
SET app.bypass_rls = 'on';
UPDATE subscriptions SET pending_plan_id = NULL, pending_plan_effective_at = NULL WHERE pending_plan_id IS NOT NULL;
```

To move a customer instead, restore the backup taken before the upgrade, do
**Move now** or **Move at the period's end** on v0.12.0, and upgrade again.

The release with migration `00270_drop_scheduled_plan_changes` removes
scheduled plan changes: a subscription keeps its plan. To move a customer to
another plan, use `POST /v1/customers/{id}/plan`.

### Migration 00266: a meter sums its events

**Before you upgrade, run the query below,** on v0.12.0 and as the database
owner. It lists the meters that do not sum, with their prices.

```sql
SET app.bypass_rls = 'on';
WITH billed AS (
  SELECT plan_id, current_billing_period_start AS at FROM subscriptions WHERE status = 'active'
  UNION
  SELECT b.plan_id, s.current_billing_period_start
  FROM billing_intervals b JOIN subscriptions s ON s.id = b.subscription_id
  WHERE s.status = 'active' AND (b.ends_at IS NULL OR b.ends_at > s.current_billing_period_start)
)
SELECT m.tenant_id, CASE WHEN m.livemode THEN 'live' ELSE 'test' END AS mode,
       m.id AS meter_id, m.event_name, m.aggregation,
       p.id AS plan_id, p.code AS plan, pp.id AS price_id, pp.dimension_match, latest.removed,
       COALESCE(NOT latest.removed OR EXISTS (
         SELECT 1 FROM billed WHERE billed.plan_id = p.id AND billed.at < latest.valid_from), false) AS stops_upgrade
FROM meters m
LEFT JOIN plan_prices pp ON pp.meter_id = m.id
LEFT JOIN plans p ON p.id = pp.plan_id
LEFT JOIN LATERAL (SELECT v.removed, v.valid_from FROM plan_price_versions v
                   WHERE v.price_id = pp.id ORDER BY v.valid_from DESC LIMIT 1) latest ON true
WHERE m.aggregation <> 'sum'
ORDER BY m.tenant_id, mode, m.event_name, p.code;
```

- **No row:** there is nothing to do.
- **`stops_upgrade` is false on every row:** the upgrade runs. Those meters sum
  from then on.
- **`stops_upgrade` is true on a row:** the migration stops, and names the account,
  the mode, the meter and the plan. Do the steps below first. The price can still
  make a bill, which would be of the sum: it is on a plan (`removed` is false), also
  one no one is subscribed to; or it was removed, and a subscription's period in
  progress still bills it.

The release with migration `00266_drop_meter_aggregation` drops a meter's
aggregation. Every meter then sums the quantities of its events. A `sum`
meter bills exactly as before. Invoices made before the upgrade do not change.

For each such price, on v0.12.0:

1. Make a new meter with an event name of its own, and add its prices to the
   plan. Send it what to bill: for a `count` meter a quantity of 1 for each
   event, for a `max` or `last` meter the number your app worked out, once
   for the period. Give that event a `timestamp` inside the period, and send it
   before the period's invoice is made
   ([which period an event counts in](concepts/usage-events.md#which-period-an-event-counts-in)).
2. Remove the old meter's price from the plan. A subscriber's period in
   progress still bills it, and the next one does not. With no subscriber it is
   done at once.
3. Upgrade when each subscriber's period in progress has ended and been
   invoiced. On a yearly plan that can be a year on v0.12.0: canceling the
   subscription, which bills its usage, ends the period now.

**If the migration stopped,** nothing of it was changed: the database is at
migration 00265. Start v0.12.0 again on it, do the steps, then upgrade again.
v0.12.0 runs on that database: its warning that the release is older than the
database does not apply here, and there is no backup to restore.

Code that calls the API stops sending `aggregation`, and reads `total` in
place of `value` in `GET /v1/usage-events/aggregate`.

Run one version at a time for this upgrade. A copy of v0.12.0 that keeps
running fails on every meter it reads: the migration drops
`meters.aggregation`.

## Upgrade to v0.12.0

These sections apply on the way to v0.12.0, to an install on v0.11.0.

### Migration 00260: a subscription holds one plan

v0.12.0, with migrations `00260_one_plan_per_subscription` to
`00263_idx_subscriptions_customer_active`, gives each subscription one plan, in place of
its items. A customer who needs two plans gets two subscriptions, which may
not bill the same meter. A subscription that the demo, the tutorials or the
dashboard's default made has one item, and it bills exactly as before.

What the migration does:

- **One item:** the subscription takes the item's plan and its scheduled
  plan change. Its billing intervals (which plan covered which days) stay.
- **More than one item** (`POST /v1/subscriptions` with several `items`, or
  **Add item** in the dashboard): the subscription keeps its oldest item's
  plan. Each other item becomes a subscription of its own, named after its
  plan, with the item's plan, scheduled change and billing intervals, and the
  original's customer, status, billing time, period, next invoice date and
  scheduled cancel. It started when the item was added, if that is later. Its
  next invoice bills what the item would have billed, on an invoice of its
  own. No webhook is sent and no audit log entry is written.
- **A canceled subscription,** split off or not, keeps no scheduled plan
  change.
- **An item an earlier release removed in the middle of a period:** its
  billing interval is deleted when it overlaps an interval of the item the
  subscription keeps, or an interval of another removed item that ends later.
  So the kept item's intervals stay, and of two overlapping intervals of
  removed items, the one that reaches further forward stays. An interval that
  overlaps neither stays, and the close bills it. Nothing bills the days of a
  deleted interval: see steps 2 and 3.
- **A canceled subscription with no item left** takes the plan of the item
  removed last. One with no item at all keeps no plan.
- **The rest goes:** the table `subscription_items`, with each item's
  `metadata`, which no route writes.

A period in which an earlier release moved an item to another plan is still
billed part by part at its close, each part at its own plan, for its own
days.

Before you upgrade, on v0.11.0:

1. List the subscriptions with more than one item, in the database shell
   (`docker compose exec postgres psql -U hardcount -d hardcount` on one
   VM). `code_after` is each subscription's code after the upgrade: the row
   with `place` 1 stays on the subscription, and each other row becomes a
   new subscription with that code.

   ```sql
   SET app.bypass_rls = 'on';
   SELECT x.subscription_id, x.tenant_id, x.livemode, x.status, x.item_id, x.plan_id, x.place,
          CASE WHEN x.place = 1 THEN x.code
               WHEN EXISTS (SELECT 1 FROM subscriptions o
                            WHERE o.tenant_id = x.tenant_id AND o.livemode = x.livemode
                              AND o.code = x.code || '-' || x.place)
               THEN x.code || '-' || x.item_id
               ELSE x.code || '-' || x.place END AS code_after
   FROM (SELECT s.id AS subscription_id, s.tenant_id, s.livemode, s.status, s.code,
                i.id AS item_id, i.plan_id,
                row_number() OVER (PARTITION BY s.id ORDER BY i.created_at, i.id) AS place,
                count(*) OVER (PARTITION BY s.id) AS items
         FROM subscriptions s
         JOIN subscription_items i ON i.subscription_id = s.id AND i.deleted_at IS NULL) x
   WHERE x.items > 1
   ORDER BY x.tenant_id, x.subscription_id, x.place;
   ```

   **You see:** one row for each item of each such subscription, or
   `(0 rows)`. The billing intervals of an item with `place` 2 or more move
   with it to its new subscription, which bills them. After the upgrade, an
   integration that stored the subscription's id, to cancel it or to read its
   invoices, must learn the new subscriptions' ids: find them by code with
   `GET /v1/subscriptions?search=<code_after>`. From its next invoice on,
   each item's part is billed on its new subscription.
2. List the billing intervals the upgrade deletes from open periods. The
   query applies the migration's rule to each active subscription. It lists
   each interval the upgrade deletes that covered part of the open period.
   `unbilled_from` and `unbilled_to` are that part: the later of the
   interval's start and the period's start, and the earlier of its end and
   the period's end. An interval deleted outside the open period changes no
   invoice, because the periods it lies in are already invoiced.

   ```sql
   SET app.bypass_rls = 'on';
   SELECT s.id AS subscription_id, s.tenant_id, s.livemode, s.code, s.customer_id,
          bi.subscription_item_id AS item_id, bi.plan_id,
          GREATEST(bi.starts_at, s.current_billing_period_start) AS unbilled_from,
          LEAST(COALESCE(bi.ends_at, 'infinity'), s.current_billing_period_end) AS unbilled_to
   FROM subscriptions s
   JOIN billing_intervals bi ON bi.subscription_id = s.id
   JOIN subscription_items i ON i.id = bi.subscription_item_id
   JOIN LATERAL (SELECT k.id FROM subscription_items k
                 WHERE k.subscription_id = s.id AND k.deleted_at IS NULL
                 ORDER BY k.created_at, k.id
                 LIMIT 1) kept ON true
   WHERE s.status = 'active'
     AND i.deleted_at IS NOT NULL
     AND bi.starts_at < s.current_billing_period_end
     AND (bi.ends_at IS NULL OR bi.ends_at > s.current_billing_period_start)
     AND EXISTS (
         SELECT 1
         FROM billing_intervals o
         JOIN subscription_items oi ON oi.id = o.subscription_item_id
         WHERE o.subscription_id = s.id
           AND oi.id <> i.id
           AND tstzrange(o.starts_at, COALESCE(o.ends_at, 'infinity'))
               && tstzrange(bi.starts_at, COALESCE(bi.ends_at, 'infinity'))
           AND (oi.id = kept.id
                OR (oi.deleted_at IS NOT NULL
                    AND (COALESCE(o.ends_at, 'infinity'), o.id)
                        > (COALESCE(bi.ends_at, 'infinity'), bi.id))))
   ORDER BY s.tenant_id, s.id, unbilled_from;
   ```

   **You see:** one row for each such interval, with its plan and item, or
   `(0 rows)`. Keep the output: after the upgrade, nothing bills these days.
3. After the period of each listed subscription closes, bill each row of
   step 2 once on a one-off invoice (`POST /v1/invoices`), as
   [Invoice timing and late usage](ops/runbook/invoice-timing-late-usage.md#usage-is-missing-from-a-built-invoice)
   bills usage that missed an invoice. Bill only the days from
   `unbilled_from` to `unbilled_to`:
   - the base fee of the row's plan, if it bills in arrears, prorated as
     Hardcount does: the fee times the whole days from `unbilled_from` to
     `unbilled_to`, over the period's days;
   - usage only for a meter that the row's plan prices and the plan the
     subscription keeps (its `plan_id` after the upgrade) does not. Count
     only the events from `unbilled_from` to `unbilled_to`: `total_units` from
     `GET /v1/usage-events/aggregate?customer_id=<customer_id>&meter_id=<meter>&from=<unbilled_from>&to=<unbilled_to>`,
     with the labels of the price's `dimension_match`, priced at the
     price's rate.

   If the kept plan prices the meter, the subscription's own close bills that
   usage at the kept plan's price, so do not bill it again. Never bill from
   the interval's own `starts_at`: it can lie in periods already invoiced.
4. If this database ever ran Hardcount 0.9.2 or earlier, run the check of
   [Base fees missed at a scheduled plan change](https://github.com/gethardcount/hardcount/blob/v0.11.0/docs/ops/runbook/plan-change-missed-base-fees.md#check)
   now: it reads the items this upgrade removes.
5. Stop every copy of v0.11.0 before the new release migrates: v0.11.0
   reads `subscription_items`, which the migration drops
   ([Upgrade two or more copies](#upgrade-two-or-more-copies)).

What an API client loses, and gets:

- **Create:** `POST /v1/subscriptions` takes `plan_id`. A body with
  `items` is refused with `422`, `param` `items`, as any unknown field is.
- **A subscription** carries `plan_id`, `pending_plan_id` and
  `pending_plan_effective_at`, and no `items`, in every answer and in every
  `subscription.*` webhook payload. A webhook stored or queued before the
  upgrade keeps the payload it was built with.
- **Plan changes:** `POST /v1/subscriptions/{id}/schedule-plan-change` with
  `{"plan_id": "hc_pln_…"}` schedules one for the end of the period, and
  `DELETE /v1/subscriptions/{id}/scheduled-plan-change` cancels it. Both
  answer the subscription. `PATCH /v1/subscriptions/{id}/items/{itemID}`
  and `DELETE /v1/subscriptions/{id}/items/{itemID}/pending-change` answer
  `404`.
- **Webhook events:** `subscription.pending_change.scheduled`,
  `subscription.pending_change.applied` and
  `subscription.pending_change.canceled` keep their names and lose
  `item_id`. A subscription sends one `applied` event when its change takes
  effect.
- **The error code** `item_changed` no longer occurs.
- **The subscriptions export** names the plan in a `plan_id` column, where
  it had `plan_ids`.

What else changes for a customer whose subscription was split:

- **Previews:** `POST /v1/invoices/create_preview` with `customer_id` alone
  previews one of the subscriptions. Pass `subscription_id` to preview each.
- **Invoices:** each subscription gets its own invoice, so tax and credit
  are worked out per invoice.
- **Dunning:** when the final action cancels, it cancels only the
  subscription of the failed invoice.
- **Names:** the new subscription takes its plan's name.

In a subscription's activity, a plan change scheduled before the upgrade
keeps its line. In the dashboard, the subscription's page shows its plan,
with **Change plan**, in place of the items card.

Run one version at a time for this upgrade. A copy of v0.11.0 that keeps
running fails on every subscription it reads or writes: the migration drops
`subscription_items` and `billing_intervals.subscription_item_id`.

## Upgrade to v0.11.0

These sections apply on the way to v0.11.0, to an install of an earlier
release that upgrades to it.

### Payment methods saved with no card details

Releases before v0.11.0 stored every payment method Stripe saved as a
card. A method of another type, such as Link, sits as type `card` with no
brand and no last 4 digits, and Hardcount can't charge it. The upgrade
leaves these rows as they are. A later Stripe event for the same method
does not change its type either: Hardcount reads the method from Stripe
again, but keeps the type it stored. After you upgrade:

1. List them in the database shell
   (`docker compose exec postgres psql -U hardcount -d hardcount` on one VM):

   ```sql
   SET app.bypass_rls = 'on';
   SELECT pm.tenant_id, pm.livemode, pm.customer_id, c.external_id, pm.id, pm.is_default, pm.created_at
   FROM payment_methods pm
   JOIN customers c ON c.tenant_id = pm.tenant_id AND c.id = pm.customer_id
   WHERE pm.type = 'card' AND COALESCE(pm.card_last4, '') = '' AND pm.detached_at IS NULL
   ORDER BY pm.tenant_id, pm.customer_id;
   ```

   **You see:** one row for each such payment method, or `(0 rows)`.
2. Send each customer a setup link for a card: **Add payment method** on
   the customer's page, or `POST /v1/customers/{id}/payment-methods/send-setup-email`
   with an API key of its account and mode.

   **You see:** once the customer saves a card, it is listed as the default.
3. Then remove the blank one: the trash button beside it on the customer's
   page, or `DELETE /v1/customers/{id}/payment-methods/{pm_id}`. Remove it
   only after the card is saved, so the customer always has a method to
   charge.

   **You see:** the method is gone from the customer's list.

### Migration 00225: finish charges first

The release with migration `00225_charge_hold_token` changes how a charge
reaches Stripe: each charge puts its Stripe payment on the invoice before
any money moves ([ADR-137](adr/137-charge-stamps-invoice-before-confirming.md)). The
migration refuses to run while an open or written-off invoice has a charge
in progress or a parked charge from the previous version. The new version
cannot settle those, because the previous version put nothing on the invoice
before its charge reached Stripe.

1. With the previous version still running, count them in the database
   shell (`docker compose exec postgres psql -U hardcount -d hardcount` on
   one VM):

   ```sql
   SET app.bypass_rls = 'on';
   SELECT count(*) FROM invoices
   WHERE status IN ('finalized', 'uncollectible')
     AND (auto_charge_claimed_until IS NOT NULL
          OR (payment_status = 'unknown' AND COALESCE(stripe_payment_intent_id, '') = ''));
   ```

   **You see:** a `count` column with one number.
2. Above 0: leave the previous version running and count again later. Its
   billing run finishes a charge in progress within about an hour, and a
   parked charge about 25 hours after the charge.
3. At 0: stop every copy of the previous version, then take the backup
   (step 2 of [Before you upgrade](#before-you-upgrade)) and upgrade as the
   rest of this page says. A backup taken while the count was above 0 needs
   one more step when it is restored
   ([A backup with a charge in progress](ops/restore.md#a-backup-with-a-charge-in-progress)).
   Run one version at a time for this upgrade. A copy of the previous
   version that keeps running puts nothing on the invoice before its charge
   reaches Stripe, so the new version can charge that invoice a second time.

Written-off invoices count: the previous version still settles a charge on
one (it records a payment it finds at Stripe, and ends a parked charge), and
the new version does not. Paid and voided invoices do not count: nothing is
left to settle on them.

If the count stays above 0 for more than 26 hours, the previous version is
keeping a charge it cannot finish. List the invoices (the query above with
`SELECT id, invoice_number, status, payment_status` in place of
`count(*)`), and read the previous version's
`hardcount_stale_charge_hold_resolutions_total` by its `result` label:

- **`waiting`:** a payment is still processing at Stripe (a bank debit takes
  days). Wait for it. Do not write the invoice off.
- **`cannot_ask`:** it cannot ask Stripe about the charge: the key was
  revoked, or the customer was deleted in Stripe. Fix the Stripe connection
  so its next billing run can ask. If that cannot be fixed, write the
  invoice off: its next run clears the charge hold of a written-off invoice.
- **`failed`:** a database error, which the log line names.

A parked invoice (`payment_status` `unknown`, no `stripe_payment_intent_id`)
that Stripe can never be asked about keeps its hold after a write-off too.
Look at the customer's payments in Stripe yourself. If one is for this
invoice, send its `payment_intent.succeeded` event again from the Stripe
dashboard, and the previous version marks the invoice paid. If there is
none, stop the previous version and end the parked charge by hand, then
count again:

```sql
SET app.bypass_rls = 'on';
UPDATE invoices
SET payment_status = 'pending', auto_charge_claimed_until = NULL,
    charge_attempt_seq = charge_attempt_seq + 1
WHERE id = '<invoice id>'
  AND payment_status = 'unknown' AND COALESCE(stripe_payment_intent_id, '') = '';
```

If the upgrade stops with `Hardcount upgrade stopped: … open or written-off
invoice(s) have a charge in progress or a parked charge from the previous
version`, that migration changed nothing. Start the previous version again
(on one VM, the steps in [Upgrade on one VM](#upgrade-on-one-vm) with its
version number), then do steps 1 to 3. If the release's other migrations
ran, the previous version logs that the database is newer than it; that is
expected here. On a database you restored from a backup, do not start the
previous version: see
[A backup with a charge in progress](ops/restore.md#a-backup-with-a-charge-in-progress).

### Migration 00235: draft subscriptions are canceled

The release with migration `00235_no_draft_subscriptions` removes draft
subscriptions: a subscription starts when it is created. The migration does three things:

- It cancels every draft subscription. A draft has billed nothing, so there
  is no invoice. No `subscription.canceled` webhook is sent for these
  subscriptions, and no audit log entry is written.
- It deletes a webhook endpoint that listened only to
  `subscription.activated`, the event an activation sent.
- It removes `subscription.activated` from every other endpoint's event
  list.

Before you upgrade, on the release you run now, activate the drafts that
should bill:

1. List them in the database shell
   (`docker compose exec postgres psql -U hardcount -d hardcount` on one
   VM). The dashboard shows the same rows on the **Draft** tab of the
   Subscriptions page, one account and mode at a time.

   ```sql
   SET app.bypass_rls = 'on';
   SELECT id, tenant_id, livemode, code, created_at FROM subscriptions WHERE status = 'draft';
   ```

   **You see:** one row for each draft subscription, or `(0 rows)`.
2. Activate each one that should bill: **Activate** on the subscription's
   page, or `POST /v1/subscriptions/{id}/activate` with an API key of its
   account and mode.

   **You see:** the subscription's status is `active`.
3. Let the server run for one minute after the last activation, so that its
   `subscription.activated` webhook goes out. Then take the backup (step 2
   of [Before you upgrade](#before-you-upgrade)) and upgrade as the rest of
   this page says.

The upgrade cancels a draft you did not activate. To bill it afterwards,
create the subscription again: it starts billing when it is created, exactly
as an activation would have. Give it a new `code`: the canceled subscription
keeps its own.

Run one version at a time for this upgrade. A copy of the previous version
that keeps running can no longer create a draft: the database refuses the
row.

### Migration 00249: trialing subscriptions are canceled

The release with migration `00249_remove_trials` removes trials: a
subscription is active from its creation, and bills from the start of that
day. The migration does
three things:

- It cancels every trialing subscription. A trial has billed nothing, so
  there is no invoice and nothing is owed. No `subscription.canceled`
  webhook is sent for these subscriptions, and no audit log entry is
  written.
- It deletes a webhook endpoint that listened only to
  `subscription.trial_ended` or `subscription.trial_extended`.
- It removes those two events from every other endpoint's event list.

Before you upgrade, on the release you run now, end the trial of each
trialing subscription that should go on billing:

1. List them in the database shell
   (`docker compose exec postgres psql -U hardcount -d hardcount` on one
   VM). The dashboard's Subscriptions page marks the same rows with a
   **Trial ends** badge, one account and mode at a time.

   ```sql
   SET app.bypass_rls = 'on';
   SELECT id, tenant_id, livemode, code, trial_end_at, cancel_at_period_end, cancel_at FROM subscriptions WHERE status = 'trialing';
   ```

   **You see:** one row for each trialing subscription, or `(0 rows)`.
2. End the trial of each one that should bill: **End trial now** on the
   subscription's page, or `POST /v1/subscriptions/{id}/end-trial` with an
   API key of its account and mode. This bills its first period now. A
   trial with a scheduled cancel cannot be ended: undo the scheduled cancel
   first, or let the upgrade cancel it.

   **You see:** the subscription's status is `active`.
3. Let the server run for one minute after the last one, so that its
   `subscription.trial_ended` webhook goes out. Then take the backup (step 2
   of [Before you upgrade](#before-you-upgrade)) and upgrade as the rest of
   this page says.

The upgrade cancels a trial you did not end. To bill the customer
afterwards, create the subscription again: it is active. Up to v0.14.0 it
bills from the start of the day it is created; from migration `00311` on,
from the instant it is created. Give it a new `code`: the canceled
subscription keeps its own.

What changes for a billing period that is open when you upgrade:

- **A trial you ended before upgrading.** Its first period started at
  midnight of the day the trial ended. Before the upgrade, usage on that day
  up to the trial's end was free. After it, the period's invoice bills that
  usage too. The same holds for a trial that converted by itself and is
  still in its first period.
- **A trial whose end has passed but that is still `trialing`.** Its
  conversion had not run yet. The upgrade cancels it like any other trial and
  does not bill its first period. Before you stop the old version, wait
  until step 1's list shows no row with `trial_end_at` in the past, or end
  those trials yourself.
- **A price changed on the day a trial ended, before it ended.** For that
  first period, usage is billed at the price from before the change.
- **A canceled trial that you create again on the same day.** Up to
  v0.14.0, the new subscription bills that day's usage from midnight,
  including what the trial used. Create it the next day to leave that day
  free. From migration `00311` on, it bills from the instant it is created.

Run one version at a time for this upgrade. A copy of the previous version
that keeps running fails on every subscription it reads: the migration drops
`trial_start_at`, `trial_end_at` and `activated_at`, which it reads.

### Migration 00251: paid prepaid-credit invoices become top-ups

The release with migration `00251_dispute_loss_credit_note` makes each paid
invoice from v0.10.0 that sold prepaid credit and nothing else, with no tax
and with its credit grant, a top-up (`billing_reason` `topup`). Refunding
it then goes through commit relief (a `commit_relief` block on
`POST /v1/credit-notes`), which takes the unused credit back; an ordinary
credit note on it is refused. The others stay as they were, and an
ordinary credit note on them is still accepted:

- **Taxed.** A credit note on a taxed prepaid-commit invoice from v0.10.0
  refunds the money and reverses its tax, but doesn't take the credit back,
  so deduct that credit by hand (`POST /v1/credits/adjust` with a negative
  `amount_cents`).
- **With more than one line.** The same: its credit note leaves the
  credit, so deduct it by hand.
- **Finalized and not paid.** The earlier release's note covers it: void it
  before you upgrade.
- **Voided.** It takes no credit note.
- **With no grant.** `hardcount-doctor` lists it
  (`paid_commit_invoice_without_grant`).

To list the paid ones that stayed as they were, after the upgrade:

```sql
SET app.bypass_rls = 'on';
SELECT i.id, i.tenant_id, i.invoice_number, i.tax_amount_cents
FROM invoices i
WHERE i.status = 'paid' AND (i.billing_reason IS NULL OR i.billing_reason = 'manual')
  AND EXISTS (SELECT 1 FROM invoice_line_items l
              WHERE l.invoice_id = i.id AND l.commit_granted_cents IS NOT NULL);
```

**You see:** one row for each, or `(0 rows)`.

### Migration 00252: a cancel on a chosen date is removed

The release with migration `00252_remove_cancel_at` removes the cancel on a
chosen date (`cancel_at`). A subscription is canceled now, or at the end of
the period it is in. The migration does two things:

- An active subscription whose cancel date is the end of its current period
  keeps its cancel, as a cancel at the period's end. Nothing else about it
  changes.
- Every other cancel date is removed, and its subscription goes on billing.
  The migration cannot cancel it: a cancel needs Hardcount to make the final
  invoice. No webhook is sent and no audit log entry is written.

Before you upgrade, on the release you run now, deal with each subscription
whose cancel date is not the end of its current period:

1. List them in the database shell
   (`docker compose exec postgres psql -U hardcount -d hardcount` on one
   VM).

   ```sql
   SET app.bypass_rls = 'on';
   SELECT id, tenant_id, livemode, code, cancel_at, current_billing_period_end
   FROM subscriptions
   WHERE status = 'active' AND cancel_at IS NOT NULL
     AND cancel_at IS DISTINCT FROM current_billing_period_end
   ORDER BY cancel_at;
   ```

   **You see:** one row for each such subscription, with its cancel date
   (`cancel_at`) and the end of its current period, or `(0 rows)`.
2. Cancel now each one whose cancel date has come: **Cancel**, then
   **Immediately**, on the subscription's page, or
   `POST /v1/subscriptions/{id}/cancel` with an API key of its account and
   mode. This bills the part of the period used.

   **You see:** the subscription's status is `canceled`.
3. Note the id and the cancel date of each one left. After the upgrade,
   cancel it on that date (**Immediately**), or at the end of the period
   that holds the date: once that period is the current one, **Cancel**,
   then **At period end**, or `POST /v1/subscriptions/{id}/schedule-cancel`.

A subscription you leave keeps billing after the upgrade, period after
period, until you cancel it. Hardcount no longer holds its cancel date:
only your note does. This includes one whose date had come but that the
previous version had not canceled yet.

Run one version at a time for this upgrade. A copy of the previous version
that keeps running fails on every subscription it reads: the migration drops
`cancel_at`, which it reads.

### Migration 00254: item changes in the middle of a period are removed

The release with migrations `00253_idx_invoices_billing_period_slot` and
`00254_remove_item_changes_at_once` removes every change to a subscription's
items that takes effect at once: an immediate plan change, a quantity
change, adding an item, removing an item, and the immediate switch between
monthly and yearly. A subscription's items are set when it is created, and
a plan change applies at the end of the period. No money moves in the middle
of a period because the items changed.

What an API client loses:

- **Routes:** `POST /v1/subscriptions/{id}/items` (now `404`) and
  `DELETE /v1/subscriptions/{id}/items/{itemID}` (now `405`: the path still
  takes `PATCH`).
- **Request fields:** `quantity` and `immediate` on
  `PATCH /v1/subscriptions/{id}/items/{itemID}`, which are refused with
  `422`, `param` naming the field. The route takes `new_plan_id` only, and
  always schedules the change for the end of the current period.
- **Response fields:** `proration` and `new_period_invoice` on that route's
  answer, which is now `item` and `effective_at`.
- **Webhook events:** `subscription.item.added`,
  `subscription.item.removed` and `subscription.item.updated`. A scheduled
  plan change still sends `subscription.pending_change.scheduled`,
  `subscription.pending_change.applied` and
  `subscription.pending_change.canceled`.
- **Invoice fields:** `source_plan_changed_at`,
  `source_subscription_item_id` and `source_change_type`. An invoice that an
  earlier release made for a change keeps its `billing_reason`
  `subscription_update`, its period, its lines and its amounts.
- **Error codes** that no longer occur: `unpaid_invoice_blocks_change`,
  `subscription_period_moved`, `swap_requires_atomic_path`,
  `invoice_proration_source_taken` and `proration_unavailable`.

The migrations do four things:

- `00253` builds the index that allows one invoice per subscription and
  period again, and keeps an invoice made for a change out of it by its
  `billing_reason`. It builds the index without blocking writes. `00254`
  gives it the old index's name.
- `00254` drops the log of item changes (`subscription_item_changes`), the
  trigger that wrote it and the trigger's function, and the three invoice
  columns with their index and foreign key.
- `00254` deletes a webhook endpoint that listened only to the three
  removed events, and removes those events from every other endpoint's
  event list.
- `00254` cancels an active subscription that has no item left. Releases up
  to v0.9.3 let a subscription in a trial lose its last item; it then turned
  active with nothing to bill, and its billing failed at every period's end.
  Adding an item was the way to mend one, and that route is gone. Nothing was
  owed for it, so the cancel writes no invoice, sends no webhook and adds no
  audit log entry. To see them before you upgrade:

  ```sql
  SET app.bypass_rls = 'on';
  SELECT s.id, s.tenant_id, s.livemode, s.code
  FROM subscriptions s
  WHERE s.status = 'active'
    AND NOT EXISTS (SELECT 1 FROM subscription_items i
                    WHERE i.subscription_id = s.id AND i.deleted_at IS NULL);
  ```

  **You see:** one row for each, or `(0 rows)`. To keep billing one of these
  customers, create a new subscription for them after the upgrade.

Two things read differently afterwards. In a subscription's activity, an
item change that an earlier release made (an item added or removed, a
quantity change, a plan change at once) keeps its line and its date, without
the plan, the quantity or the charge it made. An invoice that an earlier
release made for a change is labelled "Subscription change", whichever kind
of change it was.

A change made before the upgrade, in a billing period that is still open,
is billed at that period's close as it would have been: each part of the
period at its own plan, for its own days. From migration 00258 a quantity
no longer counts, and touching parts on one plan bill as one line
([items have no quantity](#migration-00258-items-have-no-quantity)). From
migration 00260 an added item is billed on a subscription of its own, and
the days of a removed item that overlap the item the subscription keeps are
billed nowhere
([a subscription holds one plan](#migration-00260-a-subscription-holds-one-plan)).

To move a customer to another plan in the middle of a period, do one of:

- **Schedule the change for the period's end:** **Change plan** on the
  subscription's page, or `PATCH /v1/subscriptions/{id}/items/{itemID}` with
  `{"new_plan_id": "hc_pln_…"}`. The current period is billed on the old
  plan.
- **Cancel now and create a new subscription:** **Cancel**, then
  **Immediately**, or `POST /v1/subscriptions/{id}/cancel`. The cancel bills
  the usage so far and keeps a fee billed in advance. Then create a
  subscription on the other plan.

Run one version at a time for this upgrade. A copy of the previous version
that keeps running fails on every invoice it reads or makes, which name the
three dropped columns, and on every upcoming-invoice preview, which reads the
dropped log.

### Migration 00256: a cancel keeps a fee billed in advance

The release with migration `00256_remove_cancel_refund` removes the credit a
cancel gave for the unused part of a fee billed in advance. A cancel now keeps
that fee, paid or not, and credits nothing. An unpaid invoice of the
subscription stays owed in full, and its payment retries go on.

The earlier release wrote that credit as a credit note that issued by itself,
after the cancel: at once, when the invoice's charge settled, or when a draft
invoice was finalized. The migration voids every such note still waiting to
issue. A waiting note has moved no money, so voiding it changes no invoice and
no credit balance. No webhook is sent and no audit log entry is written.

Before you upgrade, on the release you run now, let the waiting notes issue:

1. List them in the database shell
   (`docker compose exec postgres psql -U hardcount -d hardcount` on one
   VM).

   ```sql
   SET app.bypass_rls = 'on';
   SELECT cn.id, cn.credit_note_number, cn.tenant_id, cn.livemode, cn.customer_id,
          cn.invoice_id, i.invoice_number, i.status AS invoice_status, i.payment_status,
          cn.total_cents, cn.currency, cn.reason, cn.created_at
   FROM credit_notes cn
   JOIN invoices i ON i.id = cn.invoice_id
   WHERE cn.status = 'draft' AND cn.issue_pending
   ORDER BY cn.created_at;
   ```

   **You see:** one row for each credit note still waiting to issue, or
   `(0 rows)`.
2. Most issue by themselves within minutes, at the next billing run. One
   whose invoice's charge is still running (`payment_status` `processing` or
   `unknown`) issues when the charge settles. One on a draft invoice
   (`invoice_status` `draft`) issues when that invoice is finalized: finalize
   it (**Finalize** on its page, or `POST /v1/invoices/{id}/finalize`), or
   void it, which voids the note at the next billing run.

   **You see:** step 1's query answers `(0 rows)`.
3. Take the backup (step 2 of [Before you upgrade](#before-you-upgrade)) and
   upgrade as the rest of this page says.

The upgrade voids each note still left. Note its customer, amount and
currency from step 1 first: to give that credit after the upgrade, grant it
by hand (`POST /v1/credits/grant`), or issue a credit note on its invoice.

What else changes:

- **A cancel that finds an ended period not billed yet** bills it first, as
  before. With plans that bill a fee in advance, that bills the fee for
  the period the cancel lands in. The earlier release credited its unused
  part; now it is kept.
- **What an API client loses:** `issue_pending` on credit notes; the error
  code `funding_invoice_tax_pending`; the recovery warning
  `relief_not_reissued`.
- **What an operator loses:** the `hardcount_creditnote_pending_issue_drafts`
  gauge, the `clawback_issue` reconciler, and the doctor checks
  `cn_issue_pending_cleared_on_transition` and `cn_deferred_draft_stale`. In a
  subscription's activity, a cancel from an earlier release that gave a credit
  keeps the line "Prorated credit", without its amount: the credit note holds
  it.

Run one version at a time for this upgrade. A copy of the previous version
that keeps running fails on every credit note it reads: the migration drops
`issue_pending`, which it reads.

### Migration 00257: paused collection is removed

The release with migration `00257_remove_pause_collection` removes pausing
collection on a subscription. Every invoice Hardcount makes is finalized and
charged when it is made, unless its tax is still being worked out. When a
payment retry policy runs out of retries, it cancels the subscription or
does nothing to it. The migration does four things:

- It takes every invoice a pause in force holds out of the queue for the
  automatic charge: one that is finalized and owed, on a subscription whose
  collection is paused with no end date or an end date still to come. The
  upgrade charges none of these invoices. Each one waits for you, shown as
  awaiting payment: "This invoice hasn't been charged yet; use Charge now,
  or email the customer a payment link." A card the customer adds later
  does not charge it either.
- It changes a retry policy whose final subscription action is `pause` to
  `none`.
- It deletes a webhook endpoint that listened only to
  `subscription.collection_paused` or `subscription.collection_resumed`, and
  removes those two events from every other endpoint's event list.
- It drops the pause from every subscription. No webhook is sent and no
  audit log entry is written.

Before you upgrade, on the release you run now, decide what each paused
subscription should do:

1. List them in the database shell
   (`docker compose exec postgres psql -U hardcount -d hardcount` on one
   VM), each with the invoices its pause holds and its drafts. The
   dashboard's Subscriptions page shows the same subscriptions on its
   **Collection paused** tab, one account and mode at a time.

   ```sql
   SET app.bypass_rls = 'on';
   SELECT s.id AS subscription_id, s.tenant_id, s.livemode, s.code, s.status,
          s.next_billing_at, s.pause_collection_resumes_at, i.id AS invoice_id, i.invoice_number,
          CASE WHEN i.status = 'draft' THEN 'draft' ELSE 'held' END AS kind,
          i.tax_status, i.amount_due_cents, i.currency
   FROM subscriptions s
   LEFT JOIN invoices i ON i.subscription_id = s.id
     AND (i.status = 'draft'
          OR (i.status = 'finalized' AND i.payment_status = 'pending' AND i.auto_charge_pending))
   WHERE s.pause_collection_behavior IS NOT NULL
     AND (s.pause_collection_resumes_at IS NULL OR s.pause_collection_resumes_at > now())
   ORDER BY s.tenant_id, s.id, i.created_at;
   ```

   **You see:** one row for each held invoice or draft of a paused
   subscription, one row with no invoice for a paused subscription that has
   neither, or `(0 rows)`.
2. Cancel each subscription that must not bill again: **Cancel**, then
   **Immediately**, on the subscription's page, or
   `POST /v1/subscriptions/{id}/cancel` with an API key of its account and
   mode. From its next period, a subscription that was paused is invoiced
   and charged like any other.

   **You see:** the subscription's status is `canceled`.
3. Run step 1's query again: a cancel writes a final invoice, and under a
   pause that invoice is a draft. Void each draft whose `tax_status` is
   `pending` and that must not be charged: **Void** on the invoice's page, or
   `POST /v1/invoices/{id}/void`. After the upgrade, such a draft is
   finalized and charged as soon as its tax is worked out. Any other draft
   stays a draft until you finalize or void it.
4. Wait until no active subscription in step 1's list has a
   `next_billing_at` in the past. Such a subscription has a period that
   ended while paused and is not billed yet. The previous version bills it
   as a draft at its next billing run, within about an hour of the period's
   end plus the invoice grace (`INVOICE_GRACE_PERIOD`). Billed by the new
   version, that invoice is finalized and charged.
5. Take the backup (step 2 of [Before you upgrade](#before-you-upgrade)) and
   upgrade as the rest of this page says.

After the upgrade, deal with each held invoice (`kind` `held` in step 1):
**Charge now** on its page (`POST /v1/invoices/{id}/collect`) to charge the
saved card, or void it or write it off (**Mark uncollectible**) if it must
not be charged. A payment recorded outside Hardcount still marks it paid. A
payment retry run already open on a held invoice keeps its schedule, as it
did while collection was paused. While a held invoice waits, the customer's
credit is not kept for it: credit that has expired, or expires before you
charge the invoice, does not pay it. To pay a held invoice from credit that
was live when it was issued, use **Charge now** on it before you upgrade; it
works while collection is paused.

What else changes:

- **A policy whose final action was `pause`** now does nothing to the
  subscription when retries run out. To cancel the subscription instead,
  set its final subscription action to `cancel` on the Payment retries
  page's Policy tab, or with `PUT /v1/dunning/policy`.
- **What an API client loses:** `PUT` and
  `DELETE /v1/subscriptions/{id}/pause-collection` (now `404`);
  `pause_collection` on a subscription and in its webhook payloads; the
  list filter `?collection=paused` (now `422`, `param` naming it); the
  `subscription.collection_paused` and `subscription.collection_resumed`
  events; the `pause` final subscription action (now `422`); the invoice
  attention reason `collection_paused` (code `payment.collection_paused`).
- In a subscription's activity, a pause or a resume from an earlier
  release keeps its line, "Collection paused" or "Collection resumed",
  without its details. A payment recovery that paused collection keeps
  "Collection paused" in its line.

Run one version at a time for this upgrade. A copy of the previous version
that keeps running fails on every subscription it reads: the migration drops
`pause_collection_behavior`, `pause_collection_resumes_at` and
`pause_collection_invoice_id`, which it reads.

### Migration 00258: items have no quantity

The release with migration `00258_remove_item_quantity` removes a
subscription item's quantity. Each item is charged its plan's base fee
once. Items made with the dashboard's default, the demo or the tutorials
have quantity 1. The release before this one could set a higher one, in the
dashboard's **Change quantity** or with `quantity` on the API, so run step 1
whether or not you remember using it.

After the upgrade, an item stored with a quantity above 1 bills a lower base
fee on its next invoice:

- **Billed in arrears:** the whole period in progress bills one base fee,
  the days before the upgrade included.
- **Billed in advance:** the period in progress keeps the fee paid for it.
  The next period's fee is one base fee.

Usage, credit and issued invoices do not change. A new base-fee line reads
`Pro - base fee`, or `Pro - base fee (prorated 12/31 days)`, with quantity 1
and a unit amount equal to its amount. A line already issued keeps its text.

Before you upgrade, on the release you run now:

1. List the items stored with a quantity above 1, in the database shell
   (`docker compose exec postgres psql -U hardcount -d hardcount` on one
   VM). `drop_per_period_cents` is what each full period's base fee loses.

   ```sql
   SET app.bypass_rls = 'on';
   SELECT s.id AS subscription_id, s.tenant_id, s.livemode, s.code,
          c.id AS customer_id, c.display_name AS customer,
          p.id AS plan_id, p.name AS plan, p.base_bill_timing, p.currency,
          p.base_amount_cents, si.id AS item_id, si.quantity,
          p.base_amount_cents * (si.quantity - 1) AS drop_per_period_cents
   FROM subscription_items si
   JOIN subscriptions s ON s.id = si.subscription_id
   JOIN customers c ON c.id = s.customer_id
   JOIN plans p ON p.id = si.plan_id
   WHERE si.deleted_at IS NULL AND si.quantity > 1 AND s.status <> 'canceled'
   ORDER BY s.tenant_id, s.id;
   ```

   **You see:** one row for each such item, or `(0 rows)`.
2. List the billing intervals of each period in progress with a quantity
   above 1. A release before 00254 could change a quantity in the middle of
   a period, so an item stored at 1 can still have one. A row on a plan
   billed in arrears is billed at the period's close, for its days, at one
   base fee. A row on a plan billed in advance was paid when its period
   started.

   ```sql
   SET app.bypass_rls = 'on';
   SELECT bi.subscription_id, s.tenant_id, s.livemode, bi.subscription_item_id,
          p.name AS plan, p.base_bill_timing, p.base_amount_cents, bi.quantity,
          bi.starts_at, bi.ends_at, s.current_billing_period_end
   FROM billing_intervals bi
   JOIN subscriptions s ON s.id = bi.subscription_id
   JOIN plans p ON p.id = bi.plan_id
   WHERE bi.quantity > 1 AND s.status <> 'canceled'
     AND bi.starts_at < s.current_billing_period_end
     AND (bi.ends_at IS NULL OR bi.ends_at > s.current_billing_period_start)
   ORDER BY s.tenant_id, bi.subscription_id, bi.starts_at;
   ```

   **You see:** one row for each such interval, or `(0 rows)`.
3. To keep charging an item's amount, create a plan whose base fee is the
   multiplied amount, with the same currency, interval, base-fee timing and
   prices. A customer's price overrides belong to a price, so they do not
   carry to the new plan's prices: create them again on the new prices
   (`POST /v1/price-overrides`) before the item moves. Then schedule the
   item onto the plan: **Change plan** on the subscription's page, or
   `PATCH /v1/subscriptions/{id}/items/{itemID}` with
   `{"new_plan_id": "hc_pln_…"}`. Leave the change scheduled: do not choose
   **Immediately**, and send no `immediate`. It then applies at the end of
   the current period, and the version that closes that period decides what
   is billed:
   - **Billed in advance:** that close bills the next period's fee on the
     new plan. The release you run now multiplies it by the stored quantity
     again, so schedule the change and upgrade before the period ends.
   - **Billed in arrears:** that close bills the period that ended, on the
     old plan. The release you run now bills it at the multiplied fee, so
     schedule the change, let that period close, and upgrade before the
     next period ends.

   If the period ends too soon for that, upgrade first and schedule the
   change right after. An item billed in arrears then bills one base fee for
   the period in progress: invoice the difference once with a one-off
   invoice (`POST /v1/invoices`).

What an API client loses:

- `items[].quantity` on `POST /v1/subscriptions`. A request that sends it is
  refused with `422`, `param` naming it, whatever its value. A client that
  sends `"quantity": 1`, as the previous release's tutorials did, breaks
  until it stops sending it.
- `quantity` on a subscription's items, in every answer that carries a
  subscription or an item and in every `subscription.*` webhook payload.
- The count in a base-fee line's description: `Pro - base fee`, where it
  was `Pro - base fee (qty 1)`.

In a subscription's activity, a quantity change from an earlier release keeps
its line, "Quantity changed", and a failed proration of one keeps "Proration
not applied", without the quantities.

Run one version at a time for this upgrade. A copy of the previous version
that keeps running fails on every subscription it reads: the migration drops
`subscription_items.quantity` and `billing_intervals.quantity`, which it
reads.

### Migration 00259: billing thresholds are removed

The release with migration `00259_remove_billing_thresholds` removes spend
thresholds: the amount, or an item's usage, at which Hardcount invoiced a
period's usage before the period ended. A period's usage is billed once, at
its close or at an immediate cancel. The migration does three things:

- It drops every subscription's spend thresholds, the amount and the item
  thresholds. No webhook is sent and no audit log entry is written.
- It deletes a webhook endpoint that listened only to
  `subscription.threshold_crossed`, and removes that event from every other
  endpoint's event list.
- It drops the index that allowed one spend-threshold invoice per
  subscription and period. It changes no invoice: an invoice with
  `billing_reason` `threshold` keeps its lines, its amounts and its status.

**A period open at the upgrade that holds a spend-threshold invoice is
billed in whole at its close, or at an immediate cancel.** The release you
run now bills such a period's sum and count meters only from the end of
that invoice (`billing_period_end`). The new release reads no
spend-threshold invoice: its close, or the final invoice of an immediate
cancel, bills the whole period so far. So the usage that invoice billed is
billed again, and so is a base fee if that invoice carries one (only one
made before v0.9.0 does). After the close, `hardcount-doctor` reports each
such period as `usage_billed_once_per_customer_meter_window`.

Before you upgrade, on the release you run now:

1. List the subscriptions with a spend threshold, in the database shell
   (`docker compose exec postgres psql -U hardcount -d hardcount` on one
   VM). `amount_gte_cents` is the amount threshold, in the currency's minor
   unit; `item_thresholds` counts the item thresholds.

   ```sql
   SET app.bypass_rls = 'on';
   SELECT s.id AS subscription_id, s.tenant_id, s.livemode, s.code,
          s.billing_threshold_amount_gte AS amount_gte_cents,
          (SELECT count(*) FROM subscription_item_thresholds t
           JOIN subscription_items si ON si.id = t.subscription_item_id
           WHERE t.subscription_id = s.id AND si.deleted_at IS NULL) AS item_thresholds
   FROM subscriptions s
   WHERE s.status <> 'canceled'
     AND (s.billing_threshold_amount_gte IS NOT NULL
          OR EXISTS (SELECT 1 FROM subscription_item_thresholds t
                     JOIN subscription_items si ON si.id = t.subscription_item_id
                     WHERE t.subscription_id = s.id AND si.deleted_at IS NULL))
   ORDER BY s.tenant_id, s.id;
   ```

   **You see:** one row for each such subscription, or `(0 rows)`.
2. List the open periods that hold a spend-threshold invoice that is not
   voided:

   ```sql
   SET app.bypass_rls = 'on';
   SELECT s.id AS subscription_id, s.tenant_id, s.livemode, s.code,
          s.current_billing_period_start, s.current_billing_period_end,
          i.id AS invoice_id, i.invoice_number, i.status,
          i.billing_period_end, i.subtotal_cents, i.currency
   FROM subscriptions s
   JOIN invoices i ON i.subscription_id = s.id
   WHERE s.status = 'active'
     AND i.billing_reason = 'threshold'
     AND i.status <> 'voided'
     AND i.billing_period_start >= s.current_billing_period_start
     AND i.billing_period_start < s.current_billing_period_end
   ORDER BY s.tenant_id, s.id, i.billing_period_end;
   ```

   **You see:** one row for each such invoice, or `(0 rows)`. With
   `(0 rows)`, nothing is billed twice: go to step 4.
3. For each row of step 2, do one of:
   - **Remove the thresholds and upgrade after those periods close.**
     Remove each subscription's thresholds: **Edit**, then **Clear
     thresholds**, on the **Spend thresholds** card of its page, or
     `DELETE /v1/subscriptions/{id}/billing-thresholds`. No new
     spend-threshold invoice is then made. Run step 2 again after each
     billing run, and upgrade once it shows `(0 rows)`.
   - **Upgrade, and give the double charge back.** After the period
     closes, issue a credit note on the period's own invoice for what the
     spend-threshold invoice billed (`POST /v1/credit-notes`). If the
     spend-threshold invoice is not paid, you can void it instead, before
     or after the upgrade: the period's own invoice then bills its usage
     once. With this choice the thresholds stay set until the upgrade, so
     one can still be crossed: run step 2 again right after the upgrade
     (the query works on the new release too) and treat each new row the
     same way.
   - A subscription of a customer on a test clock needs neither: the
     upgrade from v0.10.0 deletes every test clock and every customer on
     one (migration 00241).
4. Just before you upgrade, run step 2 again: a threshold crossed in the
   meantime adds a row. Then take the backup (step 2 of
   [Before you upgrade](#before-you-upgrade)) and upgrade as the rest of
   this page says.

A subscription in step 1 that has no spend-threshold invoice in its open
period is billed as before: the period's usage on the period's own invoice.
When its spend reaches the amount, no early invoice is made and no
`subscription.threshold_crossed` is sent.

Three more things to check for the periods of step 2, and for
spend-threshold invoices of periods already closed:

- **One-off invoices you made for usage flagged `after_close`.** Before the
  upgrade, usage stamped before the end of a paid spend-threshold invoice
  was flagged `after_close` (a held-usage release counted it
  `outside_open_period`), and the docs said to bill it with a one-off
  invoice. After the upgrade the close of such a period bills that usage
  itself. If you made a one-off invoice for it, void it or issue a credit
  note, or the usage is billed twice.
- **Do not void a spend-threshold invoice of a period that closed before
  the upgrade** unless you mean to give that usage away. That period's own
  invoice billed only from the spend-threshold invoice's end, so voiding it
  leaves its usage on no invoice. To bill that usage again, make a one-off
  invoice
  ([late usage](ops/runbook/invoice-timing-late-usage.md#a-period-with-a-threshold-invoice)).
- **A spend-threshold invoice still unpaid at the upgrade** uses credit as
  any one-off invoice does: a credit grant must be valid on the day the
  invoice is collected, not the day it was issued. A grant that expires in
  between no longer waits for that invoice, and a refund of unused credit
  no longer waits for it either.

What an API client loses:

- `PUT` and `DELETE /v1/subscriptions/{id}/billing-thresholds` (now `404`).
- `billing_thresholds` on a subscription, in every answer that carries one
  and in every `subscription.*` webhook payload.
- The `subscription.threshold_crossed` event.
- `pending_threshold_invoice` in the held-usage release answer
  (`POST /v1/usage-events/held/release`).
- The error code `invoice_threshold_cycle_taken`, which no longer occurs.

What else changes:

- Usage stamped before the end of a paid spend-threshold invoice of the
  open period is no longer flagged `after_close`, and a held-usage release
  counts it `in_open_period`: the period's close bills it.
- In the dashboard, the **Spend thresholds** card is gone from a
  subscription's page.
- In a subscription's activity, a threshold set, removed, crossed or
  deferred by an earlier release keeps its line. "Spend threshold crossed"
  names the invoice by the number its row recorded, without a link.

Run one version at a time for this upgrade. A copy of the previous version
that keeps running fails on every subscription it reads: the migration drops
`subscriptions.billing_threshold_amount_gte`, which it reads.

## Upgrade on one VM

These steps follow [Production on one VM](production-one-vm.md), with
Hardcount in `/opt/hardcount`. Database changes run by themselves as the new
release starts. This example moves to `v0.16.1`.

1. Do the three steps in [Before you upgrade](#before-you-upgrade). If you
   came from [Before you upgrade to v0.16.0](#before-you-upgrade-to-v0160),
   which had you take the backup with every copy stopped, don't take it
   again.
2. Get the new release's files and point `.env` at its images.

   ```bash
   HARDCOUNT_VERSION=v0.16.1
   cd /opt/hardcount
   git fetch --tags
   git checkout "$HARDCOUNT_VERSION"
   cd deploy/compose
   # -i.bak, then rm: the same line works with the sed of Linux and of macOS.
   sed -i.bak "s|^HARDCOUNT_IMAGE=.*|HARDCOUNT_IMAGE=ghcr.io/gethardcount/hardcount:${HARDCOUNT_VERSION}|; s|^HARDCOUNT_DASHBOARD_IMAGE=.*|HARDCOUNT_DASHBOARD_IMAGE=ghcr.io/gethardcount/hardcount-dashboard:${HARDCOUNT_VERSION}|" .env && rm .env.bak
   ```

   **You see:** `HEAD is now at …` from git.

   If git instead says `Your local changes to the following files would be
   overwritten by checkout`, it did not check out the release. You edited a
   file the release changes, often `docker-compose.yml`. Copy your edits into
   `docker-compose.override.yml`
   ([how](settings.md#your-own-changes-the-override-file)), undo them with
   `git -C /opt/hardcount checkout -- <each file git named>`, and run this
   step again.

3. Pull the new images and see what the upgrade will change.

   ```bash
   docker compose pull
   docker compose run --rm -T hardcount-api migrate status </dev/null
   ```

   **You see:** a few `Container … Running` lines, then the plan. It lists
   the migrations to apply, or says `up to date, nothing to apply`.

4. Start the new images. `--remove-orphans` removes every container of this
   Compose project that is not Hardcount's, including the Redis container v0.15.0
   and earlier used. If you run others in a folder of the same name, `compose`,
   leave it out
   ([how to remove only Redis](#redis-is-gone-and-so-are-the-limits-on-api-calls)).

   ```bash
   docker compose up -d --remove-orphans
   docker compose exec hardcount-api /usr/local/bin/hardcount version
   ```

   **You see:** `hardcount v0.16.1`, and
   `curl -fsS http://localhost:8080/health/ready` answers `"status":"ok"`
   again.

## Upgrade two or more copies

With `RUN_MIGRATIONS_ON_BOOT=true`, several copies can start at once: they
take turns through a Postgres lock, and each one applies only what is still
missing. A waiting copy gives up after 30 minutes and is restarted. Taking
turns does not protect old copies that are still running against the
upgraded database. So the release notes decide the order:

- **A release whose notes say it has migrations:** stop every old copy, run
  `hardcount migrate` once (or start one new copy with
  `RUN_MIGRATIONS_ON_BOOT=true`), then start the other new copies.
- **A release with no migrations:** upgrade one copy at a time.

With `RUN_MIGRATIONS_ON_BOOT=false`, the default outside Compose, run
`hardcount migrate` before you start a new release: Hardcount refuses to
start while a migration is missing. The setup for several copies is in
[Run two or more copies](ops/high-availability.md).

## If the upgrade stops

A migration that fails is undone, so nothing needs repair by hand. An index
build is not undone: it runs without a transaction and can leave the index
INVALID. Running the upgrade again drops it and builds it again. Hardcount does
not start, and the error names the cause.

On one VM, `docker compose logs --tail 20 hardcount-api` shows the error.
Compose keeps starting the API again, and each start tries the upgrade
again, so stop it while you find the cause:

```bash
docker compose stop hardcount-api
```

Then follow [A database upgrade stopped](ops/runbook/migration-failed-midway.md).
If the error says `waited 5s for a table lock`, something held a lock on a
table the upgrade changes, often a long-running query: see
[It waited 5s for a table lock](ops/runbook/migration-failed-midway.md#it-waited-5s-for-a-table-lock).
When the cause is fixed, start the API again:

```bash
docker compose up -d hardcount-api
```

## Going back

Whether you need the backup depends on the release you go back to. Read the
notes of every release after it, up to the one you run now. If any of them has
a migration, restore the backup. From v0.16.1, going back to v0.16.0 needs no
restore; going back to v0.15.0 does.

### When no release in between had a migration

The database is the same, so nothing is restored and nothing is lost: put the
old version back in `.env` and start it. From v0.16.1 to v0.16.0, on one VM:

```bash
HARDCOUNT_VERSION=v0.16.0
cd /opt/hardcount
git checkout "$HARDCOUNT_VERSION"
cd deploy/compose
sed -i.bak "s|^HARDCOUNT_IMAGE=.*|HARDCOUNT_IMAGE=ghcr.io/gethardcount/hardcount:${HARDCOUNT_VERSION}|; s|^HARDCOUNT_DASHBOARD_IMAGE=.*|HARDCOUNT_DASHBOARD_IMAGE=ghcr.io/gethardcount/hardcount-dashboard:${HARDCOUNT_VERSION}|" .env && rm .env.bak
docker compose run --rm -T hardcount-api migrate status </dev/null \
  | grep "up to date, nothing to apply" \
  && docker compose up -d \
  && docker compose exec hardcount-api /usr/local/bin/hardcount version
```

**You see:** `state:        up to date, nothing to apply`, then
`hardcount v0.16.0`.

The old version starts only after the first of these lines. If that line is
missing, the old version was not started. Run
`docker compose run --rm hardcount-api migrate status` to see why. If its state
is `ahead`, a migration ran: go back as below.

If the version is not `v0.16.0`, your terminal still holds the newer release's
`HARDCOUNT_IMAGE`: open a new terminal and run the block again. If git refuses
with `Your local changes … would be overwritten`, set your edits aside as step 2
of [Upgrade on one VM](#upgrade-on-one-vm) says, and run the block again.

### When one of them had a migration

Restore the backup you took before the upgrade. Never roll the
database back with `hardcount migrate rollback`: it runs only with
`APP_ENV=local`, because it loses data the newer release wrote. Without a
backup, a database upgrade cannot be undone.

**A restore loses everything written after the backup.** The old release
kept running after the backup, and the new one ran after the upgrade. The
restore removes what both wrote: usage events your app sent, invoices
Hardcount built and charged, payments and refunds, and changes made in the
dashboard or through the API. The longer the new release runs, the more a
restore loses.

On one VM:

1. Stop the API, so nothing more is written.

   ```bash
   cd /opt/hardcount/deploy/compose
   docker compose stop hardcount-api
   ```

   **You see:** a `Container … Stopped` line.

2. Find the backup you took before the upgrade. Its name holds the time it
   started, in UTC. Use that file, not a newer nightly backup: a backup taken
   after the upgrade already holds the new release's changes.

   ```bash
   ls -l /var/backups/hardcount/
   ```

   **You see:** files such as `hardcount_20261019_143000.dump`, a backup
   started at 14:30:00 UTC on 19 October 2026.

3. Empty the database and restore the backup into it. `dropdb` deletes the
   database Hardcount runs on, so check first that step 2 found the right file. Use your
   backup's file name in the last line. Keep the parentheses: they stop your
   terminal from holding the settings in `.env`, which would win over the
   change step 4 makes there.

   ```bash
   (
   set -a; . ./.env; set +a
   docker compose exec -T postgres dropdb -U hardcount hardcount
   docker compose exec -T postgres createdb -U hardcount hardcount
   docker run --rm \
     --network "container:$(docker compose ps -q postgres)" \
     -v /opt/hardcount/scripts:/scripts:ro \
     -v /var/backups/hardcount:/var/backups/hardcount:ro \
     -e DATABASE_URL="postgres://hardcount:${POSTGRES_PASSWORD}@localhost:5432/hardcount?sslmode=disable" \
     -e HARDCOUNT_RESTORE_CONFIRM=yes \
     postgres:16 bash /scripts/restore.sh /var/backups/hardcount/hardcount_20261019_143000.dump
   )
   ```

   **You see:** `All critical tables present.`, a "Restore Summary" block
   whose `Migration:` line is the backup's newest migration, such as `317`
   for v0.15.0, and
   `Restore complete.` The limited database user keeps its access. The backup
   carries its access rights, including the rights to tables that a later
   upgrade creates.

4. Put back the old release, catch the database up with Stripe, and start
   the release. The restore marked the database as restored and paused
   billing, so the old release will not start until the catch-up has run.
   - Put back the old release's files and images, and see its plan. This
     example goes back to `v0.15.0`.

     ```bash
     HARDCOUNT_VERSION=v0.15.0
     cd /opt/hardcount
     git checkout "$HARDCOUNT_VERSION"
     cd deploy/compose
     sed -i.bak "s|^HARDCOUNT_IMAGE=.*|HARDCOUNT_IMAGE=ghcr.io/gethardcount/hardcount:${HARDCOUNT_VERSION}|; s|^HARDCOUNT_DASHBOARD_IMAGE=.*|HARDCOUNT_DASHBOARD_IMAGE=ghcr.io/gethardcount/hardcount-dashboard:${HARDCOUNT_VERSION}|" .env && rm .env.bak
     docker compose run --rm hardcount-api migrate status
     ```

     **You see:** `state:        up to date, nothing to apply`. If it says
     `behind`, do not go on: this is still the newer release, and it would
     upgrade the restored database again. Your terminal still holds the newer
     release's `HARDCOUNT_IMAGE`: open a new terminal and run these again. If git
     refuses with `Your local changes … would be overwritten`, set your
     edits aside as step 2 of [Upgrade on one VM](#upgrade-on-one-vm) says,
     and run these again.
   - Run the checks of
     [Check the restored database](ops/restore.md#check-the-restored-database)
     before the catch-up: they catch a wrong backup before anything writes
     to Stripe.
   - Run the catch-up with the old release, as in
     [Run the catch-up](ops/restore.md#run-the-catch-up), which also lists
     its exit codes:
     `docker compose run --rm hardcount-api restore catch-up`.
     **You see:** `catch-up complete; billing is still paused`. A release
     before v0.13.0, which still retries failed payments (dunning), says
     `billing and dunning are still paused`.

     A release from before the catch-up answers `unknown command: restore`,
     and it does not wait for the marker. For it, remove the marker table in
     the database shell
     (`docker compose exec postgres psql -U hardcount -d hardcount`) with
     `DROP TABLE restore_catchup;`. Then match Hardcount with Stripe as that
     release's own `/opt/hardcount/docs/ops/restore.md` says, from the step
     after its restore, instead of the rest of this page.
   - Decide on the
     [queued emails and webhooks](ops/restore.md#queued-emails-and-webhooks),
     and set the holds of item 3 of
     [Start Hardcount](ops/restore.md#start-hardcount): block the payment
     pages, and hold the calls that charge. Then start the release.

     ```bash
     docker compose up -d
     docker compose exec hardcount-api /usr/local/bin/hardcount version
     ```

     **You see:** `hardcount v0.15.0`, and
     `curl -fsS http://localhost:8080/health/ready` answers
     `"status":"ok"`.

5. Put back what the restore removed, and resume billing. Follow
   [Redo the changes made after the backup](ops/restore.md#redo-the-changes-made-after-the-backup)
   and the sections after it, to the end of that page. If you went back to
   a release before v0.13.0, also resume dunning:

   ```sql
   SELECT leader_unpause('dunning');
   ```

   **You see:** `t`.

With a managed Postgres, stop every copy. Restore the snapshot or the point
in time you noted into the database, and mark it as restored with the old
release's `hardcount restore begin`. A release from before the catch-up has
no such command: follow its own restore page, as step 4 says. Put the old release's image or binary
in place on every copy. Then run that release's `migrate status`, which says
`up to date`, the
[checks of the restored database](ops/restore.md#check-the-restored-database),
and its `hardcount restore catch-up`. Set the holds of
[Start Hardcount](ops/restore.md#start-hardcount), start the old release on
every copy, and do step 5.
How a restore works, and what to check before you start:
[Restore Hardcount](ops/restore.md).

**Next:** [Versioning](versioning.md): what a release may change, and where
it says so.

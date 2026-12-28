# Restore Hardcount

This page brings Hardcount's database back from a backup, after data loss or a lost server. It is for whoever runs Hardcount. Setting up the backups, and testing that they restore, is on [Back up Hardcount](backup-considerations.md).

A restore takes the database back to the moment of the backup, so everything written after it is gone from Hardcount. Stripe still holds the payments, refunds, disputes and saved cards made since. So a restored database is marked, and Hardcount refuses to start on it until `hardcount restore catch-up` has applied what Stripe did since the backup. Billing, the job that makes and charges invoices, stays paused after that. It waits until you have redone the changes made after the backup.

**How to run the commands.** On one VM (the [Docker Compose install](../production-one-vm.md)), run the `docker compose` commands in `/opt/hardcount/deploy/compose`, and the SQL in the database shell: `docker compose exec postgres psql -U hardcount -d hardcount`. Elsewhere, run `hardcount` with the same settings as the server, and the SQL in `psql` as the database owner, the user in `DATABASE_URL`. Keep the `SET app.bypass_rls = 'on';` that starts some blocks. Without it, an owner that is not a superuser, as on a managed database, sees no rows and changes none, with no error ([why](runbook/index.md#before-you-start)).

## The steps in order

1. Stop Hardcount, pick the backup, and get the server ready ([Before you restore](#before-you-restore)).
2. [Restore](#restore) the backup. This marks the database as restored and pauses billing.
3. [Bring the schema up to date](#bring-the-schema-up-to-date).
4. [Check the restored database](#check-the-restored-database), before the catch-up writes to Stripe.
5. [Run the catch-up](#run-the-catch-up), and acknowledge what it lists.
6. [Start Hardcount](#start-hardcount), with the payment pages blocked and the calls that charge held.
7. [Redo the changes made after the backup](#redo-the-changes-made-after-the-backup), and [handle what the catch-up listed](#handle-what-the-catch-up-listed).
8. [Resume billing](#resume-billing).

A backup more than 26 days old cannot be caught up. The catch-up reads Stripe's events from 3 days before the backup, and Stripe lists events for 30 days, less a day of margin. Follow [Restore a backup older than 26 days](runbook/restore-old-backup.md) in place of step 5.

## Before you restore

**Restoring a snapshot or a point in time** (a managed Postgres, pgbackrest or WAL-G)? Do items 1 and 2, then go to [From a snapshot or point in time](#from-a-snapshot-or-point-in-time). **Restoring a dump?** Do every item that applies.

**Use v0.10.0 or later.** v0.9.3 and earlier have no `hardcount restore`: their `scripts/restore.sh` does not mark the database, and their image answers `unknown command: restore`. If your install runs one of them, take a newer release first. On one VM, get its files and images as in step 2 of [Upgrade on one VM](../upgrades.md#upgrade-on-one-vm), without starting it. Elsewhere, put its image or binary in place. [Bring the schema up to date](#bring-the-schema-up-to-date) then migrates the restored database to that release.

1. **Stop every copy of Hardcount.** On one VM, run `docker compose stop hardcount-api`. Elsewhere, scale every copy to zero. Hardcount checks the restore mark only when it starts, so a copy still running would keep charging. You block the payment pages and hold your app's calls later, before Hardcount starts again ([Start Hardcount](#start-hardcount)).
2. **Pick the backup.** A backup made by Velox, Hardcount's name before v0.9.0, cannot be restored ([Coming from Velox](../upgrades.md#coming-from-velox)).
   - **A dump:** pick the newest dump from before the data loss. `latest.dump` may already hold the damage. List them with `sudo ls -l /var/backups/hardcount/`. A dump's name holds the time it started, in UTC: `hardcount_20261019_030000.dump` started at 03:00:00 UTC on 19 October 2026. On one VM, stop the nightly backup until the restore is done: `sudo mv /etc/cron.d/hardcount-backup ~/`.
   - **A snapshot or a point in time:** note its time.
3. **On a new VM, set up the old install first.** Do step 1 of [Install a pinned release](../production-one-vm.md#1-install-a-pinned-release), with the release that your saved `.env` names in `HARDCOUNT_IMAGE`. If it names v0.9.3 or earlier, use a newer release instead (see above). Copy your saved `.env` in place of `.env.example`, and skip step 2: the saved file holds the passwords and keys. With a newer release, point `HARDCOUNT_IMAGE` and `HARDCOUNT_DASHBOARD_IMAGE` in it at that release. Then start only the database, which Compose creates empty, with the limited user:

   ```bash
   chmod 600 .env
   docker compose up -d postgres
   ```

   **You see:** a `Container … Started` line. Skip items 4 to 7. Create `/var/backups/hardcount` as in [section 7](../production-one-vm.md#7-back-up-every-night), and copy the dump into it. Set up HTTPS as in [section 3](../production-one-vm.md#3-add-https-with-caddy).

   If you already started Compose with a new `.env`, keep its passwords, which match the database Compose made. Copy only `HARDCOUNT_ENCRYPTION_KEY` into it from the saved one, and do item 5.
4. **On a new server, use the old install's key.** Set `HARDCOUNT_ENCRYPTION_KEY` to the value the backup's install used, from your secrets store. No other key can read the encrypted columns, such as customer details and each account's Stripe keys ([why](backup-considerations.md#1-keep-the-encryption-key)). With a wrong one, the catch-up and every request that reads them fail, and the logs show `decrypt`.
5. **Restore into an empty database.** The script cannot remove a table that the backup does not hold, and such a table can stop the restore or a later upgrade. To empty the database, delete it and create it again as its owner. On one VM:

   ```bash
   docker compose exec -T postgres dropdb -U hardcount hardcount </dev/null
   docker compose exec -T postgres createdb -U hardcount hardcount </dev/null
   ```

   **You see:** no output. To keep the old database for a later look, rename it instead of deleting it. Replace the first line with `docker compose exec -T postgres psql -U hardcount -d postgres -c 'ALTER DATABASE hardcount RENAME TO hardcount_old' </dev/null`.

   Elsewhere, run the same `dropdb` and `createdb` as the owner. Or create a new database as the owner, and change the database name in `DATABASE_URL` and `APP_DATABASE_URL` to it.
6. **On a new Postgres server, create the limited user.** The limited user, `hardcount_app`, is the user that Hardcount's requests run as, so that Row-Level Security applies to them ([Postgres requirements](postgres-requirements.md)). Users belong to the server, so a backup cannot carry them, and the script stops without this one. Run this as the server's admin user (`psql "<admin URL>"`), with the password that `APP_DATABASE_URL` holds. The second line sets the timeout that [Postgres requirements](postgres-requirements.md#timeouts-on-the-limited-user) calls required.

   ```sql
   CREATE ROLE hardcount_app LOGIN PASSWORD '<the password in APP_DATABASE_URL>';
   ALTER ROLE hardcount_app SET idle_in_transaction_session_timeout = '30s';
   ```

   **You see:** `CREATE ROLE`, then `ALTER ROLE`.
7. **Use tools that match the server.** On one VM, skip this item: the restore command below runs Postgres 16 tools. Elsewhere, see the server's version with `psql "$DATABASE_URL" -tAc 'SHOW server_version'`.
   - `pg_restore` must not be newer than the server, or the script stops. Run a matching one in a container, with the server's major version in place of `16`: `export PG_RESTORE="docker run --rm -i --network host postgres:16-alpine pg_restore"`. Without `export`, the script does not see it.
   - `psql` must be at least as recent as `pg_restore`. An older one stops at `invalid command \restrict`, and nothing changes.

## Restore

### From a dump

`scripts/restore.sh` restores the dump in one transaction: either all of it is restored, or nothing changes. The same transaction marks the database as restored and pauses billing. It needs `pg_restore` and `psql` on the machine that runs it.

1. Run it against the target database. Put your file's name in the last line.

   ```bash
   DATABASE_URL="postgres://hardcount:PASSWORD@db-host:5432/hardcount?sslmode=require" \
     ./scripts/restore.sh /var/backups/hardcount/hardcount_20261019_030000.dump
   ```

   On one VM, the database has no port open on the VM. So run the script in a Postgres container next to it:

   ```bash
   (
   set -a; . ./.env; set +a
   docker run --rm -i \
     --network "container:$(docker compose ps -q postgres)" \
     -v /opt/hardcount/scripts:/scripts:ro \
     -v /var/backups/hardcount:/var/backups/hardcount:ro \
     -e DATABASE_URL="postgres://hardcount:${POSTGRES_PASSWORD}@localhost:5432/hardcount?sslmode=disable" \
     postgres:16 bash /scripts/restore.sh /var/backups/hardcount/hardcount_20261019_030000.dump
   )
   ```

   **You see:** a warning box with the `Target` database and the `Source` file, then `Type 'yes' to proceed:`. Check both, then type `yes`.

2. Wait for it to finish.

   **You see:** `All critical tables present.`, a "Restore Summary" block, and `Restore complete. Hardcount will not start until you run 'hardcount restore catch-up'.`

   If it stops, its exit code says what to do:
   - `1`: nothing changed. The `FATAL` line names the setting or the file to fix. Fix it, and run the script again.
   - `2`: the restore was rolled back, and nothing changed. The `psql` lines above it name the error. The cause is usually a database that is not empty (item 5) or a `psql` older than `pg_restore` (item 7). Fix it, and run the script again.
   - `3`: the restore finished, but a critical table is missing. Do not go on. Restore an earlier dump into an empty database.

### From a snapshot or point in time

Restore with your provider's or your tool's own restore command. If it made a new instance, change `DATABASE_URL` and `APP_DATABASE_URL` to its address. Then, before anything else, mark the database as restored. On one VM, run `docker compose run --rm hardcount-api restore begin`; elsewhere, `hardcount restore begin`.

**You see:** `Marked as restored at … by hardcount restore begin.`, the anchor line, and `Billing is paused. Hardcount will not start until you run 'hardcount restore catch-up'.` The anchor is the last time the restored data shows Hardcount running, a few seconds before the snapshot.

It refuses, with exit code `2`, when a background job wrote to the database in the last minute: a copy of Hardcount still runs on it. Stop it (item 1), and run `restore begin` again. A copy that ran on the restored database also moved the anchor past the backup: pass the catch-up `--since` with a time three days before the backup. If the restore itself finished less than a minute ago, wait a minute and run it again.

## Bring the schema up to date

Run the `hardcount migrate status` of the release you will start, against the restored database. It reads the database and does not start Hardcount. On one VM:

```bash
docker compose run --rm hardcount-api migrate status
```

**You see:** `state:        up to date, nothing to apply`. Other answers:

- `behind` lists the migrations the release will apply. Apply them now with `hardcount migrate` (on one VM, `docker compose run --rm hardcount-api migrate`). **You see:** `applied <n> migrations: the database is at version <v>`.
- `ahead`: the backup came from a newer release. Install the release the backup came from, or a newer one, and run the check again.
- `no migration record`: the backup was restored without its migration table. Restore it again, with the table, into an empty database. A backup from a release before v0.11.0 gives this answer too: follow this page with v0.11.0, then upgrade ([Coming from a release before v0.11.0](../upgrades.md#coming-from-a-release-before-v0110)). A Velox 0.8.x backup gives this answer too, and a later Velox build gives `made by Velox`: neither can be restored ([Coming from Velox](../upgrades.md#coming-from-velox)).

### A backup with a charge in progress

This applies on the way to v0.11.0, to a backup made by a release before v0.10.0. `hardcount migrate` can stop at migration 00225:

```
Hardcount upgrade stopped: 1 open or written-off invoice(s) have a charge in progress or a parked charge from the previous version.
```

The backup was made by an earlier release while a card charge was being sent (a charge is in progress for minutes; a parked charge lasts about a day). The message tells an upgrade to run the previous version until those charges finish. Do not do that here: on a restored database the previous version would bill on old data, with no catch-up.

Nothing runs on the restored database, so end those charges by hand in the database shell, then run `hardcount migrate` again:

```sql
SET app.bypass_rls = 'on';
UPDATE invoices
SET auto_charge_claimed_until = NULL,
    charge_attempt_seq = charge_attempt_seq + 1,
    payment_status = CASE WHEN payment_status = 'unknown' AND COALESCE(stripe_payment_intent_id, '') = ''
                          THEN 'pending' ELSE payment_status END
WHERE status IN ('finalized', 'uncollectible')
  AND (auto_charge_claimed_until IS NOT NULL
       OR (payment_status = 'unknown' AND COALESCE(stripe_payment_intent_id, '') = ''))
RETURNING id, invoice_number;
```

**You see:** one row for each such invoice. Keep the list. If one of those charges took money, the payment is in Stripe, and [the catch-up](#run-the-catch-up) records it from Stripe's events. Billing stays paused until you resume it, so nothing charges these invoices before then. Before you [resume billing](#resume-billing), look up each invoice on the list in Stripe (search by the invoice's ID), and record a payment that the catch-up did not ([Mark an invoice paid](runbook/manual-interventions.md#mark-an-invoice-paid-offline-payment-received)).

## Check the restored database

Run these checks before the catch-up. They catch a wrong backup, and the catch-up writes to your live Stripe account and lists payments for you to refund.

### Row-Level Security is on

Row-Level Security (RLS) is the Postgres feature that keeps each account's rows apart. This lists the tables where it is off, or where the table's owner can skip it:

```sql
SELECT relname, relrowsecurity, relforcerowsecurity
FROM pg_class
WHERE relnamespace = 'public'::regnamespace AND relkind IN ('r', 'p')
  AND NOT (relrowsecurity AND relforcerowsecurity)
ORDER BY relname;
```

**You see:** no table but these seven, which hold no account data or are read before the account is known: `goose_db_version`, `leader_leases`, `login_throttle`, `password_reset_tokens`, `restore_catchup`, `tenants`, `users`.

Any other table means its rows are not kept apart. Do not start Hardcount. Restore again, into an empty database. If the table is still listed, the backup itself lacks the protection: see [Data leak between accounts suspected](runbook/rls-leak-suspected.md).

### The money tables look right

`tenant_id` is the ID of a Hardcount account.

```sql
SET app.bypass_rls = 'on';
SELECT max(created_at) AS newest_change FROM audit_log;
SELECT tenant_id, count(*) FROM invoices GROUP BY tenant_id;
SELECT tenant_id, count(*) FROM credit_notes GROUP BY tenant_id;
SELECT tenant_id, currency, sum(total_amount_cents) FROM invoices
  WHERE status = 'paid' AND livemode AND created_at >= now() - interval '90 days'
  GROUP BY tenant_id, currency;
```

**You see:** `newest_change`, the time of the newest row in the audit log, a little before the backup time on an install in use. Then a row for each account, and each account's paid totals of the last 90 days in live mode, per currency. Hardcount keeps no copy of these numbers outside the database. They stop at the backup time, so compare them with the old database if you kept it, your accounting, or Stripe's payments for the same days up to the backup time. If `newest_change` is much older than the backup time, or an account is missing, you restored the wrong file or the wrong point in time. Restore again before you run the catch-up.

## Run the catch-up

First note the database's time, `SELECT now();`, for [Queued emails and webhooks](#queued-emails-and-webhooks). Then run the catch-up. On one VM:

```bash
docker compose run --rm hardcount-api restore catch-up
```

Elsewhere, run `hardcount restore catch-up` with the server's settings, which include the database URLs and `HARDCOUNT_ENCRYPTION_KEY`. For each Hardcount account and mode with Stripe keys, it:

1. closes Hardcount's open payment pages at Stripe, so no payment can arrive after the next step;
2. reads every Stripe payment, refund, dispute and saved card from 72 hours before the anchor, and applies them, oldest first, as Stripe's webhooks would have;
3. lists what it must not apply. That is a payment whose invoice the restore lost or left as a draft, a refund that would refund or reverse tax a second time, and an event it could not apply.

**You see:** the anchor and the time it read events from, a line for each account, such as `hc_ten_… live: payment pages closed 1; events 37 (…): applied 12, already recorded 23, not this account's 2, held with a listed payment or refund 0`, and then `catch-up complete; billing is still paused`. `applied` also counts events that change nothing: a refund or dispute of a payment, or a card of a customer, that Hardcount does not have. Hardcount can start now.

If it stops, its exit code says what to do. Running it again is safe: an event already applied is not applied twice.

| Exit | What it means | Do |
|---|---|---|
| `1` | A temporary error, such as Stripe or the database not answering. The `stopped:` line names it, or else the last error line. | Run it again. If the same line comes back, a rerun will not fix it. `decrypt` means a wrong `HARDCOUNT_ENCRYPTION_KEY` (item 4 of [Before you restore](#before-you-restore)). For anything else, do not start Hardcount, and ask in [Hardcount's GitHub issues](https://github.com/gethardcount/hardcount/issues), with that line. |
| `2` | It did not start. The message says why. | Fix what it names: a database not marked as restored needs `restore begin`, and a schema behind needs `migrate`. A `--stripe-key` for an account the database does not hold needs the right tenant ID. A backup more than 26 days old needs [Restore a backup older than 26 days](runbook/restore-old-backup.md). |
| `3` | It listed payments, refunds or events, under three headings. | Acknowledge each now, as below. You handle them at step 7, once Hardcount runs and while billing is still paused. |
| `4` | A live key does not work: Stripe refused it, for example one rolled since the backup, or it is a test-mode key. | Run it again with the account's current live secret key, as below. If you cannot get one, see **An account you cannot get a working live key for**, below. |

Test-mode accounts never stop it: their problems are reported only.

**Acknowledge what it listed (exit `3`).** Copy the lines under the three headings first: you need them at step 7. Then:

1. Refund now, in the Stripe Dashboard, each listed payment you will give back rather than keep as credit ([how to choose](#payments-whose-invoice-the-restore-lost)). Its refund is then held with it and recorded with it.
2. For an event listed as `failed:`, run the catch-up again first: one that failed for a moment applies then. A `payment_intent.succeeded` that fails on every run is a payment Hardcount did not record: handle it as a listed payment before you acknowledge it.
3. Run it again with `--acknowledge` and the id of each listed payment (`pi_…`), refund (`re_…`) and event (`evt_…`), such as `restore catch-up --acknowledge pi_… --acknowledge re_…`. Pass the same `--stripe-key` flags as before, if you used any. An acknowledged payment or refund is recorded with no change. An acknowledged event is tried once more, and recorded without being applied only if it fails again.

**You see:** each listed line ends with `acknowledged`, then `catch-up complete; billing is still paused`.

**A key for this run only.** `--stripe-key <account>:<live|test>=@<file>` reads a Stripe secret key of that mode from a file, and uses it for this run without saving it. Use it for exit `4`, and for an account that connected Stripe, or changed its key, after the backup. The catch-up reads only the accounts the restored database has keys for, and says nothing of the others.

- `<account>` is the Hardcount account's ID, `hc_ten_…`, not Stripe's `acct_…`. List them with `SELECT id, name FROM tenants;`.
- To find the accounts that connected Stripe or changed its keys after the backup, look in the old database's audit log, if you kept it: `SET app.bypass_rls = 'on'; SELECT tenant_id, created_at, metadata FROM audit_log WHERE resource_type = 'stripe_credentials' AND created_at >= '2026-10-19 03:00:00+00';`, with your backup time. Otherwise, compare the accounts the catch-up printed with the Stripe accounts you know your Hardcount accounts use.

On one VM, the file must be readable inside the container:

```bash
read -rs STRIPE_KEY   # paste the key, then press Enter
printf '%s' "$STRIPE_KEY" | sudo install -m 400 -o 65532 /dev/stdin /opt/hardcount/stripe-key
unset STRIPE_KEY
docker compose run --rm -v /opt/hardcount/stripe-key:/stripe-key:ro hardcount-api \
  restore catch-up --stripe-key hc_ten_…:live=@/stripe-key
```

The key is never saved, so pass the same `-v` and `--stripe-key` on every later run, including the runs with `--acknowledge`. Delete the file only after the run that exits `0`: `sudo rm /opt/hardcount/stripe-key`. Hardcount itself still holds the old key, or none: [Start Hardcount](#start-hardcount) has you save the current one.

**An account you cannot get a working live key for,** such as one whose Stripe account is closed, makes every run exit `4`. To go on without it, delete its live Stripe connection in the database shell, and run the catch-up again:

```sql
SET app.bypass_rls = 'on';
DELETE FROM stripe_provider_credentials WHERE tenant_id = 'hc_ten_…' AND livemode;
```

**You see:** `DELETE 1`. The catch-up then skips the account, and Hardcount cannot charge its customers until it connects Stripe again. Match that account with Stripe by hand, as in steps 2 to 5 of [Restore a backup older than 26 days](runbook/restore-old-backup.md#fix), once you or the account's owner can open its Stripe account.

**Never run the catch-up on a copy of your live database,** such as a restore you test. It writes to your live Stripe account: it closes your customers' open payment pages, and the events it applies set customers' default cards and reverse tax in Stripe Tax ([starting a copy](backup-considerations.md#4-run-the-restore-drill)).

## Start Hardcount

1. **If Hardcount's address changed, point Stripe at the new one.** In each Stripe account, open Hardcount's endpoint in the **Webhooks** tab of Workbench, and change the address part of its URL. Keep the path, `/v1/webhooks/stripe/<id>`. Or point the old name at the new server in DNS.
2. **Decide on the [queued emails and webhooks](#queued-emails-and-webhooks)** before you start: they go out when Hardcount starts.
3. **Hold what can charge a card,** until step 3 of [Redo the changes made after the backup](#redo-the-changes-made-after-the-backup) ends the holds. Hardcount takes payments as soon as it starts, and the restored invoices do not yet show the voids and payments made after the backup, or the credit for a listed payment. A customer who paid by bank transfer after the backup could pay the same invoice again by card.
   - **Block the payment pages,** the paths that start with `/v1/public/`, at your proxy. The pay links in queued emails lead there too. With the one-VM Caddy, add `respond /v1/public/* 503` inside the site block of `/etc/caddy/Caddyfile`, above `reverse_proxy`, and run `sudo systemctl reload caddy`.
   - **Hold your app's calls that charge or refund.** These are a billing run (`POST /v1/billing/run`), finalizing an invoice or collecting its payment (`POST /v1/invoices/{id}/collect`), and credit notes. Usage events can go on.
   - **Keep your team out of the dashboard.** Only the person doing this restore uses it, for the steps of this page. Its buttons, such as **Charge now**, **Collect payment** and **Finalize**, charge cards.
4. **Start it.** On one VM:

   ```bash
   docker compose up -d
   timeout 120 bash -c 'until curl -fsS http://localhost:8080/health/ready; do sleep 2; done'
   ```

   Elsewhere, use your Hardcount address followed by `/health/ready`.

   **You see:** perhaps a few `502` lines while it starts, then `"status":"ok"`. Billing is still paused: `SELECT role, paused_by FROM leader_status WHERE role = 'billing';` shows `restore`.
5. **Save each key you gave the catch-up with `--stripe-key`.** Hardcount still holds the account's old key, or none, so its charges fail. In that account's dashboard, open **Settings → Payments** and save the current keys. An account that connected Stripe after the backup has no connection in the restored database: connect it again as in [Connect Stripe](../production-one-vm.md#6-connect-stripe). That gives its webhook a new address, so change its endpoint in Stripe too.

### Queued emails and webhooks

Hardcount queues outgoing emails and webhooks in two tables, `email_outbox` and `webhook_outbox`, and sends every `pending` row once it runs. A row the backup holds may have been sent already after the backup, so the customer or your endpoint gets it twice. The catch-up queues the receipts and webhooks of the payments it applied, and the old server may have sent those too.

The safe default: leave the rows `pending`, and accept a few duplicates. Webhook receivers should already handle the same event twice. To skip the rows the backup holds instead, follow [Skip the emails and webhooks queued before a restore](runbook/manual-interventions.md#skip-the-emails-and-webhooks-queued-before-a-restore), with the time you noted before the catch-up, before you start Hardcount.

## Redo the changes made after the backup

The restore removed every change made after the backup time.

**Numbers given out after the backup are given out again.** The invoices and credit notes made after the backup are gone, and the counters that number them went back with the backup. So the next invoice takes the number after the backup's last one, also a top-up the catch-up issues: a number a customer already received can be issued again on a different invoice. Stripe keeps the payments of the lost invoices, and the catch-up lists them ([Payments whose invoice the restore lost](#payments-whose-invoice-the-restore-lost)). To keep new numbers apart from the ones sent, change **Invoice prefix** and **Credit note prefix** under **Settings → Invoicing** before you make anything again.

Make the changes again while billing is paused, in this order:

1. **First, what stops a payment:** an invoice voided or marked paid outside Stripe after the backup. Until you redo it, its payment link takes payment again. If you kept the old database, the audit log query in step 5 finds them.
2. **What the catch-up listed:** handle each line you copied, as [Handle what the catch-up listed](#handle-what-the-catch-up-listed) says. Creating a subscription or an invoice again bills it, so a listed payment's credit must exist before your app or your team repeats anything for its customer.
3. **End the holds** of [Start Hardcount](#start-hardcount). Unblock the payment pages (with the one-VM Caddy, remove the `respond` line and reload Caddy), let your app make its calls again, and let your team back into the dashboard. Customers can then use the card links you sent.
4. **Your app's calls.** Have your app send again every usage event it sent after the backup time, with the same `idempotency_key`: Hardcount counts each key once, and an event that is not sent again is not billed. Then have it repeat its other calls. The IDs it saved for objects created after the backup no longer exist.
5. **Dashboard changes.** If you kept the old database (item 5 of [Before you restore](#before-you-restore)), its audit log lists them. Run this in it, with your backup time:

   ```sql
   SET app.bypass_rls = 'on';
   SELECT created_at, actor_type, action, resource_type, resource_id FROM audit_log
   WHERE created_at >= '2026-10-19 03:00:00+00' ORDER BY created_at;
   ```

## Handle what the catch-up listed

Do this for each line you copied, at step 2 of [Redo the changes made after the backup](#redo-the-changes-made-after-the-backup), before the holds end. Amounts are in the currency's smallest unit, such as cents.

### Payments whose invoice the restore lost

Each line names a payment Stripe took after the backup whose invoice the restore lost (`not in the database`) or left as a draft (`still a draft`). When billing resumes, it builds a lost subscription invoice again, and the customer owes it a second time. An invoice you made is not built again, but making or finalizing it again charges the card a second time. A subscription invoice is paid from the customer's credit, so for one built again that is where the money goes. Credit does not pay an invoice you made.

A top-up (an invoice that sells prepaid credit) is different. One the restore kept is not listed: the catch-up applies its payment, which issues it and grants its credit. Its payment is listed only when the restore lost the top-up itself, made after the backup. Billing never builds a top-up again, so nothing charges that customer a second time.

1. **Find what is left of the payment.** Open it in the Stripe Dashboard (search for its `pi_…`). What is left is its amount less its refunds. Nothing is left while a dispute on it is open, or after you lost one.
2. **Make sure the customer exists.** The line names the Hardcount customer, `hc_cus_…`. If the restore lost the customer too, create it again first, as your app or team did after the backup. Its saved card stays on the old Stripe customer: send it a new card link (**Add payment method** on its page, then **Send email**).
3. **Keep the money as credit,** if you did not refund it before you acknowledged it. Grant the customer credit for what is left, in the payment's currency, with the payment's `pi_…` in the description: **Grant credit** on the customer's page, or `POST /v1/credits/grant` ([Adding credit](../concepts/credits.md#adding-credit)). The subscription invoice billing builds again is paid from it. An invoice you make again is charged to the card, not paid from credit: for a lost invoice you made, keep the credit for the customer's usage and do not make the invoice again, or refund the payment first. If you refunded it, that invoice is collected as usual.

   For a lost top-up (its payment's description in Stripe reads `Prepaid credit`), grant the credit the top-up sold, as your app or team made it, which can be more than the amount paid, and with the expiry it sold. If part of the payment was refunded, grant the same share less.

A refund event of a listed payment that reaches Hardcount after you acknowledged it finds no invoice. Stripe sends it again for up to three days, and the logs show `webhook processing failed` with `no invoice holds it yet`. For a later update of a refund held with the payment, that is expected, and safe to ignore.

A new refund or a dispute of a listed payment, made after you granted its credit, is not safe to ignore: the customer would have both the credit and the money. Stripe emails you about a dispute. Remove that much of the credit with a negative adjustment, `POST /v1/credits/adjust` ([Adding credit](../concepts/credits.md#adding-credit)). If you win the dispute, grant it again.

### Refunds not applied

Each line names a refund made after the backup, of a payment the restored database holds. Hardcount made it for a credit note the restore lost, or someone made it in Stripe on an invoice reported to Stripe Tax. The invoice shows that money as refundable again: until you have handled the refund, make no other refund of its invoice. Handle each as [Refunds a restore's catch-up did not apply](runbook/restore-listed-refunds.md) says. Where that page has you record it in your own books only, the invoice keeps showing the amount as refundable.

### Events not applied

- **`customer hc_cus_… is not in the database`:** a card saved after the backup by a customer the restore lost, with no listed payment to hold it. Once you have created the customer again, send it a card link: **Add payment method** on its page, then **Send email**.
- **`failed: …`:** the error says why. An event acknowledged after it failed again was recorded without being applied. Do by hand what it would have done, by its type:
  - `payment_intent.payment_failed`: nothing. No money moved.
  - `checkout.session.completed`, `setup_intent.succeeded`: a card was saved. Send the customer a card link: **Add payment method** on its page, then **Send email**.
  - `refund.created`, `refund.updated`, `refund.failed`, `charge.refund.updated`: if the refund's metadata has `hardcount_cn_id`, follow [Refunds a restore's catch-up did not apply](runbook/restore-listed-refunds.md#fix). Otherwise follow [A refund made in Stripe](runbook/refund-made-in-stripe.md).
  - `charge.dispute.created`, `charge.dispute.updated`, `charge.dispute.closed`: on a top-up, do not acknowledge it. Fix the cause and run the catch-up again until it applies, since the loss revokes the top-up's credit. If you have acknowledged it, remove the credit by hand, as [A top-up's loss is not recorded](runbook/card-disputes.md#a-top-ups-loss-is-not-recorded) says. On any other invoice, see [Card disputes](runbook/card-disputes.md).

## Resume billing

1. **Resume billing.** If it was paused before the backup for another reason, leave it paused until you know why someone paused it.

   ```sql
   SELECT leader_unpause('billing');
   ```

   **You see:** `t`.
2. **Wait for its first run to end.** It runs at once if its last run in the backup is older than its interval ([When invoices are made](../api/timing-and-limits.md#when-invoices-are-made)), and otherwise when the interval ends. Then count the live subscriptions still past their billing date:

   ```sql
   SET app.bypass_rls = 'on';
   SELECT role, last_tick_age_s FROM leader_status WHERE role = 'billing';
   SELECT count(*) AS due, min(current_billing_period_end) AS oldest
   FROM subscriptions
   WHERE livemode AND status = 'active'
     AND current_billing_period_end <= now() - interval '1 hour';
   ```

   **You see:** `last_tick_age_s` starts again from a few seconds when the run ends, and `due` falls to 0. `1 hour` is the default invoice grace, `INVOICE_GRACE_PERIOD`: use your value if you set one. A subscription whose billing fails stays counted: see [Subscriptions whose billing is failing](runbook/billing-failing.md). If nothing changes, see [A background job is stuck](runbook/background-job-stuck.md).

3. **Turn the nightly backup on again**, if you turned it off: `sudo mv ~/hardcount-backup /etc/cron.d/`.

**Next:** [Health checks, alerts and logs](runbook/monitoring.md).

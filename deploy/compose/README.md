# The Docker Compose stack

This folder runs Hardcount on one machine: Postgres, the Hardcount API, the dashboard, and nginx in front of them.

- **Try it on your own computer:** run `./quickstart.sh` here. It uses the published images and local mode (`APP_ENV=local`), so sign-in works at `http://localhost:8080` in every browser. It listens only on this machine (`127.0.0.1`), and takes its settings only from the `.env` it writes, not from your shell. It refuses to run here once you have made an `.env` by hand for a server. Every quick start uses the Compose project `hardcount-quickstart`, so it also refuses while a quick start in another folder has that project. Walkthrough: [quick start](../../docs/quick-start.md).
- **Install it on a server:** follow [Production on one VM](../../docs/production-one-vm.md). It installs a pinned release, then adds HTTPS, email, Stripe, nightly backups and a go-live checklist.

## Build from source instead

Production on one VM runs the published release images, set by `HARDCOUNT_IMAGE` and `HARDCOUNT_DASHBOARD_IMAGE` in `.env`. Leave those two lines out, and `docker compose up -d` builds both images from your checkout. The first build takes a few minutes. Everything else is the same.

To upgrade a stack built from source, run these in `deploy/compose`. This example moves to `v0.16.1`.

A Velox install (Hardcount's name before v0.9.0) cannot be upgraded: see [Coming from Velox](../../docs/upgrades.md#coming-from-velox).

1. Take a backup. [Production on one VM, step 7](../../docs/production-one-vm.md#7-back-up-every-night) sets up this command. If your checkout is not in `/opt/hardcount`, change its two `/opt/hardcount` paths.

   ```bash
   sudo hardcount-backup
   ```

   **You see:** `Verified:  yes`.

2. Check out the release and build it.

   ```bash
   git fetch --tags
   git checkout v0.16.1
   docker compose build
   ```

   **You see:** `HEAD is now at …` from git, then the two images build.

3. See what the upgrade will change. `migrate status` only reads.

   ```bash
   docker compose run --rm -T hardcount-api migrate status </dev/null
   ```

   **You see:** the plan. If it says `ahead`, this install ran newer code than the release: check out a newer release and build again. If it says `no migration record`, stop: the upgrade will not run ([why](../../docs/ops/runbook/migration-failed-midway.md#tables-but-no-migration-record)).

4. Start the new build. It applies the database upgrades as it starts. `--remove-orphans` removes the Redis container earlier releases used. If you run other containers under the same project name, [remove only Redis](../../docs/upgrades.md#redis-is-gone-and-so-are-the-limits-on-api-calls).

   ```bash
   docker compose up -d --remove-orphans
   ```

   **You see:** after a few seconds, `curl -fsS http://localhost/health/ready` (`localhost:8080` if `NGINX_HTTP_PORT=127.0.0.1:8080`, as in Production on one VM) answers `"status":"ok"` again.

Read the [changelog](../../CHANGELOG.md) upgrade notes first, as for any upgrade. If the upgrade stops with an error, see [If something goes wrong](#if-something-goes-wrong).

## Sign in before HTTPS

With `APP_ENV=production`, the default in this stack, the sign-in cookie is always marked `Secure`. Browsers keep a `Secure` cookie on HTTPS. At `http://localhost`, Chrome and Firefox keep it too; Safari does not. At any other plain-HTTP address, such as `http://<server-ip>/`, no browser keeps it, and the sign-in page says so.

Until you add HTTPS, sign in at `http://localhost/` on the server in Chrome or Firefox, or through an SSH tunnel from your laptop. With `NGINX_HTTP_PORT=127.0.0.1:8080`, as in Production on one VM, change `localhost:80` in the command to `localhost:8080`:

```bash
ssh -L 8080:localhost:80 you@server   # localhost:8080 instead if NGINX_HTTP_PORT=127.0.0.1:8080
# then open http://localhost:8080/
```

## Day-to-day commands

| To | Run |
|---|---|
| See logs | `docker compose logs -f` |
| Restart the API | `docker compose restart hardcount-api` |
| Stop, keeping data | `docker compose stop` |
| Stop and delete all data | `docker compose down -v` |
| See the database's version and the upgrades still to apply | `docker compose run --rm hardcount-api migrate status` |
| Make a password-reset link for someone, without email | `docker compose run --rm hardcount-api password-link maya@example.com` ([more](../../docs/ops/email-setup.md#reset-a-password-without-email)) |
| Add a person to the team | `docker compose run --rm hardcount-api password-link --add sam@example.com` ([more](../../docs/ops/email-setup.md#add-a-person-to-the-team)) |
| Open a database shell | `docker compose exec postgres psql -U hardcount -d hardcount` |

To upgrade, see [Upgrade on one VM](../../docs/upgrades.md#upgrade-on-one-vm), or [Build from source instead](#build-from-source-instead).

## If something goes wrong

To see the settings the API container runs with, ask Docker. The image has no shell and no `env` command, so `docker compose exec hardcount-api env` fails.

```bash
docker inspect --format '{{range .Config.Env}}{{println .}}{{end}}' "$(docker compose ps -aq hardcount-api)"
```

The output holds passwords and keys, so keep it private.

**The API exits with `HARDCOUNT_ENCRYPTION_KEY is required in production`.**
Set the key in `.env` (`openssl rand -hex 32`) and run `docker compose up -d` again.

**`docker compose` refuses with `HARDCOUNT_APP_DB_PASSWORD is required`, or the API exits with `default/guessable password`.**
Set `HARDCOUNT_APP_DB_PASSWORD` in `.env` to a random value (`openssl rand -hex 24`) and start the stack again. Compose builds `APP_DATABASE_URL` from it. On an existing data volume, also set the new password on the `hardcount_app` user, as in the `could not open the app database connection` entry below.

**The API exits with `has an unencoded / or @`, `cannot be read` or `must be a URL`, after `DATABASE_URL` or `APP_DATABASE_URL`.**
Compose puts `POSTGRES_PASSWORD` into `DATABASE_URL`, and `HARDCOUNT_APP_DB_PASSWORD` into `APP_DATABASE_URL`, as written. Use only letters and digits in both: `@`, `/`, a space and most uses of `%` stop start-up, and so do `?` and `#` in `HARDCOUNT_APP_DB_PASSWORD`. Percent-encoding the password in `.env` does not help, because Postgres reads the same setting as the password itself. Instead:

1. In `.env`, set the password behind the URL the error names to a new value from `openssl rand -hex 24`.
2. Set the same password on its database user. Postgres reads these settings only when it creates its data, on an empty data volume. For `POSTGRES_PASSWORD`, run the commands in the next entry. For `HARDCOUNT_APP_DB_PASSWORD`, run the ones in the entry after it.
3. Run `docker compose up -d`.

**The API exits with `password authentication failed for user "hardcount"`.**
The admin user's password differs from `POSTGRES_PASSWORD`. If that setting holds a `%`, change it first, as in the entry above: the URL reads `%` and two hex digits as another character. Postgres sets that password only on its very first start, on an empty data volume. On an existing volume, set it yourself, then run `docker compose up -d`:

```bash
(
set -a; . ./.env; set +a
echo "ALTER ROLE :\"role\" PASSWORD :'pw';" | docker compose exec -T postgres \
  psql -v ON_ERROR_STOP=1 -U "${POSTGRES_USER:-hardcount}" -d "${POSTGRES_DB:-hardcount}" \
  -v role="${POSTGRES_USER:-hardcount}" -v pw="${POSTGRES_PASSWORD:?set it in .env first}"
)
```

The old password is not needed: inside the container, `psql` connects over a local socket, which the Postgres image trusts. The rest works as in the next entry.

**The API exits with `could not open the app database connection`.**
The `hardcount_app` user is missing, or its password differs from `HARDCOUNT_APP_DB_PASSWORD`. If that setting holds a `%`, change it first, as in the entry above: the URL reads `%` and two hex digits as another character. Postgres creates that user only on its very first start, on an empty data volume. On an existing volume, set the password yourself:

```bash
(
set -a; . ./.env; set +a
echo "ALTER ROLE hardcount_app PASSWORD :'pw';" | docker compose exec -T postgres \
  psql -v ON_ERROR_STOP=1 -U "${POSTGRES_USER:-hardcount}" -d "${POSTGRES_DB:-hardcount}" \
  -v pw="${HARDCOUNT_APP_DB_PASSWORD:?set it in .env first}"
)
```

The `set -a` line loads `.env`, so the password is the one the API uses; the
command stops if it is empty rather than set an empty password. The SQL goes
in on standard input because `psql -c` does not fill in `:'pw'`.

If the user does not exist at all, create it with the SQL in [Postgres requirements](../../docs/ops/postgres-requirements.md#the-two-database-users).

**The API exits with `role can BYPASS row-level security`.**
`APP_DATABASE_URL` points at the admin user, usually because `DATABASE_URL` was copied into it. Point it at `hardcount_app`.

**The API exits with `migration … failed`, or names `goose_db_version`.**
A database upgrade stopped. A failed migration leaves nothing to repair by hand: a failed index build can leave an INVALID index, which the next run drops and builds again. Compose keeps starting the API again, and each start tries the upgrade again, so stop it first with `docker compose stop hardcount-api`. Fix the cause the error names, then start it with `docker compose up -d hardcount-api`. The cases are in [A database upgrade stopped](../../docs/ops/runbook/migration-failed-midway.md).

**The API exits with `LOG_LEVEL=… is not a log level`.**
Set `LOG_LEVEL` in `.env` to `debug`, `info`, `warn` or `error`, or delete the line for `info`. Then run `docker compose up -d` again.

**The API exits with `SMTP_TLS=… is not a transport`.**
Set `SMTP_TLS` in `.env` to `starttls` (port 587), `implicit` (port 465) or `none` (a local test inbox only), or delete the line for `starttls`. Then run `docker compose up -d` again. The values for each provider: [Set up email](../../docs/ops/email-setup.md#settings-for-each-provider).

**`git checkout` of a release says `Your local changes to the following files would be overwritten by checkout`.**
Git did not check out the release. You edited a file the release changes, often `docker-compose.yml`. Copy your edits into `docker-compose.override.yml` ([how](../../docs/settings.md#your-own-changes-the-override-file)). Then undo them with `git checkout -- <each file git named>`, run from the top of your checkout, and check out the release again.

**`/metrics` returns 401.**
`METRICS_TOKEN` is not set, or the scraper did not send it. Set it in `.env` (`openssl rand -hex 32`), start the stack again, and have Prometheus send it as a bearer token.

**Port 80 is already in use.**
Set `NGINX_HTTP_PORT=8080`, or any free port, in `.env` and start the stack again.

**Sign-in says it does not work at this address, or Safari does not keep you signed in.**
You opened the dashboard over plain HTTP. See [Sign in before HTTPS](#sign-in-before-https).

**Next:** [Run Hardcount in production on one VM](../../docs/production-one-vm.md).

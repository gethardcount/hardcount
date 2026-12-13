# Browser tests (Playwright)

These tests open the dashboard in Chromium against a real Hardcount API and real
data. They check what only a browser can see: that pages load cleanly and fit
the screen, and that the main things an operator does work end to end.

- `smoke.spec.ts` opens every page at 1440px and 390px wide. A page fails if
  the browser logs a console error, an API call answers 400 or more, the page
  scrolls sideways, or its heading is missing. Each page is its own test, so a
  failure names the page. Public pages (sign-in, password reset, invite,
  the Stripe return page, the hosted invoice) are opened
  signed out, and the emailed-link pages with no code.
- `journeys.spec.ts` signs in, creates a customer, puts them on a plan,
  finds an open invoice in the invoices list and opens it, opens the
  public invoice page, grants credit and sells credit. An expired top-up's
  public page says so in place of Pay. Sell credit with
  "Decide later" must land on an unpaid top-up with Withdraw and no PDF. In
  Grant credit, it picks the
  second of two customers with the same name with the keyboard, and checks
  that the grant goes to that customer. It picks a credit expiry day on a
  grant and on a commit line, and checks that the dashboard sends the next
  midnight in the account's zone and shows "Valid through" the picked day.
  An API grant that stops mid-day shows "Expires" with its time. Those two
  screenshots go to `activity-shots/` too. It also checks that six wrong
  passwords in a row make the sign-in page say how long to wait. Each journey checks that the screen
  shows what the API returned. The arithmetic behind the numbers is tested in
  Go, not here.
- `customer-plan.spec.ts` checks the customer page's Plan card: past plans
  it did not load are counted, a failed read says so with Retry, a billing
  failure shows with Retry billing, and End plan ends the plan once END is
  typed. The plan page lists the customers on the plan.
- `account-setup.spec.ts` sets up what an operator sells and how they
  collect. It creates a meter and a plan, then adds the plan's price for the
  meter, which applies at once while no one has subscribed. It checks that
  the price and plan forms refuse "9,50", two labels with one name and a
  blank plan name, each under its box, and send nothing. It previews and
  installs a recipe, which creates only a meter, a plan and its prices and
  saves the provider's costs at list rates, then installs it again. On a
  plan with a subscriber, the price dialogs ask when a change counts, from
  the next period first. A change or a list update from now sends
  `effective: from_now`, and a removal sends `?effective=from_now`. A new
  price from now that ties with a price removed from the next period is
  refused, and the dialog names that price and the API call that removes it
  from now. The upcoming invoice shows what the API previews.
- `unpriced-usage.spec.ts` sends usage no price of the plan takes. Home
  lists it, and the line's Add price opens the plan's dialog with the meter
  and labels filled in and "From now" chosen. Once saved, the line leaves
  the list. A line for a meter the plan has no price for opens the dialog
  with the meter and no labels.
- `invoices.spec.ts` takes invoices through their life on screen: a one-off
  invoice from draft to finalized, through the Finalize confirmation (and
  Save & send), the Finalize confirmation's email line with Stripe connected
  (the Stripe connection and the server's email setting are set in the
  browser), an offline payment on an invoice made by hand (a usage invoice
  still being collected offers none: only credit pays it), and a void.
  Each journey checks the dashboard and the customer's payment page against
  the API. The customer's page must wait for the account settings, and New
  invoice must then start at their payment terms: the browser holds the
  settings read, then answers it with Net 15.
  When the browser loses the answer to a Save draft or Add line item, a
  second click must make one invoice or line. Both clicks must send the
  same Idempotency-Key, and the page must show what landed before the
  second click. New invoice must
  say the result is unknown, and Add line item must not close while its
  request is out. The next opening of either dialog must send a new key and
  make a second invoice or line.
  It also opens the notice for a refund made in Stripe (Record as
  credit note, Attach to a note whose refund failed, Dismiss), the "Recorded
  from Stripe" tag, and Retry refund's refusal while such a refund is not
  recorded. CI connects no Stripe, so the refund and the server's answers to
  those buttons are stubbed in the browser; each test checks what the
  buttons send.
- `topup-refund.spec.ts` refunds a top-up's unused credit on screen. A
  top-up paid by a recorded payment refunds all of its credit as money
  returned another way: the note shows on the invoice, the balance drops to
  nothing and the Bought row reads "Taken back". "Mark as returned another
  way" on a failed card refund and "Record the loss" on a lost dispute ask
  first. Only Stripe makes those two states, so their answers are stubbed in
  the browser, and each test checks what the button sends.
- `webhooks.spec.ts` answers the webhook events list itself, with 60 events. Each
  row shows its delivery status. A refresh that fails says so and keeps the
  list. A later page is not read again by itself, and the pager leads back.
- `activity.spec.ts` takes screenshots of the activity cards for people to
  compare: the invoice Activity card and the customer's
  Sent emails, at 1440px and 390px wide. A person reads the
  shots. The files go to `activity-shots/`, which CI uploads as the
  `activity-shots` artifact on every run (see
  [Activity screenshots](#activity-screenshots)).
- `rate-limit.spec.ts` stubs a 429 (Too many requests) with `Retry-After`
  on a customer page's first load. The page must show "Too many requests.
  Trying again in a moment." at once, then load the customer by itself.
- `cursor.spec.ts` checks that a control you cannot click shows no hand: a
  meter row on a customer's page that cannot open reads the default cursor,
  and one that can reads the hand.
- `layout.spec.ts` checks the shell around every signed-in page: the
  sidebar, the mode band and the phone top bar. The sidebar stays the same
  element when the page changes, and a page whose code is still downloading
  shows inside it, not on a blank screen. A new page opens at the top, a page
  change refreshes sidebar counts older than 30 seconds, and the phone menu
  closes when the page changes, also on Back.
- `workspace-settings.spec.ts` holds back the account settings. The Pricing
  page and a customer's page must wait until they load. Create plan and
  Grant credit must then send the account currency. When a read Grant
  credit needs fails, the dialog must say so, with a Retry that loads it.
  The spec also saves a new time zone and currency in Settings. The Usage
  page and Create plan must use them without a reload, also after a switch
  to the other mode, and Home must read its figures again. A save must send
  only the fields changed on the page, then show the saved settings,
  including a tax rate someone else saved after the page loaded. The
  smallest purchase from the credit page must save 5 as 500 minor units, blank
  as null, and refuse 0.40 on the field. The browser answers the settings
  reads, the save and the mode switch, so the account's real settings and
  the shared session's mode never change.
- `time-zones.spec.ts` answers the settings read with a zone other than the
  account's. A signed-in page must wait for the settings, then send a credit
  expiry as a midnight in that zone. When the read fails, the page must say
  so, with a Retry that loads it.
- `global.setup.ts` runs first. It seeds data through the API (code in
  `fixtures/`) and signs in once through the login page. The other tests reuse
  that session.

## Run them locally

You need a Hardcount API with a bootstrapped tenant, and the dashboard built and
served by `vite preview`, which forwards `/v1` to the API. Use your own
database so the tests never touch your dev data.

```bash
export PGPASSWORD=hardcount
# 1. A database of your own (the docker compose Postgres on :5432). The
#    hardcount_app role the API runs as is created by docker/init.sql.
psql -h localhost -U hardcount -d postgres -c 'CREATE DATABASE hardcount_e2e OWNER hardcount'
psql -h localhost -U hardcount -d hardcount_e2e -c 'GRANT ALL ON SCHEMA public TO hardcount_app'
psql -h localhost -U hardcount -d hardcount_e2e -c 'ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT ALL ON TABLES TO hardcount_app'
psql -h localhost -U hardcount -d hardcount_e2e -c 'ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT ALL ON SEQUENCES TO hardcount_app'
export DATABASE_URL='postgres://hardcount:hardcount@localhost:5432/hardcount_e2e?sslmode=disable'

# 2. Bootstrap a tenant (prints the hc_secret_test_ key) and start the API
HARDCOUNT_BOOTSTRAP_EMAIL=e2e@example.com HARDCOUNT_BOOTSTRAP_PASSWORD=e2e-password \
  go run ./cmd/hardcount-bootstrap
PORT=8190 go run ./cmd/hardcount

# 3. In web-v2/: build, serve, and run the tests
npm run build
HARDCOUNT_API_TARGET=http://127.0.0.1:8190 npx vite preview --host 127.0.0.1 --port 4190
npx playwright install chromium   # once
E2E_BASE_URL=http://127.0.0.1:4190 E2E_API_URL=http://127.0.0.1:8190 \
E2E_API_KEY=hc_secret_test_... E2E_EMAIL=e2e@example.com E2E_PASSWORD=e2e-password \
  npm run test:e2e
```

Rebuild (`npm run build`) after you change the dashboard: `vite preview`
serves the built files.

Useful flags: `npx playwright test smoke -g invoices` runs one page,
`--ui` opens the test runner, and `npx playwright show-trace <trace.zip>`
opens a trace from a CI failure (CI uploads them as the `playwright-report`
artifact).

Emails fail without a mail server. CI runs Mailpit, so its emails read as
sent. To do the same locally, run `docker compose up -d mailpit` and start
the API with `SMTP_HOST=localhost SMTP_PORT=1025 SMTP_TLS=none`.

## Activity screenshots

A change to an activity card is reviewed by comparing its screenshots with
main's. Download both sets from the `e2e` job's runs, each into its own
folder:

```bash
gh run download <run-id> -n activity-shots -D before   # main's latest run
gh run download <run-id> -n activity-shots -D after    # the PR's run
```

Each file is `<surface>-<width>.png`. The times are the time of the run, so
they change every run.

## Rules

- Find elements the way a person does: `getByRole`, `getByLabel`. If a control
  has no accessible name, give it one in the app.
- Never wait a fixed time. Wait for something on screen or for the API.
- Each test makes its own data with unique names, so tests can run in any
  order, in parallel, and many times against the same database.
- Before you commit a new or changed test, run it five times:
  `npx playwright test --repeat-each 5`. Fix or delete a test that fails even
  once. CI retries a failed test once and reports a pass on retry as flaky.
- A new page in `src/main.tsx` gets a line in the `routes` list in
  `smoke.spec.ts`.

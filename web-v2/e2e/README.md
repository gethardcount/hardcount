# Browser tests (Playwright)

These tests open the dashboard in Chromium against a real Hardcount API and real
data. They check what only a browser can see: that pages load cleanly and fit
the screen, and that the main things an operator does work end to end.

- `smoke.spec.ts` opens every page at 1440px and 390px wide. A page fails if
  the browser logs a console error, an API call answers 400 or more, the page
  scrolls sideways, or its heading is missing. Each page is its own test, so a
  failure names the page. Public pages (sign-in, password reset, invite,
  update payment, the Stripe return page, the hosted invoice) are opened
  signed out, and the emailed-link pages with no code.
- `journeys.spec.ts` signs in, creates a customer, creates a subscription,
  finds an open invoice in the invoices list and opens it, opens the
  public invoice page, grants credit and sells credit. Sell credit with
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
- `subscriptions.spec.ts` changes subscriptions on screen. A plan change at
  renewal makes no invoice and shows as pending until it is canceled. A
  cancel at period end shows its date until Undo clears it, and a cancel now
  needs CANCEL typed, then reads "Ended" on the page and in the list. Each
  journey checks the page and the toast against the API.
- `dunning.spec.ts` opens a payment-retry run's invoice from its row and
  closes the run by recording an offline payment there. The run is made the
  real way: a customer with no card on file is billed, under the account's
  retry policy.
- `account-setup.spec.ts` sets up what an operator sells and how they
  collect. It creates a meter and a plan, then adds the plan's price for the
  meter, which applies at once while no one has subscribed. It saves a
  graduated and a package price with labels. It checks that the price and
  plan forms refuse "9,50", a negative base fee, a package of 0 units, two
  labels with one name and a blank plan name, each under its box, and send
  nothing. It previews and installs a
  recipe, which creates only a meter, a plan and its prices, then installs it
  again. It adds and ends a customer's price override and checks the
  upcoming invoice each time: each change applies from the next period. It fills in the account's retry
  policy on the Payment retries page's Policy tab, first with no policy and
  then over the saved one. The policy is shared by every spec running at
  once, so the browser answers its route itself.
- `invoices.spec.ts` takes invoices through their life on screen: a one-off
  invoice from draft to finalized, through the Finalize confirmation (and
  Save & send), the Finalize confirmation's email line with Stripe connected
  (the Stripe connection and the server's email setting are set in the
  browser), a credit note before and
  after an offline payment, void and write-off, and the credit notes page.
  Each journey checks the dashboard and the customer's payment page against
  the API. The customer's page must wait for the account settings, and New
  invoice must then start at their payment terms: the browser holds the
  settings read, then answers it with Net 15.
  When the browser loses the answer to a Save draft, Add line item or Issue
  credit note, a second click must make one invoice, line or note. For an
  invoice and a line, both clicks must send the same Idempotency-Key, and
  the page must show what landed before the second click. New invoice must
  say the result is unknown, and Add line item must not close while its
  request is out. The next opening of either dialog must send a new key and
  make a second invoice or line.
  It also opens the notice for a refund made in Stripe (Record as
  credit note, Attach to a note whose refund failed, Dismiss), the "Recorded
  from Stripe" tag, and Retry refund's refusal while such a refund is not
  recorded. CI connects no Stripe, so the refund and the server's answers to
  those buttons are stubbed in the browser; each test checks what the
  buttons send.
  When the browser loses the answer to Issue credit note, the dialog must
  say the result is unknown and count the note that landed. A try after
  closing and reopening it, on the invoice page and the credit notes page,
  must send the same Idempotency-Key and make no second note. Other values
  under that key are refused, and the next try must make a new note. After
  a lost answer, a 503 that the server gives before it reads the key must
  not drop the key, and the dialog must still say the result is unknown. A
  409 `conflict_idempotency`, which says the lost try is still running, must
  not drop the key either, and the dialog must say to issue again in a
  moment. A server error that the server sends again for the key
  (Idempotent-Replayed) means the try has ended: the dialog must say to check
  the amounts, and the next try must make a new note. The browser gives these
  three answers.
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
  compare: the invoice and subscription Activity cards, a Dunning run and the
  customer's Sent emails, at 1440px and 390px wide. A person reads the
  shots. The files go to `activity-shots/`, which CI uploads as the
  `activity-shots` artifact on every run (see
  [Activity screenshots](#activity-screenshots)).
- `rate-limit.spec.ts` stubs a 429 (Too many requests) with `Retry-After`
  on a customer page's first load. The page must show "Too many requests.
  Trying again in a moment." at once, then load the customer by itself.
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
  including a tax rate someone else saved after the page loaded. The browser
  answers the settings reads, the save and the mode switch, so the account's
  real settings and the shared session's mode never change.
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

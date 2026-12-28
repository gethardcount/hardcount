# Release checklist: live services

Run this by hand for each release. It covers what automated tests cannot
prove, because they fake the provider: Stripe, email, LiteLLM and the invoice
PDF. Use Stripe test mode only. See [How we test](../testing.md).

**When to run each part:**

| Part | When |
|---|---|
| [Setup](#setup) to [Email, PDF, LiteLLM](#email-pdf-litellm) | Before you tag the release |
| [Fresh install and upgrade](#fresh-install-and-upgrade) and [First invoice tutorial](#first-invoice-tutorial) | After the tag's image build has pushed the release images, and before you [publish](#publish) the release |

The checks write Stripe-linked test data into the database the server uses.
Point the server at a fresh or dedicated database if you want to keep yours
clean.

## Setup

- `cp .env.example .env`, then `make up` (Postgres, Mailpit), `make bootstrap` (prints the sign-in and the test keys), `make dev` (API on :8080) and `cd web-v2 && npm run dev` (dashboard on :5173).
- The `.env.example` defaults send email to Mailpit and point email links at the dashboard on :5173. Read mail at http://localhost:8025.
- Settings → Payments: paste the Stripe test keys. Run the `stripe listen` command that page shows (it names the events to forward) and paste its `whsec_…` back.
- Stripe test cards:

  | Card | Result |
  |---|---|
  | `4242 4242 4242 4242` | Succeeds |
  | `4000 0000 0000 0341` | Saves, then declines on charge |
  | `4000 0027 6000 3184` | Asks for 3-D Secure |

- In Checkout, choose "Pay without Link" if offered, and give a ZIP for a US address, or Save does nothing.
- [Stripe end-to-end test](stripe-end-to-end-test.md) has the step-by-step commands for the Stripe checks.

## Stripe

- [ ] Wrong keys are refused: a made-up `sk_test_` key shows "Stripe didn't accept these keys".
- [ ] Charge: a one-off invoice, once finalized, is charged to `4242`, Hardcount shows it paid, and the Stripe dashboard shows the same amount.
- [ ] Webhook: `stripe listen` shows `payment_intent.succeeded` answered with 200.
- [ ] Hosted invoice page: Pay with `4242` → "Paid" banner within seconds, and the card appears on the customer.
- [ ] Return addresses: start a stack with `HOSTED_INVOICE_BASE_URL` unset. Start-up logs `HOSTED_INVOICE_BASE_URL NOT SET`, and the hosted invoice page has no Pay button. **Add payment method** → copy link shows `return_address_not_set`. With it set, Pay with `4242` lands on `<HOSTED_INVOICE_BASE_URL>/invoice/<token>?paid=1`.
- [ ] Hosted invoice currency: first make sure the test can fail. Use a US test account with Adaptive Pricing **on** (Dashboard → Settings → Adaptive Pricing), and check that a plain session for a `+location_IN` email offers INR: `stripe checkout sessions create -d mode=payment -d success_url=https://example.com -d customer_email=test+location_IN@example.com -d "line_items[0][quantity]=1" -d "line_items[0][price_data][currency]=usd" -d "line_items[0][price_data][unit_amount]=1000" -d "line_items[0][price_data][product_data][name]=control"` → open its `url`. If INR is not offered, this step proves nothing on this account. Then, for a Hardcount customer whose email has `+location_IN`, open the hosted invoice page and Pay → the session has `adaptive_pricing.enabled=false` and Checkout shows only the invoice's currency. After paying with `4242`, the PaymentIntent shows the invoice's amount and currency and has no `presentment_details`.
- [ ] Hosted invoice Pay on an Indian account: on a test account registered in India (Stripe doesn't offer Adaptive Pricing there), Pay on a hosted invoice → Checkout opens. Hardcount sends `adaptive_pricing[enabled]=false` on every hosted Pay session, so a Stripe error here breaks Pay for every invoice of such a tenant.
- [ ] 3-D Secure: Pay with `4000 0027 6000 3184`, fail the challenge → the invoice stays unpaid; pass it → paid.
- [ ] 3-D Secure off-session: save `4000 0027 6000 3184` through **Add payment method**, then finalize a one-off invoice → Stripe answers `authentication_required`; the notice reads "Customer must confirm payment" with only **Email payment link**; Mailpit has "Action required — confirm your payment for invoice …" with no word of a decline. Pay on the hosted page and pass the challenge → paid.
- [ ] A card that asks only when it is set up: save `4000 0025 0000 3155` through **Add payment method** (Checkout runs the authentication then), then finalize a one-off invoice → it is charged with no confirmation and the invoice is paid. A saved card needs no second authentication for an off-session charge. The "customer must confirm" outcome is the 3-D Secure off-session item above. To see Stripe's own answer for a 3155 card that was never set up, call it directly: `stripe payment_intents create -d amount=2000 -d currency=usd -d "payment_method_types[]=card" -d payment_method=pm_card_authenticationRequiredOnSetup -d confirm=true -d off_session=true -d error_on_requires_action=true` → HTTP 402 `card_error`, code `authentication_required`, decline code `authentication_not_handled`, PaymentIntent `requires_payment_method` ([ADR-107](../adr/107-unknown-is-terminal-until-a-human.md), amendment 2026-10-29).
- [ ] No hand-made credit note: the invoice page's **⋯** has no **Issue credit note**, and the credit notes page has no create button. `POST /v1/credit-notes` with no `stripe_refund_id` → `422` naming `POST /v1/credits/grant`, a void, and a refund in Stripe.
- [ ] Refund made in Stripe: with `refund.created` on the webhook endpoint (an endpoint set up before this release lacks it: add it under **Developers → Webhooks**), refund a paid test invoice in full in the Stripe dashboard → within seconds the invoice has one issued credit note, `recorded_from_stripe: true`, its `stripe_refund_id` the dashboard's refund, `refund_status` succeeded, and the Stripe dashboard shows only that one refund. The PDF and the hosted invoice page list it under **Refunds and credits**. With Stripe Tax, the note's `tax_transaction_id` names a reversal that the Stripe dashboard's tax transactions show.
- [ ] Canceled refund made in Stripe: only a pending card refund can be canceled, so if Stripe settles it at once, note that and skip. Refund a paid test invoice in the dashboard and cancel it while Stripe still offers **Cancel** → no credit note, the invoice's Activity list shows the refund did not go through, and no tax reversal. The API refuses to cancel a card refund (`400` "Canceling this refund is unsupported."), so this needs the dashboard.
- [ ] A partial refund's tax goes line by line: in Stripe, refund part of a paid invoice that Stripe Tax taxed on two or more lines → its note reads `tax_reversal_mode` `lines`. Its Stripe reversal (`tax_transaction_id`) has the same tax.
- [ ] The rest of that refund: refund the rest of the payment in Stripe → the notes' tax adds up to the invoice's tax, and to the tax of Stripe's reversals.
- [ ] Key in use: start two `stripe payment_intents create -d amount=2000 -d currency=usd -d payment_method=pm_card_visa -d "payment_method_types[]=card" -d confirm=true -i <key>` at once with one new key. Repeat with a fresh key until one answers HTTP 409 with code `idempotency_key_in_use` (identical replies are a replay) → write its error `type` in the comment on `stripe409KeyInUse` in `internal/payment/stripe_409_test.go`. Hardcount treats every 409 as unclear, whatever the type ([#976](https://github.com/gethardcount/hardcount/issues/976)).
- [ ] Two-step charge: with `stripe listen` running, **Collect payment** on a finalized test invoice you made → the invoice is paid, with one PaymentIntent, one attempt in its Activity list and one receipt. On a usage invoice, collect only applies credit, and answers `409` when credit does not cover it. The Stripe dashboard's request log shows two requests for that PaymentIntent: the create (no confirm) and the confirm. The confirm's idempotency key is the create's plus `_confirm` ([ADR-137](../adr/137-charge-stamps-invoice-before-confirming.md)). While the charge is at Stripe, the invoice is `unknown` on that PaymentIntent: the "Confirm never arrived" and "Interrupted charge" items below check it.
- [ ] Confirm never arrived: stop `stripe listen`. Point the API's `HTTPS_PROXY` at a TCP proxy that passes the create and drops the confirm (`POST /v1/payment_intents/<id>/confirm`). The proxy sees only encrypted bytes, so it finds the confirm by order: after you start **Collect payment**, the create is the first request on the connection and the confirm the second. Count the client's bursts that hold a TLS record of 60 bytes or more; smaller ones are HTTP/2 control frames. Then **Collect payment** → after the client's timeout the invoice says "Stripe hasn't confirmed this charge yet". Its `payment_status` is `unknown` with the PaymentIntent's ID, and `POST /v1/invoices/{id}/collect` answers 409 `payment_in_flight`. Remove the proxy. The first reconciler run after the charge hold ends, 5 minutes after the charge began, cancels the PaymentIntent (the dashboard shows it **Canceled**). The invoice is back to pending with no payment-failed email, and the next charge is paid on a new PaymentIntent.
- [ ] Confirm and cancel racing: create a PaymentIntent with `confirm=false` for `pm_card_visa`. Send its confirm and a cancel at the same moment (two `stripe` commands started together) → exactly one succeeds, and the PaymentIntent is either **Succeeded** or **Canceled**, never both. Write down the error the loser gets; the reconciler treats a refused cancel as "a confirm got there first" and reads the PaymentIntent again on the next tick.
- [ ] Interrupted charge: stop `stripe listen` first, or Stripe's `payment_intent.succeeded` webhook settles the invoice within a second and the steps below can't be seen. Start the API with `HTTPS_PROXY` pointing at a TCP proxy that holds Stripe's response to the confirm. The proxy finds the confirm by order, as in the item above. Use a test invoice the automatic charge has not paid: it charges a queued invoice whose customer has a card about every 5 minutes, so save the card and collect within that time. Start **Collect payment** → while the response is held, the invoice says "Stripe hasn't confirmed this charge yet". Its `payment_status` is `unknown` with the PaymentIntent's ID, and `POST /v1/invoices/{id}/record-payment` answers 409 `payment_in_flight`. SIGKILL Hardcount once Stripe has the confirm (the Stripe dashboard shows the PaymentIntent **Succeeded**), within the client's 30-second timeout. After restart the invoice is still `unknown` on that PaymentIntent. The first reconciler run after the charge hold ends, 5 minutes after the charge began, reads the PaymentIntent and marks the invoice paid. In local mode that is within about 10 minutes of the charge. The Stripe dashboard shows one PaymentIntent. Start `stripe listen` again afterwards.
- [ ] India: on a test account registered in India, a two-step charge on an Indian test card succeeds, or the release notes say it was not checked.
- [ ] Restore catch-up, in test mode with `stripe listen` running ([Restore Hardcount](../ops/restore.md), [ADR-135](../adr/135-restore-refuses-to-serve-until-caught-up.md)). Take a dump with `scripts/backup.sh`. Then pay one finalized invoice you made with **Charge now**, make and finalize a second for a customer with a saved card, which charges it, and refund a third paid invoice in the Stripe dashboard. Open a hosted invoice page and leave it unpaid. Restore the dump with `scripts/restore.sh` → `hardcount serve` exits 2 naming `hardcount restore catch-up`, and `hardcount restore status` shows billing paused by `restore`. Run `hardcount restore catch-up` → the hosted session shows **Expired** in the Stripe dashboard, and the Charge-now invoice is paid with its PaymentIntent. The refund shows on its invoice, and the second invoice's payment is listed as `not in the database` (exit 0: only live mode sets exit 3). Start Hardcount, grant that payment's amount as credit to its customer, and `SELECT leader_unpause('billing');`. Put that customer on a plan, send usage and end the plan → the final invoice is paid from the credit, with no PaymentIntent. The Stripe dashboard shows one PaymentIntent per invoice. Do not make the lost invoice again: credit pays usage invoices only, so the card would be charged a second time ([Restore Hardcount](../ops/restore.md#payments-whose-invoice-the-restore-lost)). The next invoice takes the lost one's number again.
- [ ] Stripe Tax: set up a US state registration in the Stripe test account, tax provider "Stripe Tax" and a customer with a full US address. Then a top-up, and an invoice you make once finalized, each have a tax line that matches Stripe's calculation. A usage invoice has none.
- [ ] Stripe Tax, a commit made twice: in Stripe test mode, create one tax calculation and commit it twice (`create_from_calculation`) under two idempotency keys → the second is refused with a message that names the first transaction (`You already created tax transaction tax_… from tax calculation taxcalc_…`). Hardcount reads that message to recover a lost transaction id; if Stripe has reworded it, the recovery no longer works (`internal/tax/stripe.go`, `alreadyCommitted`).

## Prepaid credit

A top-up is the invoice that sells credit ([Sell prepaid credit](../guides/sell-prepaid-credit.md)).

- [ ] Paid on its page: **Sell credit** on a customer, "Send them the payment link", send the email. Open its link from Mailpit and pay with `4242` → Checkout offers a card only. Within seconds the top-up is a paid invoice with a number, and the customer's page shows the credit.
- [ ] A purchase from the customer's credit page: set **Smallest purchase from the credit page** under **Settings → Invoicing**. Open the customer's credit page: **Generate URL** on the customer's page gives `page_url`. **Buy credit** with `4242` → Checkout charges the credit plus its tax, the page says "Credit added", and the balance goes up by the credit.
- [ ] The low-credit warning follows the live figure: set **Credit low-balance alert** under **Settings → Invoicing** just below a customer's credit left. Send usage that takes the credit left below it → `credit.balance_low` arrives about a minute later, with `reason` `usage`. Its `data.live_balance.estimated_remaining_cents` is below `threshold_cents`, while the settled balance is still above it.
- [ ] An unpaid top-up says what to do: **Sell credit**, "Decide later" → its page says it awaits payment, with **Copy payment link**, **Email payment link** and **Record a payment**. **Record a payment** issues it and adds the credit.
- [ ] A saved card, charged once: with `4242` saved, create a top-up and send `POST /v1/invoices/{id}/collect` twice with one `Idempotency-Key` → the second answer carries `Idempotent-Replayed: true`, and the Stripe dashboard shows one PaymentIntent.
- [ ] A declined saved card: with `0341` saved, "Charge their saved card" → the top-up stays unpaid, no credit is added, and its page says the charge failed.
- [ ] What is left: with a usage-only key, send usage for the customer, then `GET /v1/credits/balance/{customer_id}/live` → `estimated_remaining_cents` is the balance less the usage not invoiced, and `GET /v1/gate` gives the same figure. The customer's page shows it as **Credit left**.
- [ ] Past zero: with $10.00 of credit, send $25.00 of usage → the live read and `GET /v1/gate` give `estimated_remaining_cents` 0 and `past_zero_cents` 1500, and the customer's page shows "$15.00 past zero. Their next credit purchase pays it first."
- [ ] Refund of unused credit: on a top-up paid by card, `POST /v1/invoices/{id}/unused-credit/refund` → the credit note's `refund_status` is `succeeded`, the refund shows in the Stripe dashboard, and the credit leaves the balance.
- [ ] A dispute: pay a top-up with `4000 0000 0000 0259` → the dispute is recorded on the invoice. The test card files its dispute at the moment of the charge, so Hardcount answers that first event `500` for redelivery, and `stripe listen` does not redeliver: send it again with `stripe events resend <evt>`.

## Money walk

- [ ] Create a customer with an email. With `stripe listen` running, open its setup link (Add payment method) and save card `0341` in Checkout → the card is listed on the customer.
- [ ] Create a one-off invoice for the customer and finalize it → the charge is declined, and Home counts the invoice under open invoices with a failed payment.
- [ ] Open the invoice link in the payment-failed email and pay with `4242` (Checkout offers the saved `0341` first: choose **Card** under it, or **Change** where Checkout shows that) → the invoice is paid.
- [ ] Price change: on a plan that has a subscriber, open a usage price on the plan's page → the dialog asks when the change counts, from each customer's next billing period first.

## Email, PDF, LiteLLM

- [ ] Settings → Email → Send test email: the page says "Sent to" your address and the message arrives in Mailpit. With a wrong `SMTP_PORT`, the page shows the mail server's error instead.
- [ ] Invoice → Email: the message arrives in Mailpit; open it, read it, and check the amount and the links.
- [ ] The emailed PDF opens, and its total, lines and tax match the invoice page. Its buyer address matches the hosted invoice page (the email's link); the dashboard invoice page shows no address.
- [ ] Bill a customer named `José Müller Ñandú` → its invoice PDF and a credit-note PDF print the name with every accent, not "Jose Muller Nandu".
- [ ] With Stripe not connected for the mode, a customer with no card: finalize an invoice → Mailpit has the invoice email (PDF attached, hosted link), once, and no setup link. Its button reads "View invoice", and it asks them to pay as arranged, with no offer to pay online.
- [ ] Run a real LiteLLM proxy with the callback from [the LiteLLM guide](../integrations/litellm.md), authenticated with a usage-only (`hc_ingest_`) key → one completion creates one `input` and one `output` usage event on the customer (plus `cache_read` if the prompt was cached).
- [ ] With the same proxy, send one completion with a `user` that is no customer → no usage event, `hardcount_litellm_refused_calls_total{reason="customer_not_found"}` goes up by 1, and one WARN names the user and the token counts.
- [ ] Run the LiteLLM plugin against the release: in `integrations/litellm`, `pip install --require-hashes -r requirements-test.lock`, set `HARDCOUNT_TEST_URL` and `HARDCOUNT_TEST_SECRET_KEY` (a test-mode secret key), then `python -m pytest -k real_hardcount` → passes. Set the newest LiteLLM at least two weeks old and run `python -m pytest` again; if it passes, name that version in [the guide](../integrations/litellm.md).
- [ ] With the same proxy, send one completion on a model the customer's plan has no price for → `hardcount_usage_unbilled_total{reason="no_price"}` on `/metrics` goes up by the call's events. Home's **Usage no price bills** lists them, one line per model and token type.
- [ ] On one of those lines, **Add price** → the plan's price dialog opens filled in, counting from now; saved, the line leaves Home. Leave another model's calls unpriced → `usage.unpriced` arrives on the first 5-minute run after the hour ends, with Home's lines for that hour.
- [ ] With the plugin in the proxy and `HARDCOUNT_TOP_UP_URL` set, use up a customer's credit → their next call answers `402` with "Your prepaid credit is used up. Top up at <your URL>." in `error.message`. After they buy credit, the next call is served.
- [ ] Open [Anthropic's pricing page](https://platform.claude.com/docs/en/about-claude/pricing) and the models overview. Update `anthropicListPrices` and `anthropicPricesChecked` in `internal/pricelist/anthropic_prices_test.go`. If a price moved, fix it in the `anthropic` block of `ai_models.yaml`, bump its version, and add a CHANGELOG line telling existing installs to update that price. If a model was added, also:
  - Add its id to `modelFamilies` in `internal/integrations/litellm/mapper.go`. If its price depends on the prompt's length, add it to `promptTiers` too.
  - Add its prices to the `anthropic` block in `ai_models.yaml`, bump the version, and add a CHANGELOG line telling existing installs to add its prices.
  - In `internal/integrations/litellm/model_families_test.go`, add it to `pricingPageClaudeIDs`, and remove it from `mustStayRaw` if it is there.
  - In `internal/integrations/litellm/testdata/list_claude_model_ids.py`, add it to `FAMILIES` and `PAGE`, and remove it from `PROBES` if it is there. Then regenerate the list (do not edit it by hand):

    ```bash
    pip download litellm==1.112.0 --no-deps -d /tmp/litellm-1.112.0
    unzip -o /tmp/litellm-1.112.0/litellm-1.112.0-*.whl \
      litellm/model_prices_and_context_window_backup.json -d /tmp/litellm-1.112.0
    python3 -I internal/integrations/litellm/testdata/list_claude_model_ids.py \
      /tmp/litellm-1.112.0/litellm/model_prices_and_context_window_backup.json \
      > internal/integrations/litellm/testdata/litellm-1.112.0-claude-model-ids.tsv
    ```

  Then run `go test ./internal/pricelist/ ./internal/integrations/litellm/`.
- [ ] Open [OpenAI's pricing page](https://developers.openai.com/api/docs/pricing) and compare its **Standard** prices with the `openai` block of `ai_models.yaml`: short and long context, cached input, both cache writes, `chat-latest`, Codex and the embeddings. The list leaves out the page's other specialized models on purpose. If nothing changed, leave the file alone: any edit to it needs a new version. If a price moved, fix it in the block. If a model was added, add its prices, and its id to `modelFamilies` in `internal/integrations/litellm/mapper.go`; add it also to `promptTiers` there if it has long-context prices, and to `openaiWriteFee` if it has cache-write prices (without that, its cache writes bill as input). Then change the page's date in the list's description, bump the version, add a CHANGELOG line as above, and run the same tests.
- [ ] If the list changed, copy its version and description to the two examples in `api/openapi.yaml`, and its version and models to `docs/ai-pricing.md`. No test compares them.

## The release commit

One pull request, merged before the tag, names the new release everywhere a reader copies it. Change the previous release to the new one in:

- `deploy/compose/quickstart.sh` (`HARDCOUNT_VERSION`) and `deploy/compose/.env.example` (both image lines);
- `docs/quick-start.md` (step 1 and `--branch`) and `docs/first-invoice.md` (the version and its link);
- `README.md` (the quick start's `--branch`);
- `docs/production-one-vm.md`, `deploy/compose/README.md`, `docs/ops/high-availability.md` and `docs/versioning.md`;
- `docs/upgrades.md`: the upgrade example moves to the new release, and the going-back example to the previous one. A release with no migration changes only the example under "When no release in between had a migration".

Then `grep -rn` for the previous release in `docs/` and `deploy/` finds only history (the CHANGELOG, records and decisions) and the going-back example. The same pull request turns the CHANGELOG's Unreleased section into the release's, with a **Before upgrading** block: migrations and what can stop them, settings that now refuse a value, anything to add in Stripe, API answers that changed, and the Compose steps.

The migration baseline, the starting schema, is renewed only at a released version, as the first change merged after that release, never in the release commit. A database from an earlier release then upgrades to that release first. Renewing it is a choice, not a step of this checklist ([Writing a database migration](migrations.md)).

## Fresh install and upgrade

- [ ] The release can be verified. Push the tag, then at once create the release on it as a draft: `gh release create <tag> --draft --verify-tag --title <tag> --notes-file <notes>`. The tag's CI run signs both images, checks the signatures, records their build provenance and, as its last step, attaches the API image's SBOM to the release. The release must exist by then, about 40 minutes after the tag; a draft is enough, and it stays unpublished until the checks below pass. If the run fails at "Attach the SBOM to the release", create the draft and re-run the failed job. After that run is green: `gh release view <tag>` lists `hardcount-sbom.spdx.json`, and `gh attestation verify oci://ghcr.io/gethardcount/hardcount:<tag> --repo gethardcount/hardcount` passes, and so does the same command for `hardcount-dashboard`.

These prove that the images the quick start pulls work, and that an existing install can move to them. Use a machine that has Docker but no Hardcount containers or volumes, for example a new VM.

### Fresh install

- [ ] Clone the release tag, then run `./quickstart.sh` in `deploy/compose`. The output names the new release ("Starting Hardcount v0.X.Y from the published images.") and ends with a login and a test key.
- [ ] `docker compose exec hardcount-api /usr/local/bin/hardcount version` prints the new release.
- [ ] `./quickstart.sh demo` ends with links to an invoice paid from the customer's prepaid credit and to its customer, and both open in the dashboard.

### Upgrade drill

Run it from v0.9.1 on. It was skipped for v0.9.0, the first release named Hardcount: its previous release, Velox v0.8.2, has no upgrade path. The `.env` that v0.8.2's quickstart writes names `VELOX_*` settings, so step 2 stops at `docker compose pull` with `required variable HARDCOUNT_APP_DB_PASSWORD is missing a value`. With the settings renamed by hand, `hardcount migrate status` says `no migration record` for a v0.8.2 database, and `made by Velox` for one a build of Velox's `main` made after the switch to goose (#1198); start-up refuses both.

The `upgrade` CI job runs steps 1 to 5 and 7 on every pull request ([What CI runs on your PR](../../CONTRIBUTING.md#what-ci-runs-on-your-pr)), but from source, not the published images, and without comparing the PDF's text. This drill checks the images and the PDF.

1. To start from an empty install, run `./quickstart.sh destroy --yes` in the fresh install's `deploy/compose`. In a folder with no `.env`, it deletes nothing, so run it where the fresh install ran. `docker compose ls -a` then lists no `hardcount-quickstart`. Check out the previous release tag and run `./quickstart.sh`, then `./quickstart.sh demo`.
   **You see:** the demo's invoice link. Open it and note the invoice number, total and line amounts. Download its PDF.
2. Check out the new release tag. In `deploy/compose/.env`, change the tag on the `HARDCOUNT_IMAGE` and `HARDCOUNT_DASHBOARD_IMAGE` lines to the new release. Run `docker compose pull`, then `docker compose run --rm hardcount-api migrate status`.
   **You see:** the plan, with `running now:  no`. The state is `behind`, listing the release's new migrations.
3. Run `docker compose up -d --no-build --remove-orphans`.
   **You see:** `hardcount-api` is recreated, and `hardcount version` prints the new release.
4. Check the migrations: `docker compose logs hardcount-api | grep migration`.
   **You see:** one `migration applied` line per migration, then `migrations applied`, with `version` set to the new release's last migration number, and no error. `hardcount migrate status` now says `up to date`.
5. Open the invoice from step 1.
   **You see:** the same number, total and line amounts. Its PDF has the same lines and amounts as the one you downloaded. The "Generated on" time at the bottom differs, because each PDF is made when you open it. A release that changes what the PDF prints says so in its notes.
6. Run `./quickstart.sh demo` again.
   **You see:** a new demo customer with a paid top-up and an invoice paid from its credit.
7. Run `./quickstart.sh destroy --yes` when you are done.

## First invoice tutorial

- [ ] Run [docs/first-invoice.md](../first-invoice.md) end to end against the quick-start stack from the fresh install. Every command works as written, and each output matches the one under its "You see:". CI runs the same commands on every pull request, against a build from source, not the release images. When a step differs, fix the page on `main` before you publish the release notes. The page links its own version for the release that `quickstart.sh` starts. When you change `HARDCOUNT_VERSION` there, change the page's link and version too: `TestFirstInvoicePageNamesTheQuickStartRelease` fails until you do. Change the release in [docs/quick-start.md](../quick-start.md) too (its first step and its `--branch`); no test checks that page.

## Publish

- [ ] When every check above has passed, publish the draft: `gh release edit <tag> --draft=false --latest`. `gh api repos/gethardcount/hardcount/releases/latest` then names the new release.

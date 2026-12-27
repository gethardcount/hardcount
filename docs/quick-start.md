# Quick start: run Hardcount and its demo

This page starts Hardcount on your own computer and runs its demo. The demo
sells one test customer prepaid credit, bills a month of their AI token
usage, and pays the invoice from the credit, so you can see the whole flow:
credit sold, usage in, credit left, invoice paid.

From the clone to the end of the demo takes about two minutes the first time,
most of it downloading the images, and seconds after that. Connecting
[LiteLLM](integrations/litellm.md) and [Stripe](guides/connect-stripe.md),
for a card payment, are not in that time.

## Before you start

You need:

- git.
- Docker 24 or newer, with the Compose plugin (`docker compose`).
- A bash shell. macOS and Linux have one. On Windows, use WSL.

You do not need Go, Node, jq or a database. Docker downloads everything else.

## Part 1: Start Hardcount

1. Download Hardcount at its latest release, v0.15.0, and start it.

   ```bash
   git clone --branch v0.15.0 https://github.com/gethardcount/hardcount.git
   cd hardcount/deploy/compose
   ./quickstart.sh
   ```

   The script runs the images published for that release. The clone also
   holds the demo script and these docs. Cloning the release tag keeps all
   three at the same version.

   The script makes a private `.env` file with new secrets. Then it starts
   four containers: the Hardcount server, its dashboard, Postgres and
   nginx (a web server that puts the server and the dashboard on one
   address). The first start
   downloads the images, which can take a few minutes. Hardcount listens
   only on this computer (`127.0.0.1`), not on your network.

   **You see:**

   ```text
   Hardcount is running.

     Dashboard   http://localhost:8080
     Email       admin@hardcount.local
     Password    <your password>
     Test key    hc_secret_test_…

   Open the dashboard address in your browser and sign in with this email and
   password. The password is shown only once. The dashboard opens in test mode,
   where no real money moves.
   ```

   The script also saves these in `deploy/compose/quickstart-credentials.json`.
   Keep that file private: it also holds a live key. The live key does
   nothing until you connect Stripe; after that, it can charge real cards.
   After an upgrade from v0.12.0 or earlier, the keys in that file stop
   working: make new ones in the dashboard under **API keys**
   ([why](upgrades.md#your-api-keys-stop-working)).

2. Open `http://localhost:8080` in your browser and sign in with that email
   and password. If Hardcount runs on another machine, such as a cloud
   server, first open an SSH tunnel to it from your computer, then open the
   same address:

   ```bash
   ssh -L 8080:localhost:8080 you@server
   ```

   **You see:** Home, with a strip at the top: "Test mode. You're viewing test
   data. No real money moves." Its four cards show zero, because Hardcount has
   no data yet: Credit held, Credit sold, Paid and Usage billed.

## Words on this page

| Word | Meaning |
|---|---|
| Test mode | The side of Hardcount where nothing charges real money. The dashboard opens in it. |
| Meter | Adds up one kind of usage, here AI tokens. |
| Price list | The rates of AI models, built into Hardcount. One call makes a plan from it. |
| Usage event | One "this customer used this much" record that your app sends to Hardcount. |
| Provider cost | What your AI provider, such as Anthropic, charges you per token. |
| Margin | What you billed a customer, minus what their usage cost you, as a percent of what you billed. |
| Top-up | The invoice that sells a customer prepaid credit. Its payment adds the credit. |
| Usage-only key | An API key that can only send usage and read a customer's credit left. Your gateway uses one. |

## Part 2: Run the demo

1. In the same folder (`deploy/compose`), run:

   ```bash
   ./quickstart.sh demo
   ```

   The script reads the test key from `quickstart-credentials.json`. It
   runs the demo in a small throwaway container, so your computer needs no
   curl or jq. The first run downloads that container, which adds a few
   seconds.

   **You see:** ten numbered steps, each ending in a green ✓ line.

The demo checks every step. If one fails, it stops there with a ✗ line that
says what went wrong. So a finished run means each step below worked. The IDs (the `hc_…` values), dates and PDF size differ on every run.

### What each demo step does

1. **Check that Hardcount is running.**

   **You see:** `✓ Hardcount is up at http://localhost:8080`

2. **Load ready-made prices for Claude tokens.** One call makes
   a monthly plan named "AI API" from the built-in price list, with a price
   for each Claude model and each kind of token, and a meter named Tokens. The kinds of token are input, output, cache
   read and cache write. The prices start at Anthropic's public list prices, which you can
   change later. It also saves those list prices as what Anthropic charges
   you. If you run the demo again, this step uses the same plan.

   **You see:** `✓ Prices loaded: a tokens meter, a price for each model and token type, and plan hc_pln_…`

3. **Create a demo customer on the plan.** The customer is "ACME Corp",
   and each run makes a new one. The customer create names the plan, so
   ACME Corp pays for it from today: its first month starts today.

   **You see:** `✓ Customer ACME Corp (hc_cus_…), on plan hc_pln_… from today`

4. **Save what the AI provider charges you per token.** These are made-up
   costs for two models, in place of the list prices step 2 saved. Claude Sonnet 4.5 costs $1.20 per million input
   tokens, $4.50 per million output tokens and $0.05 per million cache-read
   tokens. Claude Haiku 4.5 costs $0.80 per million input tokens and $4.00
   per million output tokens, closer to its price, so it earns you less.
   From now on, Hardcount records your cost on each usage event that arrives.
   Usage that arrived earlier stays without a cost.

   **You see:** `✓ Saved 5 costs for two models. Hardcount now records your cost on each new usage event.`

5. **Sell ACME Corp prepaid credit.** ACME Corp pays $50.00 up front for
   $50.00 of credit. The demo creates the top-up, then records its payment as
   received, the way you record a bank transfer: the quick start takes no
   card payments. The payment issues the top-up as an invoice and adds the
   credit.

   **You see:** `✓ The top-up is now paid invoice HC-000001, and ACME Corp has $50.00 of credit`

6. **Send token usage, the way a LiteLLM proxy sends it.** LiteLLM is a
   proxy that sits between your app and AI providers. The demo sends ten AI
   calls to the same Hardcount address that LiteLLM reports to. Five go to
   Claude Sonnet 4.5. Each used 120,000 prompt tokens (40,000 of them read
   from the cache) and 35,000 output tokens. Hardcount splits it into three
   usage events: 80,000 input, 40,000 cache read and 35,000 output. Five go
   to Claude Haiku 4.5. Each used 120,000 prompt tokens and 50,000 output
   tokens, so Hardcount splits it into two usage events.

   **You see:** `✓ 10 AI calls became 25 usage events, one for each token type in each call`

7. **See what ACME Corp has left.** This is the number your gateway reads to
   decide whether to keep serving ACME Corp: the balance, less the usage not
   invoiced yet and any invoice waiting for credit (none here). The demo reads
   it the way a gateway does, with a usage-only
   key. It makes the key, reads with it, and revokes it, and never prints
   the key.

   **You see:**

   ```text
     balance             $50.00
     usage not invoiced  $5.73
     left                $44.27
   ✓ Checked: left = balance − usage not invoiced. The credit runs down as usage arrives.
   ```

   The balance itself moves only when an invoice draws on the credit, at
   step 10. [Stop usage when credit runs out](stop-usage-when-credit-runs-out.md)
   shows how a gateway uses this number.

8. **Show ACME Corp's invoice so far.** This is the preview: the invoice as
   it will be at the end of ACME Corp's month, priced from the usage so far.
   It creates nothing.

   **You see:**

   ```text
       Tokens (claude-sonnet-4.5 · input)  → $1.20
       Tokens (claude-sonnet-4.5 · output)  → $2.62
       Tokens (claude-sonnet-4.5 · cache_read)  → $0.06
       Tokens (claude-haiku-4.5 · input)  → $0.60
       Tokens (claude-haiku-4.5 · output)  → $1.25
   ✓ So far this month: $5.73, one line per model and token type
   ```

   The Sonnet lines are 400,000 input tokens at $3.00 per million, 175,000
   output tokens at $15.00 per million, and 200,000 cache-read tokens at
   $0.30 per million. The Haiku lines are 600,000 input tokens at $1.00 per
   million and 250,000 output tokens at $5.00 per million. Half a cent
   rounds to the nearest even cent, so $2.625 is $2.62.

9. **Show your margin on ACME Corp.** Only you see this, never the customer.
    It is what the usage bills ($5.73) against what it cost you ($2.76), in
    total and for each model.

    **You see:**

    ```text
      usage   $5.73
      cost    $2.76
      margin  51.9%
        claude-haiku-4.5: cost $1.48  usage $1.85  margin 20.0%
        claude-sonnet-4.5: cost $1.28  usage $3.88  margin 67.1%
    ✓ Checked: the cost matches your rates and usage, and the usage matches the invoice so far
    ```

10. **Issue the invoice now, paid from the credit.** A plan's invoice is
    issued when its month ends. ACME Corp is a test customer, so the demo
    does not wait: it ends ACME Corp's plan, which issues its final invoice
    now, for the usage so far. Usage sent for ACME Corp afterwards is not
    billed. Each run of
    the demo makes a new customer. A usage invoice is paid from credit, so
    the credit pays this one in full and nothing is owed. The
    demo checks that the invoice bills what the preview showed, that its PDF
    renders, and that the credit went down by the invoice's total.

    **You see:**

    ```text
      HC-000002  total $5.73 USD  status paid
        Tokens (claude-sonnet-4.5 · input) - plan ended mid-period  → $1.20
        Tokens (claude-sonnet-4.5 · output) - plan ended mid-period  → $2.62
        Tokens (claude-sonnet-4.5 · cache_read) - plan ended mid-period  → $0.06
        Tokens (claude-haiku-4.5 · input) - plan ended mid-period  → $0.60
        Tokens (claude-haiku-4.5 · output) - plan ended mid-period  → $1.25
      paid from credit $5.73  amount due $0.00
    ✓ The invoice bills what the preview showed, and the PDF renders (34417 bytes)
    ✓ Credit paid the invoice: ACME Corp's credit went from $50.00 to $44.27
    ```

    Each line says "plan ended mid-period" because the demo ends the plan
    before the month is over. Each run makes two invoices, the top-up and
    this one, so the invoice numbers go up by two on each run.

    A real customer's invoice is issued by itself when its month ends, and
    its lines have no "plan ended mid-period". Ending a real customer's plan
    issues their final invoice at once.

At the end, the demo prints two links:

```text
  Open these links to see it in the dashboard (sign in first; it opens
  in test mode, where the demo ran):
    Invoice:  http://localhost:8080/invoices/hc_inv_…
    Customer: http://localhost:8080/customers/hc_cus_…
```

## Part 3: See it in the dashboard

1. Open the **Invoice** link.

   **You see:** invoice HC-000002 for ACME Corp, marked **Paid**, with the
   five token lines and the $5.73 total. To see the PDF, open the **⋯** menu
   at the top right and choose **Preview PDF** or **Download PDF**.

2. Open the **Customer** link.

   **You see:** ACME Corp, with its ended plan under **Plan** behind "1 past
   plan", its two invoices (the top-up and the usage invoice) and $44.27 of
   credit.

3. Look around in the left menu.

   **You see:**
   - **Usage**: the 25 usage events.
   - **Pricing**: the Tokens meter and the AI API plan.
   - **Pricing → Provider costs**: a cost for each Claude model and kind of
     token, with the five from step 4.

Home shows the credit: **Credit sold** $50.00, **Credit held** $44.27 and
**Paid** $50.00, the top-up's payment. The usage invoice adds nothing to
Paid: the credit paid it, and that money was counted when the top-up was
paid.

## Part 4 (optional): See the gate refuse a customer

Before each call, your gateway asks Hardcount's gate whether to serve the
customer. This part asks it about a customer with no credit. It needs `curl`.
Run it in `deploy/compose`, after the demo. If Hardcount runs on another port,
put that port in place of 8080.

1. Read the test key from the file the quick start saved:

   ```bash
   KEY=$(grep -o 'hc_secret_test_[^"]*' quickstart-credentials.json)
   ```

   A gateway asks with its usage-only key. The test key can do everything,
   so it can ask too.

2. Create a customer on the demo's plan. Put the plan's ID that the demo
   printed in step 3 in place of `hc_pln_…`:

   ```bash
   curl -s -o /dev/null -w '%{http_code}\n' -X POST http://localhost:8080/v1/customers \
     -H "Authorization: Bearer $KEY" -H "Content-Type: application/json" \
     -d '{"external_id": "no-credit", "display_name": "No Credit Ltd", "plan_id": "hc_pln_…"}'
   ```

   **You see:** `201`. A `409` means the customer is already there, from an
   earlier run: go on.

3. Ask the gate about it:

   ```bash
   curl -s -G http://localhost:8080/v1/gate --data-urlencode "external_customer_id=no-credit" \
     -H "Authorization: Bearer $KEY"
   ```

   **You see:**

   ```json
   {"serve":false,"reason":"credit_used_up","external_customer_id":"no-credit","currency":"USD","estimated_remaining_cents":0,"past_zero_cents":0,"computed_at":"2026-12-11T04:31:54.003189046Z","age_seconds":0,"ask_again_seconds":4}
   ```

   No Credit Ltd is on a plan and has bought no credit, and a new customer is
   set to stop when its credit runs out. So the gate says not to serve it,
   and your gateway refuses the call. A customer on a plan with credit left,
   as ACME Corp was at step 7, gets `"serve":true` and `credit_left`. ACME
   Corp itself now gets `no_plan`, because step 10 ended its plan.

A top-up serves No Credit Ltd again: once it is paid, the next ask answers
`"serve":true`. Without Stripe, record the top-up's payment, as the demo did
at step 5 ([how](guides/sell-prepaid-credit.md#record-a-payment-you-received)).

## Run it again, stop it, or remove it

| To | Run | You see |
|---|---|---|
| Run the demo again | `./quickstart.sh demo` | The same ten steps, for a new customer and new invoice numbers. |
| Stop Hardcount and keep its data | `./quickstart.sh stop` | "Stopped. Your data is kept. Run ./quickstart.sh to start again." |
| Start it again | `./quickstart.sh` | The same "Hardcount is running." box. |
| Move to a newer release | [Upgrade a quick start](upgrades.md#upgrade-a-quick-start) | The start line names the new version. |
| Stop Hardcount and delete its data (cannot be undone) | `./quickstart.sh destroy`, then type `hardcount-quickstart` when it asks. `./quickstart.sh destroy --yes` skips the question. | "Stopped, and the data of this quickstart install is deleted." |

## If something goes wrong

| What you see | What to do |
|---|---|
| "deploy/compose/.env was not written by quickstart.sh" | This folder holds a Hardcount install made by hand, such as one from [Production on one VM](production-one-vm.md). The quick start leaves it alone. Clone Hardcount into another folder and run `./quickstart.sh` there. If port 8080 is taken, start it with `HARDCOUNT_PORT=9000`. |
| "the quick start in … already uses Docker Compose project hardcount-quickstart" | Every quick start uses that project, so two folders cannot share it. Use Hardcount from the folder the message names, or run `./quickstart.sh destroy` there first. If that folder no longer exists, the message gives the command that deletes its data. |
| "Docker still holds the data of a quick start" | An earlier quick start's database is still in Docker, and this folder has no `.env` that can open it. Run `./quickstart.sh` in the folder that holds its `.env`. If you do not need that data, run the command the message gives, then `./quickstart.sh` again. |
| A message that a port is already in use | Run `./quickstart.sh destroy`, then `HARDCOUNT_PORT=9000 ./quickstart.sh`. The dashboard is then at `http://localhost:9000`. |
| "Hardcount did not become healthy in three minutes." | Read the log lines it prints above that message. |
| "The first login was created earlier, and its password is shown only once." | The file that kept the password, `quickstart-credentials.json`, was removed. If you still have the password, sign in with it. If not, run `./quickstart.sh destroy` and start again. |
| "Hardcount is not running. Run ./quickstart.sh first." | Run `./quickstart.sh`, then the demo again. |
| A ✗ line during the demo | It says which check failed, under the step that failed. [Open an issue](https://github.com/gethardcount/hardcount/issues) with that output. |

The quick start runs the release you cloned. A clone of `main` instead
still starts the release's images, but its demo script and pages can be
ahead of them, and the demo can then fail.

**Next:** do the same from your own code:
[Send usage and get your first invoice](first-invoice.md). You run a LiteLLM
proxy? [Connect it](integrations/litellm.md).

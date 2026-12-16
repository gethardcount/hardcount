# Roadmap

What Hardcount is building now, what comes next, what waits for a reason, and
what it will not build. Plans can change; when they do, this page changes
first. Every shipped change, with its date, is in the
[CHANGELOG](../CHANGELOG.md).

## Now

Making the billing path simpler to read and harder to get wrong, one part at
a time. A part is finished when each thing is done one way, nothing falls
back silently, and what nobody uses is gone.

- **Done:** API keys, the path a request travels, and time: each piece of
  work uses one instant. Subscriptions: a customer has one plan, which bills
  only its usage at the end of each calendar month. Invoices and payments:
  a usage invoice is paid from credit only, and the tax is on the credit
  purchase.
- **Removed on the way,** because only a general subscription product needs
  them. In subscriptions: trials, pausing collection, seat counts, item
  changes in the middle of a period, spend thresholds, base fees, yearly
  plans, scheduled plan changes and cancels. In prices: customer price
  overrides, graduated and package prices. In invoices and payments:
  automatic payment retries, writing off an invoice, and hand-made credit
  notes.
- **After that:** signing in.

The first items under [Next](#next) are built beside this work, one at a
time.

## Next

**Who the next work is chosen for:** a small team that runs its own LLM
gateway, such as LiteLLM, resells model access to its own customers, and
charges their cards through its own Stripe account. That is a bet, not a
finding: if you bill another way and something here is in your way,
[say so](https://github.com/gethardcount/hardcount/issues). Nothing below
works only with LiteLLM. The usage API stays the contract.

In this order:

1. **Usage on the customer's credit page.** Today the page shows the credit
   left and, once you turn it on, **Buy credit**. The period's usage is in
   the JSON at the same token, for your app to show.
2. **Automatic top-ups.** When the balance falls below a level, the
   customer's card is charged for more credit. Today this is your own code,
   from the recipe in the guide
   ([how](guides/sell-prepaid-credit.md#automatic-top-up-with-your-own-code)).
3. **A check against the gateway's own log.** Today you compare Hardcount's
   usage with the gateway's spend log with SQL
   ([how](ops/runbook/litellm-spend-gap.md)).
4. **A price that follows your own provider cost, for any model.** Today a
   markup counts only when a price list writes the prices, for Anthropic's
   and OpenAI's models ([how](ai-pricing.md#ready-made-recipes)).
5. **Billed or not, on each usage event.** The Usage page shows whether an
   invoice billed each event and, if not, why, with a filter. Hardcount records
   it when it invoices the period, so it says what the invoice did. Today
   each event keeps what Hardcount found when it arrived, and Home lists the
   usage that no price bills.
6. **Generated SDKs for Go and TypeScript,** built from
   [`api/openapi.yaml`](../api/openapi.yaml).

## Later

Each item waits until someone using Hardcount needs it:

- More than one plan for one customer, such as one per project. Today a
  customer has one plan.
- An allowance for each user inside one paying account, with a pool the
  account shares.
- Payment methods beyond cards, such as SEPA or ACH debits, on the hosted
  invoice page.
- A second payment processor.
- Splitting the usage table by month, a retention window for old events,
  and a read replica: when an install passes about 50 million events, or
  expects more than 5 million a day ([scale](scale.md#if-you-need-more)).
- A start date on a customer's plan, and currencies with no minor unit,
  such as JPY.
- Billing late usage on the next invoice.
- After a restore, turning a payment whose invoice the restore lost into
  credit for its customer. Today the catch-up lists such a payment, and the
  operator grants the credit or refunds it by hand
  ([restore](ops/restore.md#payments-whose-invoice-the-restore-lost)).
- Importing LLM prices from a public price list. Today the Anthropic and
  OpenAI lists come with each release of Hardcount.
- Two-factor sign-in.
- Data deletion, compliance documents (SOC 2, audit-log retention), and
  roles that limit what a team member can do. Every team member has full
  access today.
- Bulk actions, such as moving many customers to a new plan at once.
- A Helm chart and a Terraform module. Docker Compose is the supported
  install.

## Not building

- Kafka, ClickHouse, Temporal or a fleet of workers. Hardcount stays one server
  program on Postgres, plus Redis in production. Past one table's limits,
  the plan is to split the Postgres table by month.
- Stripe Billing or Stripe Invoicing as a second record of each invoice.
- A licence key or an enterprise edition. Hardcount stays MIT, with one
  edition.
- Entitlements (feature gating), and usage caps other than the stop at zero.
  Hardcount never refuses usage: the gate tells your gateway when a
  customer's credit has run out, and the gateway refuses the call. This is
  looked at again if two or more teams using Hardcount ask for feature
  gating.
- A plugin system.
- Plan phases, plan versions, an XML catalog, several API versions side by
  side, or GraphQL beside REST. Because prices are set per plan, keeping
  customers on an old price means a separate plan.
- A double-entry accounting ledger or revenue recognition.
- Duplicate checks that are optional or that expire.
- Money in floating-point numbers.
- Charging a card again, with a new Stripe idempotency key, while Stripe may
  still finish a first charge whose result was unclear. Hardcount asks
  Stripe to take the money only after the invoice names the payment. When
  the answer is unclear, it reads that payment at Stripe by its ID. A new
  key is used only when the first payment cannot take money: Stripe says it
  failed, it is canceled at Stripe, or Stripe was never asked to take it
  ([why](adr/137-charge-stamps-invoice-before-confirming.md)).
- Coupons, a portal where customers manage their own subscription, quotes,
  contracts and minimum spend.
- Telemetry of any kind.
- Docs kept outside this repo. The pages on gethardcount.com/docs are
  built from this repo's `docs/`.

## Shipped recently

Some of these were removed later: [Now](#now) lists what.

December 2026, v0.15.0:

- **A plan bills usage from the instant it starts,** not from 00:00 that day. A charge that stopped before it asked Stripe to take the money holds its invoice for 5 minutes at most ([upgrade notes](upgrades.md#upgrade-to-v0150)).

December 2026, v0.14.0:

- **OpenAI usage bills as OpenAI charges it:** a prompt over 272,000 tokens at the long-context rates, cache writes on GPT-5.6 and later, and the GPT-6 models in the price list. A model's name is priced only as that model ([upgrade notes](upgrades.md#upgrade-to-v0140)).

December 2026, v0.13.0 (see the [changelog](../CHANGELOG.md)):

- **Usage invoices are paid from prepaid credit only, and the tax is on the credit purchase** ([upgrade notes](upgrades.md#upgrade-to-v0130)).
- **Customers buy credit on their credit page,** which shows what they have left ([how](guides/sell-prepaid-credit.md#let-customers-buy-from-their-credit-page)).
- **A gate your gateway asks before each call,** and a LiteLLM plugin that asks it and refuses a customer whose credit has run out ([how](stop-usage-when-credit-runs-out.md)).
- **Prices at your markup over the Anthropic and OpenAI price lists,** updated from the list on the plan's page ([how](ai-pricing.md#ready-made-recipes)).
- **The low-credit warning counts usage not yet invoiced** ([events](api/webhook-events.md)).
- **Usage that no price bills,** listed on Home and reported by the `usage.unpriced` webhook.
- **A customer has one plan, which bills its usage at the end of each calendar month.** What only a general subscription product needs is removed: base fees, yearly plans, scheduled plan changes and cancels, customer price overrides, graduated and package prices, automatic payment retries, write-offs and hand-made credit notes.

November 2026, v0.12.0:

- **A subscription holds one plan** ([upgrade notes](upgrades.md#upgrade-to-v0120)).
- **A plan's terms hold still once it is used:** its base fee and billing timing are fixed, and a customer has at most one active subscription on a plan.
- **Charging an invoice says why it did not:** Collect refuses an invoice's state with `409` and a code for each cause, and answers `503` when it could not reach Stripe at all ([errors](api/errors.md#409-conflict)).

November 2026, v0.11.0:

- **Prepaid credit is sold as a top-up.** An invoice for credit that the customer pays by card on its page, issued when it is paid. Unused credit can be refunded, and money returned in Stripe takes its credit back ([guide](guides/sell-prepaid-credit.md)).
- **A gateway's usage-only key reads a customer's live credit balance,** so one key reports usage and tells the gateway when to stop serving ([how](stop-usage-when-credit-runs-out.md)).
- **What only a general subscription product needs is removed:** test clocks, trials, pausing collection, a cancel on a chosen date, item changes in the middle of a period, item quantities and spend thresholds ([upgrade notes](upgrades.md)).
- **The dashboard's first steps follow the path:** connect Stripe, make a gateway key, set prices, put a customer on a plan, sell credit. The demo sells credit too.

November 2026, v0.9.1 to v0.10.0:

- **Each API route states who may call it,** and a request that was refused no longer holds its `Idempotency-Key`.
- **Draft subscriptions and the `X-API-Key` header are removed.** A subscription starts when it is created, and a key is sent as `Authorization: Bearer`.
- **A restored database catches up with Stripe before it serves.** After a restore, Hardcount refuses to start until `hardcount restore catch-up` has applied every payment, refund, dispute and saved card Stripe recorded since the backup ([ADR-135](adr/135-restore-refuses-to-serve-until-caught-up.md)).
- **A refund made in the Stripe dashboard is recorded.** It becomes a credit note when it plainly fits the invoice, so the documents and Stripe Tax match the card; otherwise the invoice shows a notice ([ADR-134](adr/134-refunds-made-in-stripe-are-recorded.md)).
- **A usage-only API key for LiteLLM and other gateways.** It sends usage events ([key types](api-keys.md#key-types)). The platform key type and `/v1/tenants`, which nothing could use, are removed ([ADR-133](adr/133-api-key-types-secret-and-ingest.md)).

October 2026, v0.9.0 ([everything it changes](../CHANGELOG.md)):

- **Velox is now Hardcount.** Binaries, settings, key and id prefixes, images, metrics, headers and the cookie carry the new name. v0.9.0 installs fresh: it refuses a database an earlier build made.
- **Usage prices are set per plan.** Two plans can charge different rates for one meter. A price is `per_unit`, `graduated` or `package`, and a change applies from each subscriber's next billing period. The base fee stays locked while a subscription uses the plan; to change it, make a new plan ([ADR-130](adr/130-usage-prices-belong-to-the-plan.md)).
- **A meter has one aggregation,** fixed once it has a usage event. Its `key` is now `event_name`.
- **A usage event says when it will not be billed.** The 201 and each batch result carry a `billing_status`: no price takes it, the plan does not price its meter, no subscription covers its time, or its period was already invoiced.
- **Prepaid credit carries its currency** and pays only invoices in that currency ([ADR-129](adr/129-credit-carries-its-own-currency.md)).
- **3-D Secure is not a decline.** A card payment the bank wants the customer to confirm is no longer treated as a declined card.
- **Migrations run with goose.** A failed migration leaves nothing to repair by hand, and `hardcount migrate force` is gone.
- **One shape for the API.** Lists answer `{data, total}`, every error uses one envelope, request bodies with an unknown field are refused, and publishable API keys are removed.
- **The first-invoice guide runs in CI** on every pull request, and each output is checked against the page.

October 2026 (v0.5.0 to v0.8.2):

- **Try it with one script.** `deploy/compose/quickstart.sh` starts Hardcount from the published images and prints a login, and `./quickstart.sh demo` runs AI token usage through to an invoice.
- **Usage that arrives a little late is billed.** An invoice is built an hour after its period ends (`INVOICE_GRACE_PERIOD`), so usage that arrives a little late still counts.
- **New accounts retry failed payments.** Each new account starts with a retry policy in each mode.
- **Live credit balance.** `GET /v1/credits/balance/{customer_id}/live` and the public cost page show how much prepaid credit a customer has left, including usage not yet invoiced.
- **LiteLLM usage for a customer that does not exist yet is kept.** Hardcount holds it and shows it on the Usage page. Create the customer, then release it once.
- **Issued invoices do not change.** An invoice or credit note keeps the customer and company details it was issued with.
- **Release images for ARM and Intel/AMD**, signed with cosign.

July to September 2026:

- Prepaid commits (credit the customer pays for up front), drawn down by
  later invoices.
- Provider cost tables and per-customer margin.
- Team invites.
- Safer handling of card charges whose outcome is unclear, and of unpaid invoices.
- An automated check that runs the money consistency rules in CI.
- Running several copies of Hardcount at once, with background jobs handed over in seconds when one stops.

**Next:** try it on your computer with the [quick start](quick-start.md).

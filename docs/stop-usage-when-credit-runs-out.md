# Stop usage when credit runs out

This page is for customers who pay in advance with prepaid credit. It shows how
your gateway stops serving one of them when the credit is used up. The short
version: before a call, ask the gate, and refuse the customer when it says so. For
LiteLLM, a plugin does this
([how](integrations/litellm.md#6-stop-a-customer-whose-credit-has-run-out)).

**How far past zero a customer goes** is what they spend in a second, times the
seconds until your gateway hears "no". That is a few seconds for most customers,
and about half a minute for one with a million usage events in the period. Two cases make
it longer. While Hardcount cannot read a customer's figure, it gives their last
answer for up to 5 minutes, also when that answer says serve. And when Hardcount
does not answer at all, your gateway serves or refuses, as you choose
([how far](#how-far-past-zero-a-customer-can-go),
[when Hardcount is down](#when-hardcount-or-postgres-is-down)).

What the customer sees, from the cut-off to paying again, is
[below](#what-the-customer-sees-when-their-credit-runs-out).

## Hardcount records usage. It never refuses it.

Hardcount accepts every usage event you send, including for a customer who has
no credit left. It does not block, throttle or reject usage. Whether a call is
served is decided at your gateway, and the gate tells it.

This is deliberate. A billing system that goes down, or answers slowly, should
not take your product down with it. So your gateway also needs a rule for when
Hardcount cannot answer ([below](#when-there-is-no-answer)).

## Which customers are gated

Each customer has a switch, **Stop when credit runs out**: on their page under
**Edit**, `stop_when_credit_runs_out` in the API. The gate refuses a customer
whose switch is on once their credit is used up.

- **A new customer has it on.** Turn it off for one you let use more than
  their credit. The gate then serves them past zero, and no card is charged
  for that usage. Their usage invoice stays due until they next buy credit
  or you grant them some, which pays it first, or until you record a payment
  on a top-up for money they sent another way.
- **A customer from before the release that added it has it off.** Turn it on
  for your prepaid ones.

Prepaid credit is a prepaid commit (credit they pay for up front) or a credit
grant (credit you add to their balance).

## Ask the gate

With the usage-only key your gateway sends usage with (`ingest` in the API,
[make one](api-keys.md#key-types)):

```bash
export HARDCOUNT=http://localhost:8080
export HARDCOUNT_INGEST_KEY=hc_ingest_test_…
curl -s -G "$HARDCOUNT/v1/gate" --data-urlencode "external_customer_id=acme-1" \
  -H "Authorization: Bearer $HARDCOUNT_INGEST_KEY"
```

**You see:**

```json
{
  "serve": false,
  "reason": "credit_used_up",
  "external_customer_id": "acme-1",
  "currency": "USD",
  "estimated_remaining_cents": 0,
  "past_zero_cents": 58,
  "computed_at": "2026-12-01T09:30:00Z",
  "age_seconds": 3,
  "ask_again_seconds": 2
}
```

Serve the customer when `serve` is true. Use your gateway's usage-only key.
Hardcount finds the customer as it does for your usage, and looks at the credit
in the currency they are invoiced in.

| `reason` | `serve` | Means |
|---|---|---|
| `credit_left` | true | Credit is left |
| `not_gated` | true | The customer's switch is off |
| `credit_used_up` | false | No credit is left |
| `no_plan` | false | The customer has no plan, so their usage is not billed |
| `unknown_customer` | false | No customer has this ID in this account and mode |
| `archived_customer` | false | The customer is archived |
| `no_customer` | false | The parameter is missing or empty |

**How long an ask takes.** One is answered in a few milliseconds when Hardcount
holds the customer's figure, and within 2 seconds when it has to be read. Set
your client's timeout above that.

**Keep an answer for `ask_again_seconds`,** 1 to 5 seconds. Asking sooner gives
the same answer, unless the customer changed.

**What shows on the next ask, on every server copy:** a change of the customer's
credit (a grant, an adjustment, a top-up's payment or refund, a void, a credit
note, an invoice), of their subscriptions and billing periods, of their switch,
and an archive. While the new figure is read, for up to 2 seconds, the ask
waits. Then it gets the figure from before, and the next ask gets the new one.

**What shows later:** usage, and a grant's expiry. A new read is due after 10
times as long as the last read took: at least 5 seconds, at most 4 minutes. The
first ask after a read is due starts the read, and still gets the old figure.

**After a quiet spell,** that old figure can be up to 5 minutes old, so the first
answer can say serve for a customer who is past zero. `age_seconds` says how old
it is. The next ask, about a second later, gets the new figure once the read has
ended.

### How far past zero a customer can go

At the longest, for a customer your gateway keeps asking about, the usage of this
much time: the wait until the figure is read again, the read, the time your
gateway keeps the answer, and the time a finished call takes to reach Hardcount.
After a quiet spell, asks can get the old figure until the new read ends, and your
gateway keeps each such answer for 1 second.

Most often it is less. In 40 tries, a customer with few events that kept calling,
its usage reported at once, was refused 1 to 7 seconds after it passed its credit.
Half were refused within 4.

For a customer with 100,000 events in the period, whose read takes 0.2 seconds, at
the longest: 5 + 0.2 + 5 seconds, and 5 more if your gateway sends usage every 5 seconds. At 2
calls a second of $0.01 each, that is about 15 seconds and $0.30. With 1,000,000
events, whose read takes 1.7 seconds, it is about 29 seconds and $0.58. A
customer with as many events who spends $1.00 a second, such as 2 calls a second
of $0.50 each, goes about $29 past zero in those 29 seconds.

While a customer's read fails, Hardcount gives their last answer until it is
5 minutes old, also when it says serve.

Usage past the balance is invoiced when the period closes. No card is charged for
it: the invoice stays due, the gate counts its amount due against the credit, and
the customer's next credit purchase pays it. `past_zero_cents` says how far past
zero the customer has gone.

### When there is no answer

| Status | Means | What your gateway does |
|---|---|---|
| `429`, `5xx`, no answer | Hardcount cannot answer now | Use the last answer you kept for the customer, up to an age you choose. Past that, serve or refuse: your choice. |
| `401`, `403`, `422` | You are calling it wrong | Fix the call. Never serve because of one: it is the same on every ask. |

A key that is wrong or revoked answers `401`. A misspelled parameter answers
`422`, not `no_customer`.

`503` with code `gate_unavailable` means that no figure younger than 5 minutes is
held, and the read failed or takes over 2 seconds. A customer with much usage can
meet it on the first ask after a restart, on each server copy, and after 5
minutes with no ask about them. The read goes on, and a later ask gets its
answer. A read is cut off at 30 seconds, so a customer whose read takes longer
always meets it. When Hardcount's database is down, every ask answers `503` with
code `authentication_unavailable`: Hardcount cannot check your key.

### When Hardcount or Postgres is down

| What is down | The gate | The LiteLLM plugin, by default | Usage sent meanwhile |
|---|---|---|---|
| Hardcount: stopped, restarting or out of reach | No answer, or a `502` from a proxy in front of it. After a restart it holds no figures, so a customer with much usage can get `503` `gate_unavailable` on the first ask ([above](#when-there-is-no-answer)). | Uses the customer's last answer while it is under 5 minutes old (`HARDCOUNT_LAST_ANSWER_SECONDS`). With none, it serves (`HARDCOUNT_ON_ERROR=serve`). | Not taken. With the retry settings of [step 3](integrations/litellm.md#3-add-hardcount-to-the-proxy-config), LiteLLM tries again for up to 75 seconds, or about 20 when its queue is full, then drops it ([how](integrations/litellm-reference.md#what-litellm-sends-again-and-what-is-lost)). |
| Postgres | `503` `authentication_unavailable` on every ask: Hardcount cannot check the key. | The same as no answer. | `503` `authentication_unavailable`. LiteLLM drops or retries it as above. |

- **To refuse while Hardcount cannot answer,** set `HARDCOUNT_ON_ERROR=refuse`
  in the plugin: a customer with no recent answer then gets `503`, or `424` on
the routes LiteLLM gates through its deployment hook. Serving
  costs you their usage past zero; refusing stops customers who still have
  credit. Your own gateway makes the same choice ([above](#when-there-is-no-answer)).
- **Usage your own app sends:** send it again with the same idempotency key
  until Hardcount accepts it. It is counted once.
- **Usage LiteLLM dropped** is found by comparing Hardcount's usage with
  LiteLLM's spend log, and sent again from it
  ([LiteLLM spend gap after an outage](ops/runbook/litellm-spend-gap.md)).

### How many customers

- **Asks:** no limit. A gateway with 1,000 active customers, asking about each
  every 2 to 5 seconds, sends 200 to 500 asks a second.
- **Reads:** 5 figures at once for each server copy, all accounts together. A
  customer who is asked about takes the time of one read in each 5 seconds, or
  in each 10 reads' time when that is longer. Past that, figures are read later
  than they are due, and first asks answer `503`.

## What the customer sees when their credit runs out

Hardcount sends the customer nothing when their credit runs low or runs out.
What they see comes from your gateway, then from their credit page:

| When | What the customer sees |
|---|---|
| Their credit runs low | Nothing from Hardcount. Once you set a level under **Settings → Invoicing**, `credit.balance_low` goes to your webhook, and telling the customer is up to you. |
| Their credit is used up | Their calls are refused. Through the [LiteLLM plugin](integrations/litellm.md#6-stop-a-customer-whose-credit-has-run-out), a call answers `402` with `{"error":{"message":"Your prepaid credit is used up. Top up to continue.","type":"invalid_request_error","param":null,"code":"402"}}`. With `HARDCOUNT_TOP_UP_URL` set, the message ends "Top up at <your address>." |
| Their month's invoice, if credit did not cover it | Once email is set up, the invoice by email, once, saying the amount due is taken from their next credit purchase. Its page has no **Pay** button. |
| They buy credit | Their credit page, or a top-up you send them. The credit page shows how far past zero they are, such as "$0.80 past zero. Your next credit purchase pays it first." |
| Their payment goes through | The credit first covers what they used past zero. Your gateway serves them at its next ask: a credit change shows on the next ask, and a gateway keeps an answer for at most 5 seconds. |

**Put the customer's credit page in the refusal your own gateway shows,** so
the customer knows where to buy. `page_url` from
[this call](guides/let-customers-buy-credit.md#turn-on-the-credit-page) is that address.
It is shown only once, so store it for each customer when you make it. The
LiteLLM plugin's `HARDCOUNT_TOP_UP_URL` is one address for every customer,
such as your own billing page that sends each customer to theirs.

## The live balance

To hold a figure of your own instead, read the live balance in the background
and decide from it yourself. Gate on the entry in the currency you bill the
customer in: credit pays only invoices in its own currency. Hardcount writes
currencies in capitals, such as `USD`. A customer with no credit has a
figure of 0, and `past_zero_cents` says how far their usage has gone past it.

```
GET /v1/credits/balance/{customer_id}/live
Authorization: Bearer <usage-only key>
```

Use the usage-only key your gateway sends usage with. A secret key can make
it too.

`customer_id` is Hardcount's ID for the customer (`hc_cus_…`), not your
external ID. Look it up once with a secret key, since a usage-only key
cannot read customers, and keep it:

```bash
curl -s "$HARDCOUNT/v1/customers?external_id=acme-1" \
  -H "Authorization: Bearer $HARDCOUNT_KEY" | jq -r '.data[0].id'
```

**You see:** the customer's ID, such as `hc_cus_…`.

The read answers:

```json
{
  "customer_id": "hc_cus_…",
  "balances": [
    {
      "currency": "USD",
      "balance_cents": 4000,
      "waiting_for_credit_cents": 0,
      "unbilled_usage_cents": 1000,
      "estimated_remaining_cents": 3000,
      "past_zero_cents": 0
    }
  ],
  "computed_at": "2026-10-13T09:30:00Z"
}
```

`balances` has one entry per currency: each currency the customer holds
credit in, each currency a usage invoice waits for credit in, and the currency
their active subscription will invoice usage in.
No entry in the customer's currency means no credit in it.

| Field | Meaning |
|---|---|
| `currency` | The currency of the entry. |
| `balance_cents` | The credit the customer can spend now in this currency: the ledger balance, which moves when an invoice draws on it. A grant that is past its expiry date is not counted. |
| `waiting_for_credit_cents` | What the customer's issued usage invoices still have to draw. The billing run draws it from the balance, or from credit added later when the balance does not cover it. |
| `unbilled_usage_cents` | What the usage of the current period will cost when it is invoiced in this currency. |
| `estimated_remaining_cents` | The balance minus the two above it, never below zero. Gate on this. It is the gate's figure. |
| `past_zero_cents` | How far past zero the customer has gone: `waiting_for_credit_cents` plus `unbilled_usage_cents` less `balance_cents`, when that is above zero. Their next credit purchase pays it first. |
| `computed_at` | When Hardcount worked the figures out. |

Here the customer has $40.00 of credit and $10.00 of usage not invoiced
yet: 4,000 − 1,000 = 3,000 cents, so $30.00 is left.

A customer ID that is not in your account and mode answers `404`.

At most one of `estimated_remaining_cents` and `past_zero_cents` is above
zero: `estimated_remaining_cents` − `past_zero_cents` = `balance_cents` −
`waiting_for_credit_cents` − `unbilled_usage_cents`.

### Poll it and cache it

Each call adds up the customer's usage for the period, so it slows as usage
grows. On one laptop: 0.1 to 0.3 s at 100,000 events in the period, 0.9 to 1.7 s
at 1,000,000, once 8.9 s
([how to measure it](../internal/billing/live_balance_timing_integration_test.go)).
The read gives up after 30 seconds. Measure your largest customers first.

So treat it as a background read:

- Poll once a minute for each prepaid customer who has sent usage since
  your last poll.
- Keep polling each customer you are refusing, too. A refused customer sends
  no usage, so a poll that follows usage alone would never look at them
  again.
- Store `estimated_remaining_cents` with its `computed_at` in your own cache
  (Redis, memory, your database), with no expiry time.
- Before you serve a request, read your cache, not Hardcount.

A stored zero must stay until a later read replaces it. If the entry expires,
or your cache drops it, a customer you were refusing is served again. So
write the entry only after a read that worked, and never let a missing entry
turn a refused customer back on.

**Decide how old a figure may be.** A read can fail, and a failed read
leaves the last figure in place. So pick an age, `STALE_AFTER` in the poller
below: a figure older than that, by its `computed_at`, says nothing, and you
treat the customer as unknown. Refuse them, or serve them and alert
yourself: your choice. Set it above the time one loop takes, so a working
poller never lets a figure reach it.

**How far past zero a customer can go:** the usage of the figure's age.
While reads work, that is one loop: the poll interval plus the time it takes
to read every customer, and each read takes longer as a period's events grow
(above). When reads fail, it is at most `STALE_AFTER` if you refuse a
customer you cannot vouch for; if you serve them, it has no bound until a
read works again. Add the gaps in
[What the figure leaves out](#what-the-figure-leaves-out). Poll faster for a
customer who is close to zero if that matters to you.

#### How often you can poll

Hardcount does not limit the reads. The poller below reads one customer at a
time. If one loop takes longer than you want, send several reads at once. A
`429` comes only from a limit in your own proxy
([Rate limits](api/rate-limits.md)).

#### A poller you can run

This script uses only Python's standard library (Python 3.8 or later). It
reads each customer once a minute, keeps the last good figure with its
`computed_at`, and prints what your request path would decide: from a
figure up to five minutes old, else from your choice for a customer it
cannot vouch for.

```python
"""Poll each prepaid customer's live credit balance and keep the last good figure."""
import json
import os
import sys
import time
import urllib.error
import urllib.request
from datetime import datetime, timezone

HARDCOUNT = os.environ["HARDCOUNT"]
KEY = os.environ["HARDCOUNT_INGEST_KEY"]   # the usage-only key your gateway sends usage with
CURRENCY = sys.argv[1].upper()           # the currency you bill these customers in
CUSTOMERS = sys.argv[2:]                 # Hardcount customer IDs: hc_cus_…
STALE_AFTER = 300                        # seconds: an older figure says nothing
ON_UNKNOWN = "refuse"                    # or "alert": serve, and tell yourself
remaining = {}                           # your cache, no expiry: (cents, computed_at in Unix seconds)


def read_remaining(customer_id):
    """(estimated_remaining_cents, computed_at), or None when the read failed."""
    req = urllib.request.Request(
        f"{HARDCOUNT}/v1/credits/balance/{customer_id}/live",
        headers={"Authorization": f"Bearer {KEY}"})
    for _ in range(3):
        try:
            with urllib.request.urlopen(req, timeout=35) as resp:
                body = json.load(resp)
        except urllib.error.HTTPError as err:
            if err.code == 429:   # a limit in your proxy: wait as long as it says
                time.sleep(int(err.headers.get("Retry-After", "1")))
                continue
            print(f"{customer_id}: HTTP {err.code}, kept the last figure", file=sys.stderr)
            return None
        except (OSError, ValueError) as err:   # no answer, a timeout, or not JSON
            print(f"{customer_id}: {err}, kept the last figure", file=sys.stderr)
            return None
        entry = next((b for b in body["balances"] if b["currency"] == CURRENCY), None)
        computed = datetime.strptime(body["computed_at"][:19], "%Y-%m-%dT%H:%M:%S")
        return ((entry["estimated_remaining_cents"] if entry else 0),   # no entry: no credit
                computed.replace(tzinfo=timezone.utc).timestamp())
    return None


def may_serve(customer_id):
    """Your request path reads only the cache, never Hardcount."""
    figure = remaining.get(customer_id)
    if figure is None or time.time() - figure[1] > STALE_AFTER:   # never read, or too old
        if ON_UNKNOWN == "alert":
            print(f"{customer_id}: no figure under {STALE_AFTER} s old, serving", file=sys.stderr)
        return ON_UNKNOWN == "alert"
    return figure[0] > 0


while True:
    for customer_id in CUSTOMERS:
        figure = read_remaining(customer_id)
        if figure is not None:        # store only a read that worked
            remaining[customer_id] = figure
        cents = remaining.get(customer_id, (None,))[0]
        print(f"{customer_id} remaining={cents} serve={may_serve(customer_id)}", flush=True)
    time.sleep(60)
```

Save it as `poll_credit.py` and run it with the currency and the customer
IDs to poll:

```bash
export HARDCOUNT=http://localhost:8080
export HARDCOUNT_INGEST_KEY=hc_ingest_test_…   # the usage-only key your gateway sends usage with
python3 poll_credit.py USD hc_cus_…
```

**You see,** once a minute, one line per customer, such as:

```text
hc_cus_… remaining=3000 serve=True
```

In your app, keep `remaining` in a shared cache instead of the script's
dictionary, and call `may_serve()` from the request path. The age is
measured against `computed_at`, Hardcount's clock, so keep your server's
clock in sync with it.

### When the read fails

The read answers `500` when Hardcount cannot work the figure out,
including when it is cut off at 30 seconds. It never returns part of a
figure.

- Keep the last figure you stored for that customer. Do not clear it. Once
  it is older than `STALE_AFTER`, treat the customer as unknown.
- Go on to the next customer. One failed read must not stop the loop.
- Alert yourself. A read that fails for the same customer every time does
  not right itself. It answers `500`; the cause is in Hardcount's log line
  `get live credit balance` for that `customer_id`.

### A top-up shows at once

Hardcount stores nothing for this read. It works the figure out again on every
call. When you grant credit, the next read already includes it, so poll that
customer again straight after a top-up and update your cache.

## What the figure includes

The gate and the live balance use one figure; the gate also reads it again when
a period closes during the read (below).

- Every credit grant, adjustment and expiry.
- Every invoice that has already drawn on the credit.
- Every usage invoice still to draw on it: a closed period's, or a cancel's.
  So a customer with one of those unpaid, such as one their credit did not
  cover, has nothing left after a top-up smaller than what it owes: that
  invoice draws the credit first.
- The metered usage of the current period, priced with the same rules the
  invoice will use.

**A grant that has passed its expiry date is not counted**, even before
Hardcount writes the expiry to the ledger. Hardcount waits to write it while
an invoice can still draw on the grant. That is the invoice of a period that
ended before the expiry date, while it is not made yet or not settled yet.
Until then, `balance_cents` here is lower than the balance
`GET /v1/credits/balance/{customer_id}` returns.

## What the figure leaves out

The figure is an estimate. It can read higher than what the customer really
has left, because these are not subtracted:

- **Usage sent after a period has ended and before Hardcount has closed it.**
  Hardcount closes a period on the first billing run after
  `INVOICE_GRACE_PERIOD` has passed, so this gap lasts 1 to 2 hours by
  default ([late usage](concepts/usage-events.md#late-usage)).
- **Credit that expires before the period ends.** It counts as spendable
  until its expiry date. If the period's invoice is issued after that date,
  the invoice cannot draw on it.
- **An invoice made while the read runs.** The read takes the balance and
  the usage in separate steps. When a period closes in between, one answer
  can take the balance from before that invoice drew on it and the usage
  from after it, so the invoice's usage is counted in neither. The next read
  is right again. The gate sees the close and reads again.

It can read lower than the truth in two cases:

- **A period has ended and its invoice is not built yet.** This lasts
  through `INVOICE_GRACE_PERIOD`. It lasts longer when Hardcount failed to
  close the period and is waiting to try again. During this time, the
  estimate already subtracts that period's usage. But it no longer counts
  credit that expired after the period ended, although that period's
  invoice still draws on that credit
  ([why](adr/071-credit-expiry-retires-the-block.md)).
- **The same after the close,** until that invoice has drawn: it is
  subtracted, and the expired credit it draws on is not counted.

Usage sent for a customer who has no active subscription is recorded but not
priced, so it does not lower the figure. Nor does usage that no price of
the plan takes, such as a model with no price: it is recorded and not
billed (`billing_status: "no_price"`). So a customer with credit left is
served however much of it they send. The gate asks about the customer, not
the model: one whose credit is used up is refused for every model.
Home's **Usage no price bills** card lists it
([price it](ai-pricing.md#price-a-model-the-list-does-not-cover)).

If these gaps matter for your product, stop serving a little above zero
rather than at zero.

## Do not use the credit webhooks for this

`credit.balance_low` follows the live figure, but is checked about once a
minute. `credit.balance_depleted` and `credit.balance_recovered` follow the
settled balance, which moves when an invoice, grant, adjustment or expiry is
written, not when usage arrives, so they can fire weeks after the credit ran
out. Use them for top-up reminders, and the gate to decide whether to serve
([which balance each follows](webhooks.md#which-balance-each-credit-event-follows)).

<a id="the-same-figure-on-the-public-cost-page"></a>

## The same figure on the credit page

The customer's credit page shows their credit left from this figure, and how
far past zero they are. For your own app, the same figures are at
`GET /v1/public/cost-dashboard/{token}`: the live balance's five numbers for
each currency, in its `credits` array.

**Next:** how credit is granted, used and expired: [Credits](concepts/credits.md).
Remind customers to top up with the [credit webhooks](webhooks.md#credit-datacredit_balance).

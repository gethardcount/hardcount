# Automatic top-up with your own code

Hardcount does not top up a customer's credit by itself yet. Your code can:
when the customer's credit runs low, create a top-up and charge their saved
card. This page has the event to listen for, and a handler to copy.

## Before you start

- Hardcount running, with its address in `HARDCOUNT` and a test secret key
  in `HARDCOUNT_KEY` ([first invoice](../first-invoice.md#before-you-start)).
- A webhook endpoint in your app that checks the signature
  ([Receive webhooks](receive-webhooks.md)).
- Customers with a saved card, and Stripe connected
  ([Connect Stripe](connect-stripe.md)).
- **Settings → Invoicing → Credit low-balance alert** set. With none, the
  low-credit event is never sent.

## The event

It is `credit.balance_low`
([its message](../api/webhook-events.md#creditbalance_low)). Its
`data.live_balance` is what the customer can still spend, in its
`estimated_remaining_cents`. `data.credit_balance` names the customer
(`customer_id`) and the `currency`, and `data.threshold_cents` is your
threshold.

- **The threshold** is **Settings → Invoicing → Credit low-balance alert**
  (`credit_balance_low_threshold_cents`). It is one number for the whole
  account, applied in each currency's own units, not one per customer.
  Home lists the settled balances below it, and the ones that ran out, under "needs attention", so its list
  can differ from the customers the event warned about.
- **It follows the live figure**: what the customer can still spend with
  their usage not invoiced yet, in the currency they are invoiced in.
  Hardcount checks it about once a minute
  ([which balance each event follows](../webhooks.md#which-balance-each-credit-event-follows)).
- **It fires once per crossing:** when a check finds the figure below the
  threshold. Further spending below the threshold sends nothing more, until
  a check finds the figure at or above it again. A top-up too small to reach
  the threshold sends nothing.
- `credit.balance_depleted` fires when a currency's settled balance reaches
  zero or less, with or without a threshold: when an invoice draws the
  credit, or credit expires, is deducted or is revoked. After a low warning whose top-up was not paid, it is
  the next event that comes, so the handler below takes both.
- **`data.reason` says why it fell:** `refund`, `usage`, `expiry` or
  `adjustment`. On `credit.balance_low` it is `refund` when a refund
  revoked credit since the last check, and otherwise `usage` when the customer
  sent usage. Top up only on `usage`. `refund` is credit a
  top-up bought, revoked because its money went back to the customer: a
  refund, or a dispute the bank won. Pausing the customer's key is right
  whatever the reason.

## The handler

This Python handler uses only the standard library, and `verify_hardcount_signature` from
[Receive webhooks](receive-webhooks.md#check-the-signature-in-your-code).
Call `on_webhook` from your web framework's route with the raw request body
and the `Hardcount-Signature` header, and answer with the status it returns.

```python
import collections, json, os, threading, urllib.error, urllib.request

HARDCOUNT, KEY = os.environ["HARDCOUNT"], os.environ["HARDCOUNT_KEY"]
SECRET = os.environ["HARDCOUNT_WEBHOOK_SECRET"]  # whsec_…, shown when the endpoint is made
SELL = {"unit_amount_cents": 5000, "commit_granted_cents": 5000}  # what one top-up sells
handled = set()  # event ids you acted on: keep them in your database
linked = set()   # top-ups whose payment link you emailed: keep them in your database
# One event per customer at a time. With more than one worker or process,
# use a lock in your database instead.
locks = collections.defaultdict(threading.Lock)

def api(method, path, body=None, key=None):
    headers = {"Authorization": f"Bearer {KEY}", "Content-Type": "application/json"}
    if key:
        headers["Idempotency-Key"] = key
    req = urllib.request.Request(f"{HARDCOUNT}/v1{path}", None if body is None else json.dumps(body).encode(), headers, method=method)
    try:
        with urllib.request.urlopen(req) as r:
            return r.status, json.load(r)
    except urllib.error.HTTPError as e:
        return e.code, json.load(e)

def on_webhook(raw: bytes, signature: str) -> int:
    if not verify_hardcount_signature(raw, signature, SECRET):
        return 400
    event = json.loads(raw)
    data = event["data"]
    if event["event_type"] not in ("credit.balance_low", "credit.balance_depleted") or event["id"] in handled:
        return 200
    if data["reason"] != "usage":  # never top up for revoked credit
        return 200
    cus, cur = data["credit_balance"]["customer_id"], data["credit_balance"]["currency"]
    enough = data.get("threshold_cents", 1)  # balance_depleted has no threshold: any credit is enough
    with locks[cus]:
        live = api("GET", f"/credits/balance/{cus}/live")[1]["balances"]
        if not any(b["currency"] == cur and b["estimated_remaining_cents"] >= enough for b in live):
            drafts = api("GET", f"/invoices?customer_id={cus}&status=draft")[1]["data"]
            topup = next((i for i in drafts if i["billing_reason"] == "topup" and i["currency"] == cur), None)
            if topup is None:
                line = {"description": "Prepaid credit", "quantity": 1, **SELL}
                status, topup = api("POST", "/invoices", {"customer_id": cus, "currency": cur, "line_items": [line]},
                                    key=f"topup-create-{event['id']}")
                if status != 201:
                    return 500  # keep the event: Hardcount sends it again
            status, inv = api("POST", f"/invoices/{topup['id']}/collect", key=f"topup-collect-{topup['id']}")
            if status != 200 or inv["status"] != "paid":
                status, body = api("GET", f"/invoices/{topup['id']}")  # decide from the top-up, not the answer
                if status != 200:
                    return 500
                inv = body["invoice"]
                if inv["status"] == "draft" and inv["payment_status"] == "unknown":
                    return 500  # still settling: invoice.paid or payment.failed follows
                if inv["status"] == "draft" and topup["id"] not in linked:  # nothing was charged
                    email = api("GET", f"/customers/{cus}")[1]["email"]
                    status, _ = api("POST", f"/invoices/{topup['id']}/send", {"email": email}, key=f"topup-send-{topup['id']}")
                    if status != 200:
                        return 500
                    linked.add(topup["id"])
    handled.add(event["id"])
    return 200
```

### What it does, in order

1. **Checks the signature and skips an event it has handled**, by the
   event's `id` (`hc_whevt_…`), one that is neither `credit.balance_low` nor
   `credit.balance_depleted`, and one whose `reason` is not `usage`. Keep
   `handled` and `linked` in your database, so a restart does not forget
   them.
2. **Takes the customer's lock.** The two events can come close together,
   and the second must find the first's top-up. **With more than one worker or
   process, use a lock in your database instead**: a lock in memory holds
   only within one process.
3. **Reads what the customer can still spend**, from the live balance. If it
   is back at or above the threshold (or above zero, for
   `credit.balance_depleted`), a payment already landed, and it does
   nothing. Read the live balance, not `GET /v1/credits/balance`: the
   settled balance is usually still above the threshold when
   `credit.balance_low` comes, so the handler would never top up.
4. **Reuses an unpaid top-up** in the event's currency, so a second event
   never makes a second top-up, and a delivery after a crash between the
   create and the charge charges the top-up already made. Otherwise it
   creates one, with the key `topup-create-<event id>`.
5. **Charges it** with the key `topup-collect-<top-up id>`, so each top-up
   is charged at most once for all its events and deliveries.
6. **Decides from the top-up, not from the charge's answer.** Unless the
   charge answered `200` with `status` `paid`, it reads the top-up once and
   acts on its state. The answer alone misleads: `409` has many causes, from
   no saved card to a top-up you withdrew, and a stored `402` comes back
   unchanged for 24 hours under the same key.

### What it does with the top-up's state

It reads the state from the top-up (`GET /v1/invoices/{id}`). A
top-up stays a draft until its payment issues it: you cannot finalize it
yourself.

| `status` | `payment_status` | What it means | The handler |
|---|---|---|---|
| `paid` | `succeeded` | Paid, and the credit added | Done |
| `draft` | `pending` or `failed` | Nothing was charged: no saved card, a declined or refused card, or no Stripe | Emails the payment link, once per top-up, and is done |
| `draft` | `unknown` | Stripe is confirming the payment, or did not answer | Answers `500`, so the event comes again and the handler reads the top-up again |
| `voided` | any | You withdrew the top-up | Done, and sends nothing |

Answering `500` keeps the event: Hardcount sends it again after 1 minute,
5 minutes, 30 minutes, 2 hours and 24 hours
([Retries](../webhooks.md#retries)). To charge the card again yourself, for
example after the customer adds a new one, collect the top-up with a new
key: the handler's key keeps the first answer for 24 hours.

**You see**, on a test server with no Stripe connected: the handler creates
the top-up (`201`), and the charge answers `409` "customer has no payment
method set up". The top-up is a draft with `payment_status` `pending`, so
the handler emails the payment link. That send answers `409`, because the
payment page cannot take a card without Stripe, so the handler answers
`500` and the event comes again.

**Next:** stop serving a customer at zero:
[Stop usage when credit runs out](../stop-usage-when-credit-runs-out.md).

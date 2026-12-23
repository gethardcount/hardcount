# Sell prepaid credit

This guide sells a customer prepaid credit with the API: they pay up front,
and later usage invoices in the same currency draw the credit down. It walks
through the calls: create the top-up (`POST /v1/invoices`), then take the
payment by charging the saved card (`collect`), sending the payment link
(`send`) or recording a payment (`record-payment`), or withdraw it (`void`).
Then it shows how customers buy credit from their credit page, how to move
customers you invoice each month to prepaid credit, what the customer sees,
including when their credit runs out, and the top-up's history.
Last come refunds of credit the customer has not used, and automatic top-ups
from your own code.

Think of a gift card: the customer buys it once, and each purchase after
that spends from it.

## Before you start

- Hardcount running, with its address in `HARDCOUNT` and a test secret key
  in `HARDCOUNT_KEY` ([first invoice](../first-invoice.md#before-you-start)).
- A customer with an email address, with its Hardcount ID (`hc_cus_…`) in
  `CUSTOMER_ID`.
- To charge the customer's saved card, or to let them pay by card on their
  payment page: Stripe connected in this mode
  ([Connect Stripe](connect-stripe.md)). Recording a payment you received
  needs neither.

Three settings are set in the dashboard, not with an API key, under
**Settings → Invoicing**. One is how long bought credit lasts, from 1 to
3650 days ([below](#how-long-the-credit-lasts)). Another is the
low-balance alert that [automatic top-up](#automatic-top-up-with-your-own-code)
starts from. The last is the smallest purchase a customer can make from
their [credit page](#let-customers-buy-from-their-credit-page). The
seller name in the customer's email and on their payment page is the
business name in **Settings → General**.

## Words on this page

| Word | Meaning |
|---|---|
| Top-up | The invoice that sells the credit: `billing_reason` `topup`, with one line. It is a draft with no number until it is paid. |
| Issue | Give an invoice its number and make it final. An ordinary invoice is issued when you finalize it; a top-up is issued by its payment. |
| Bought credit | The credit a paid top-up adds to the customer's balance (`grant_kind` `commit` in the API). |
| Withdraw | Void a top-up nobody paid. It granted nothing, and its payment page says the offer was withdrawn. |

Money a customer sends for credit, a bank transfer too, goes on a top-up:
create one and record the payment on it. A grant (`POST /v1/credits/grant`)
is for free credit only, and never carries tax.

In the dashboard, **Sell credit** on the customer's page, or on the Credit
page, makes the same top-up as step 1.

## How long the credit lasts

Credit bought with a top-up stays usable for `topup_credit_valid_days` after
its payment, from 1 to 3650 days. Set it in the dashboard: **Settings →
Invoicing → Bought credit lasts (days)**. Leave it blank and the credit never
expires, which is the default.

A top-up copies the setting when it is created, so a change applies to
top-ups created after it. The setting is changed from a dashboard session:
`PUT /v1/settings` with an API key answers `403` "this endpoint requires a
dashboard session".

## 1. Create the top-up

An invoice with one line that carries `commit_granted_cents`, and nothing
else, is a top-up. `unit_amount_cents` is the price, before tax, and
`commit_granted_cents` is the credit they get. Here the price is $90 for
$100 of credit: a $10 discount.

```bash
TOPUP=$(jq -n --arg cus "$CUSTOMER_ID" \
    '{customer_id: $cus, line_items: [{description: "Prepaid credit",
      line_type: "add_on", quantity: 1, unit_amount_cents: 9000,
      commit_granted_cents: 10000}]}' \
  | curl -s -X POST "$HARDCOUNT/v1/invoices" \
    -H "Authorization: Bearer $HARDCOUNT_KEY" \
    -H "Content-Type: application/json" \
    -d @-)
TOPUP_ID=$(echo "$TOPUP" | jq -r .id)
echo "$TOPUP" | jq -c '{id, status, billing_reason, invoice_number, amount_due_cents, due_at, tax_amount_cents}'
```

**You see:**
`{"id":"hc_inv_dc2q1ejmajdrmuv09q60","status":"draft","billing_reason":"topup","invoice_number":"","amount_due_cents":9000,"due_at":null,"tax_amount_cents":0}`

The top-up has no number and no due date: nothing is owed until it is paid.
Its tax is worked out now, on the $90, and added on top: on an account that
charges 20% VAT, `amount_due_cents` is 10800 and `tax_amount_cents` 1800.
The usage invoices the credit pays carry none
([tax on prepaid credit](../ai-pricing.md#tax-on-prepaid-credit)). If the
tax provider cannot answer, nothing is created: `422` names the customer's
details to fix, and `503` means try again. Its line,
read with `GET /v1/invoices/$TOPUP_ID`, shows `credit_valid_days` when the
credit expires, and leaves it out when it never does.

You never call finalize on a top-up: its payment issues it, numbering it
in the same step. Finalizing it is refused.

```bash
curl -s -X POST "$HARDCOUNT/v1/invoices/$TOPUP_ID/finalize" \
  -H "Authorization: Bearer $HARDCOUNT_KEY"
```

**You see:** `409` with code `invalid_state` and the message "A top-up is
issued when it is paid: collect it, send it, or record a payment."

## 2. Take the payment

Pick one of the three ways. Each one, when the payment arrives, numbers the
top-up, issues it, marks it paid and adds the credit, in one step.

### Charge the saved card

Send an `Idempotency-Key`. A retry with the same key answers what the first
call answered and never charges twice
([idempotency](../api/idempotency.md)).

```bash
curl -s -X POST "$HARDCOUNT/v1/invoices/$TOPUP_ID/collect" \
  -H "Authorization: Bearer $HARDCOUNT_KEY" \
  -H "Idempotency-Key: $(uuidgen)"
```

**You see:** the invoice, with `status` `paid`, its new `invoice_number` and
`payment_status` `succeeded`. Other answers:

- **No saved card:** `409` `no_payment_method`, "customer has no payment
  method set up". Nothing was charged. Send the link instead.
- **The card is declined:** `402` `card_declined`, with the reason. The
  top-up stays an unpaid draft. Hardcount sends `payment.failed`, and the
  customer gets no email: a top-up owes nothing until it is paid. A retry with
  the same key answers the same `402`; to charge again, use a new key. If
  the bank wants the customer to confirm the payment, the code is
  `authentication_required`: send the link.
- **Stripe still confirming:** `200` with `payment_status` `unknown`, or
  `502` `payment_outcome_unknown` when Stripe never answered. Do not charge
  again. Read the invoice (`GET /v1/invoices/{id}`) until its
  `payment_status` is no longer `unknown`: `succeeded` is paid, and
  `pending` or `failed` means nothing was charged. Do not wait for an event
  alone: `invoice.paid` follows a payment, but no event is sent when the
  charge ends without a bank being asked.

### Send the payment link

The customer gets an email with a link to their payment page, where they pay
by card.

```bash
curl -s -X POST "$HARDCOUNT/v1/invoices/$TOPUP_ID/send" \
  -H "Authorization: Bearer $HARDCOUNT_KEY" \
  -H "Content-Type: application/json" \
  -d '{"email": "ap@globex.test"}'
```

**You see:** `{"status":"sent"}`: the email is queued. The send is refused with `409` when the link
could not work, such as for an offer older than 60 days, and the message says
why. Without Stripe connected in this
mode, it begins "This top-up's email is a link to pay it by card, and Stripe
isn't connected in this mode".

### Record a payment you received

For a bank transfer, a cheque or cash. `note` is your reference.

```bash
curl -s -X POST "$HARDCOUNT/v1/invoices/$TOPUP_ID/record-payment" \
  -H "Authorization: Bearer $HARDCOUNT_KEY" \
  -H "Content-Type: application/json" \
  -d '{"note": "Wire 1042"}' \
  | jq -c '{status, invoice_number, amount_paid_cents, paid_out_of_band, due_at}'
```

**You see:**
`{"status":"paid","invoice_number":"HC-000001","amount_paid_cents":9000,"paid_out_of_band":true,"due_at":null}`

## 3. Check the credit

```bash
curl -s "$HARDCOUNT/v1/credits/balance/$CUSTOMER_ID" \
  -H "Authorization: Bearer $HARDCOUNT_KEY" \
  | jq -c '.data[] | {currency, balance_cents, total_granted}'
```

**You see:** `{"currency":"USD","balance_cents":10000,"total_granted":10000}`

The customer paid $90 and holds $100 of bought credit.

This balance moves when an invoice, a grant or an adjustment is written, not as
usage arrives. What is left right now, after the usage no invoice has billed yet
and any usage invoice still to draw on it:

```bash
curl -s "$HARDCOUNT/v1/credits/balance/$CUSTOMER_ID/live" \
  -H "Authorization: Bearer $HARDCOUNT_KEY" \
  | jq -c '.balances[] | {currency, estimated_remaining_cents}'
```

**You see:** `{"currency":"USD","estimated_remaining_cents":10000}`, and less as
usage arrives.

## Withdraw a top-up nobody paid

Void it. It keeps no number, granted nothing, and its payment page says the offer was withdrawn.
Here `UNPAID_ID` is a second top-up, created as in step 1 and not paid.

```bash
curl -s -X POST "$HARDCOUNT/v1/invoices/$UNPAID_ID/void" \
  -H "Authorization: Bearer $HARDCOUNT_KEY" \
  | jq -c '{status, invoice_number}'
```

**You see:** `{"status":"voided","invoice_number":""}`

A charge on it afterwards is refused with `409` `not_payable`. A card payment that still
arrives is recorded as a payment on a voided invoice, which raises the
`payment.received_on_voided_invoice` event and grants no credit. Refund that
payment in Stripe: the customer paid for an offer you withdrew.

<a id="let-customers-buy-from-their-cost-link"></a>

## Let customers buy from their credit page

A customer's credit page shows their credit left, and can also sell them
credit. Selling is off until you set the smallest purchase:
**Settings → Invoicing → Smallest purchase from the credit page**. 5.00 is a
good start, and 0.50 is the least it takes. It also needs Stripe connected
in the customer's mode, and `HOSTED_INVOICE_BASE_URL` on the server.

The simplest way is to send the customer their credit page,
`<HOSTED_INVOICE_BASE_URL>/credit/<token>`. **Generate URL** on the
customer's page shows it. Your app can get it with no dashboard, in one call
at any time after it creates the customer:

```bash
curl -s -X POST "$HARDCOUNT/v1/customers/$CUSTOMER_ID/rotate-cost-dashboard-token" \
  -H "Authorization: Bearer $HARDCOUNT_KEY" | jq '{token, page_url, public_url}'
```

**You see:** the token, the credit page's address in `page_url`, and in
`public_url` the same figures as JSON, for your own app
(`GET /v1/public/cost-dashboard/{token}`). Without `HOSTED_INVOICE_BASE_URL` and
`HARDCOUNT_API_BASE_URL` on the server, each address is the path alone.
Hardcount keeps only a hash of the token, so this answer is the only time you
see them: save them or send them now. Each call makes a new token and ends the
old one at once.

The credit page shows their
credit left in each currency, an amount box that starts at the smallest
purchase, and **Buy credit**, which opens the top-up's payment page. A
refusal shows the customer the message in the table below. When one of the
table's first two refusals applies, or the customer's currency conflicts,
the page shows the credit only, and the link's JSON has `"purchase": null`;
otherwise `purchase` holds the `currency` and the `min_amount_cents`.

To start a purchase from your own app instead, your server sends the amount, in minor units of the customer's currency,
with the customer's token in `COST_TOKEN` (`token` in the answer above). No API key is sent: the token is
the credential. A browser on your own site can send it only if the site is
in `CORS_ALLOWED_ORIGINS`, which also trusts the site for dashboard
sign-in, so send it from your server.

```bash
curl -s -X POST "$HARDCOUNT/v1/public/cost-dashboard/$COST_TOKEN/topups" \
  -H "Content-Type: application/json" \
  -d '{"amount_cents": 2000}' | jq -c .
```

**You see:** `{"url":"https://billing.example.com/invoice/hc_pinv_…"}`.
Send the customer there to pay. The top-up sells credit equal to the amount,
at that price, and its tax is worked out as on any top-up. Until it is
paid, the page shows none of the customer's details, as the credit page shows
none; Stripe's checkout page shows their email. In your invoice list it has
`customer_started: true` and no notice while it waits, and its audit row
names the customer.

A refusal says why, and nothing is made:

| Answer | When |
|---|---|
| `409` `customer_topup_off` | No smallest purchase is set, or the customer is archived |
| `409` `online_payment_unavailable` | Stripe is not connected in the customer's mode, or the server has no `HOSTED_INVOICE_BASE_URL` |
| `422` `validation_error`, `param` `amount_cents` | The amount is missing, under the smallest purchase, or over 1,000,000.00 |
| `422` `tax_customer_data_invalid` or `tax_jurisdiction_unsupported` | The tax provider cannot tax the customer, for example Stripe Tax with no address. The message is for the customer: "We can't work out the tax on this purchase. Contact Acme Cloud to update your billing details." Fix the customer's billing details, or add a tax registration for their location in Stripe. |
| `503` `tax_provider_auth` or `tax_provider_not_configured` | Your tax setup can't be used. The customer is told to contact you. Fix the tax provider under **Settings → Tax**. |
| `503`, another `tax_…` code or `currency_unavailable` | The tax provider did not answer, or a read failed. Try again in a few minutes. |
| `429` `rate_limited` | The customer has started 10 purchases, and the next is not due yet: one comes back every 6 minutes |

A rarer refusal, such as `customer_currency_conflict`, keeps its code, and
its message tells the customer to contact you.

A purchase the customer does not pay is withdrawn by Hardcount at the first
hourly billing run 2 hours after it was made, unless a payment may be under
way on it. That sends `invoice.voided`, with `customer_started: true` on the
invoice.

Anyone with the link can start purchases, but no money moves until someone
pays. To stop a link, rotate its token. A purchase page already made stays
open until the top-up is paid or withdrawn.

## Move customers you invoice each month

A customer who gets an invoice for each month's usage can move to paying up
front. Do the steps in this order. Their calls keep working until step 5, so
tell them the date of step 5 in advance: from then on, their calls stop when
their credit is used up.

Before you start, your gateway, the software your customers' calls pass
through, must ask Hardcount before each call
([Stop usage when credit runs out](../stop-usage-when-credit-runs-out.md)).
Without that, step 5 stops nobody.

**1. Settle where the old invoices end.**

*You invoice them from another system.* Create the customer on a plan, with
the stop off:

```bash
jq -n --arg plan "$PLAN_ID" \
    '{external_id: "globex", display_name: "Globex", plan_id: $plan,
      stop_when_credit_runs_out: false}' \
  | curl -s -X POST "$HARDCOUNT/v1/customers" \
    -H "Authorization: Bearer $HARDCOUNT_KEY" \
    -H "Content-Type: application/json" \
    -d @- | jq -c '{id, plan_id, created_at}'
```

**You see:**
`{"id":"hc_cus_dclm99rmajduk9v81fsg","plan_id":"hc_pln_dcllumjmajds3arkc6ng","created_at":"2026-12-23T06:05:27.888267Z"}`

`created_at` is the exact time, in UTC, when Hardcount starts to bill them.
Bill usage from before it on a last invoice from the old system. Send
Hardcount all usage from that time on, and bill none of it in the old system.
Money for an old system's invoice stays there, so skip step 3.

*Hardcount makes their invoices already.* Check that **Stop when credit runs
out** is off, on their page under **Edit**. Hardcount still makes an invoice
each month, and the credit they buy pays it, along with any usage invoice
still due.

**2. See what they owe.** With the customer's ID in `CUSTOMER_ID`:

```bash
curl -s "$HARDCOUNT/v1/credits/balance/$CUSTOMER_ID/live" \
  -H "Authorization: Bearer $HARDCOUNT_KEY" \
  | jq -c '.balances[] | {past_zero_cents, estimated_remaining_cents}'
```

**You see**, for a customer with November's $50.00 invoice due and $25.00 of
usage so far in December:
`{"past_zero_cents":7500,"estimated_remaining_cents":0}`

`past_zero_cents` is what they owe: unpaid usage invoices, and usage no
invoice has billed yet. `estimated_remaining_cents` is the credit they can
still spend.

**3. Record money they already sent for a Hardcount invoice.** Skip this if
they sent none. Say they paid November's $50.00 by bank transfer. In
Hardcount only credit pays a usage invoice, so the money goes on a top-up:

- [Create the top-up](#1-create-the-top-up) with `commit_granted_cents` 5000,
  the amount of the invoice. `unit_amount_cents` is what they sent, before
  tax: 5000 with no tax, or 4167 with 20% VAT (5000 ÷ 1.20).
- Check that its `amount_due_cents` is what they sent, then
  [record the payment](#record-a-payment-you-received).

The next hourly billing run pays the November invoice from that credit.

**4. Sell them credit** for what they still owe and the usage to come. Run
the call in step 2 again to see what they owe now. Do not also ask them to pay
a usage invoice: the credit pays it. Here $25.00 is still owed, so a top-up
with $100.00 of credit leaves them $75.00 once they
[pay for it](#2-take-the-payment).

**5. Turn the stop on** once the call in step 2 shows an
`estimated_remaining_cents` above 0. Not earlier: with no credit left, their
calls are refused at once.

```bash
curl -s -X PATCH "$HARDCOUNT/v1/customers/$CUSTOMER_ID" \
  -H "Authorization: Bearer $HARDCOUNT_KEY" \
  -H "Content-Type: application/json" \
  -d '{"stop_when_credit_runs_out": true}' | jq .stop_when_credit_runs_out
```

**You see:** `true`.

## What the customer sees

**The email** (step 2, send): the subject "Buy prepaid credit from Acme
Cloud", then:

> Acme Cloud sent you a link to buy USD 100.00 of prepaid credit for USD 108.00 (USD 90.00 plus USD 18.00 VAT).
>
> The credit is added to your account as soon as your payment goes through.
> It is valid for 365 days after payment.
>
> This is not a bill: you pay only if you want the credit.

and a **Buy credit** button, here on an account that charges 20% VAT. With
no tax, the first sentence ends "for USD 90.00.". The validity sentence is
"It never expires." when no validity is set.

**The payment page**, in each state:

| State | What it shows |
|---|---|
| Unpaid | "Buy prepaid credit", then "You pay $108.00 ($90.00 plus $18.00 VAT). You get $100.00 of credit, added to your account as soon as your payment goes through.", a reverse-charge or exempt line when one applies, the validity sentence and a **Pay $108.00** button. Stripe's page names the line "Prepaid credit: 90.00 USD plus 18.00 USD VAT". No number, no amount due, no PDF. |
| Paid | The invoice, with its number and "Paid", then "Credit added: $100.00", the validity sentence and its PDF. |
| Withdrawn | "Offer withdrawn", then "This offer was withdrawn by Acme Cloud." No number and no PDF. |

**The receipt**, once paid: the usual receipt for the new invoice, plus
"Credit added: USD 100.00" and the validity sentence. A payment you record
yourself sends no receipt: you took that money, so its receipt is yours to
give.

**No PDF until it is paid.** `GET /v1/invoices/{id}/pdf`, and the PDF link
of the payment page, answer `409` `invalid_state`, "A top-up has no document
until it is paid.", for an unpaid or withdrawn top-up. A paid top-up's PDF is
its invoice.

## What the customer sees when their credit runs out

Hardcount sends the customer nothing when their credit runs low or runs out.
What they see comes from your gateway, then from their credit page:

| When | What the customer sees |
|---|---|
| Their credit runs low | Nothing from Hardcount. Once you set a level under **Settings → Invoicing**, `credit.balance_low` goes to your webhook, and telling the customer is up to you. |
| Their credit is used up | Their calls are refused. Through the [LiteLLM plugin](../integrations/litellm.md#6-stop-a-customer-whose-credit-has-run-out), a call answers `402` with `{"error":{"message":"Your prepaid credit is used up. Top up to continue.","type":"None","param":"None","code":"402"}}`. With `HARDCOUNT_TOP_UP_URL` set, the message ends "Top up at <your address>." |
| Their month's invoice, if credit did not cover it | Once email is set up, the invoice by email, once, saying the amount due is taken from their next credit purchase. Its page has no **Pay** button. |
| They buy credit | Their credit page, or a top-up you send them. The credit page shows how far past zero they are, such as "$0.80 past zero. Your next credit purchase pays it first." |
| Their payment goes through | The credit first covers what they used past zero. Your gateway serves them at its next ask: a credit change shows on the next ask, and a gateway keeps an answer for at most 5 seconds. |

**Put the customer's credit page in the refusal your own gateway shows,** so
the customer knows where to buy. `page_url` from
[the call above](#let-customers-buy-from-their-credit-page) is that address.
It is shown only once, so store it for each customer when you make it. The
LiteLLM plugin's `HARDCOUNT_TOP_UP_URL` is one address for every customer,
such as your own billing page that sends each customer to theirs.

## Its history

`GET /v1/invoices/$TOPUP_ID/payment-timeline` answers for an unpaid top-up
too: its creation, its declined charges and the emails sent for it. The
dashboard shows the same rows on the top-up's page.

```bash
curl -s "$HARDCOUNT/v1/invoices/$TOPUP_ID/payment-timeline" \
  -H "Authorization: Bearer $HARDCOUNT_KEY" | jq -c '.events[] | .line.title'
```

**You see**, for the top-up paid by bank transfer above: `"Top-up created"`,
`"Invoice issued"`, `"Offline payment received"`, `"Credit added"`. The
credit row carries the amount and, when the credit expires, its expiry. A
withdrawn one ends in `"Top-up withdrawn"`.

## Refund unused credit

`POST /v1/invoices/{id}/unused-credit/refund` takes back the credit a
customer has not used on a paid top-up, and refunds what they paid for it,
at the price they paid, with a credit note. $60.00 of credit from a $90
top-up of $100 refunds $54.00.

Send an `Idempotency-Key`. A retry with the same key answers what the first
call answered and never refunds twice. Without one, a retried partial refund
(`credit_cents`) takes back more credit and refunds it again
([idempotency](../api/idempotency.md)).

```bash
curl -s -X POST "$HARDCOUNT/v1/invoices/$TOPUP_ID/unused-credit/refund" \
  -H "Authorization: Bearer $HARDCOUNT_KEY" \
  -H "Content-Type: application/json" \
  -H "Idempotency-Key: $(uuidgen)" \
  -d '{"all_unused_credit": true}' \
  | jq -c '{status, total_cents, credit_taken_back_cents, refund_amount_cents, out_of_band_amount_cents}'
```

**You see** (the top-up paid by bank transfer in step 2, with no credit used
and no usage reported):
`{"status":"issued","total_cents":9000,"credit_taken_back_cents":10000,"refund_amount_cents":0,"out_of_band_amount_cents":9000}`

- **Unused credit** is what is left of the top-up's credit now, but no more
  than the customer's balance less the usage not invoiced yet, which has
  already used credit. Credit is usable up to its expiry instant, and expired
  after it, even before Hardcount writes the expiry off. Tax and what unpaid
  invoices owe are not taken off: an invoice bills them.
- **Usage your gateway has not reported yet** is not known to Hardcount.
  Pause the customer's key and let reporting catch up before you refund.
- **While an invoice is waiting to use the credit,** such as the invoice of
  a period that has just closed, the refund answers `409` and names it. Try
  again after the next collection pass.
- **How much:** `all_unused_credit` takes all the unused credit, but no more
  than the payment has left once money went back another way: a refund made
  in Stripe, or a dispute the customer's bank won. `credit_cents` takes part
  of it; more answers `422` with the figure. A `credit_cents` whose money is
  the rest of the payment answers `422` asking for `all_unused_credit`,
  since that refund takes all the unused credit, so none outlives the money.
  With nothing left, it answers `409` "This payment has already been returned
  in full."
- **Where the money goes:** all of it to the card that paid. To pay all of it
  back outside Stripe instead, send `"paid_out_of_band": true`: you pay the
  customer, and Hardcount records it. A top-up not paid by card always goes
  that way.
- **Refused** with `409` `payment_disputed` while the customer's bank
  disputes the payment (a chargeback, or your appeal of one). An inquiry,
  before any chargeback, does not stop a refund. Also refused with `409`
  `stripe_refund_unresolved` while a refund made in Stripe on the top-up is
  in flight or flagged: it may be the same money. Record it or dismiss it
  first. Refused with `409` `stripe_not_connected` while Stripe is not
  connected for the mode and the refund goes to the card; connect Stripe
  under Settings, or pay it back yourself with `paid_out_of_band`.
- **After the bank won a dispute,** Hardcount has already recorded the loss
  and taken back the credit that money paid for
  ([Card disputes](../ops/runbook/card-disputes.md)). A refund of what is
  left cannot go to the card: it answers `422` and says to send
  `paid_out_of_band` if you pay it back another way. Hardcount does not
  choose that for you.
- **A card refund that fails** leaves the credit note's `refund_status`
  `failed`. Use **Retry refund** first
  (`POST /v1/credit-notes/{id}/retry-refund`): it looks in Stripe for the
  refund before it sends one, so it never refunds twice. When the refund
  failed because a chargeback opened during it, don't pay the customer back
  while the dispute is open. If you win it, retry the refund. If you lose
  it, the bank has already returned the money: mark the refund as returned
  another way without paying
  (`POST /v1/credit-notes/{id}/mark-returned-another-way`). Pay the customer
  back outside Stripe, then mark it, only when Stripe refused the card, such
  as a closed card. Returned another way means outside Stripe: a refund you
  make later in the Stripe dashboard is recorded as a refund made in Stripe,
  apart from this credit note.

### Money returned in Stripe takes the credit back

A refund of a top-up's payment made in the Stripe dashboard is recorded as a
credit note for its amount, as on any invoice, and the note takes back the
unused credit that amount paid for, at the price paid. $45.00 refunded on a
$90 top-up of $100 takes back $50.00 of credit, or less if less is unused.
Each refund stands alone; a refund for credit already used takes none. A
dispute the customer's bank wins on the payment does the same, with the
money recorded as returned by the bank.

- **For goodwill, grant credit or pay another way.** Hardcount cannot tell a
  goodwill refund from a refund of credit. Don't refund the top-up's payment
  in Stripe unless the credit should go: grant credit with
  `POST /v1/credits/grant`, or pay the customer outside Stripe.
- **A refund for credit already used, then a void** of the usage invoice
  that used it, gives the credit back on a payment already refunded. Both
  are your own acts, and no more money can follow by card. If the customer
  should not keep that credit, refund the top-up's unused credit while the
  payment's credit notes leave part of it to return. Once they return all
  of it, the refund answers `409`, so remove the credit with
  `POST /v1/credits/adjust` and a negative `amount_cents`; a removal draws
  the customer's credit in the order invoices do, promotional credit
  first.
- **Never top up automatically when the balance falls by `refund`**
  (below): that credit went back because its money went back.

## Automatic top-up with your own code

Hardcount does not top up a customer's credit by itself yet. Your code can:
when the customer's credit runs low, create a top-up and charge their saved
card.

**The event:** `credit.balance_low`
([its message](../api/webhook-events.md#creditbalance_low)). Its
`data.live_balance` is what the customer can still spend, in its
`estimated_remaining_cents`. `data.credit_balance` names the customer
(`customer_id`) and the `currency`, and `data.threshold_cents` is your
threshold.

- **The threshold** is **Settings → Invoicing → Credit low-balance alert**
  (`credit_balance_low_threshold_cents`). It is one number for the whole
  account, applied in each currency's own units, not one per customer.
  With none set, the event is never sent. Home lists the settled balances
  below it, and the ones that ran out, under "needs attention", so its list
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
  credit, or credit expires, is deducted or is taken back. After a low warning whose top-up was not paid, it is
  the next event that comes, so the handler below takes both.
- **`data.reason` says why it fell:** `refund`, `usage`, `expiry` or
  `adjustment`. On `credit.balance_low` it is `refund` when a refund took
  credit back since the last check, and otherwise `usage` when the customer
  sent usage. Top up only on `usage`. `refund` is credit a
  top-up bought, taken back because its money went back to the customer: a
  refund, or a dispute the bank won. Pausing the customer's key is right
  whatever the reason.

**A handler for the event.** This Python handler uses only the standard
library, and `verify_hardcount_signature` from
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
    if data["reason"] != "usage":  # never top up for credit taken back
        return 200
    cus, cur = data["credit_balance"]["customer_id"], data["credit_balance"]["currency"]
    enough = data.get("threshold_cents", 1)  # balance_depleted has no threshold: any credit is enough
    with locks[cus]:
        live = api("GET", f"/credits/balance/{cus}/live")[1]["balances"]
        if not any(b["currency"] == cur and b["estimated_remaining_cents"] >= enough for b in live):
            drafts = api("GET", f"/invoices?customer_id={cus}&status=draft")[1]["data"]
            topup = next((i for i in drafts if i["billing_reason"] == "topup" and i["currency"] == cur), None)
            if topup is None:
                line = {"description": "Prepaid credit", "line_type": "add_on", "quantity": 1, **SELL}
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

What it does, in order:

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

**What it does with the top-up's state** (`GET /v1/invoices/{id}`). A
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

## What to ask a lawyer

Prepaid credit can fall under consumer and payment rules that differ by
country and state. Hardcount gives no legal advice. Before you sell credit,
ask a lawyer where you sell:

- **Credit that expires:** what notice of the expiry you must give, and
  when. Whether consumer law limits expiry on bought credit, or sets a
  shortest allowed period. Whether unclaimed-property, escheat or gift-card
  rules apply to credit that is not spent.
- **Refunds:** whether a customer may claim back unspent credit, and on
  what terms. Refunding unused credit
  ([above](#refund-unused-credit)) is your decision in Hardcount, for each
  top-up.
- **What your terms and your invoices must say** about the credit, its
  validity and refunds.

**Next:** gate usage on what the customer can still spend:
[Stop usage when credit runs out](../stop-usage-when-credit-runs-out.md).

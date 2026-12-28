# Sell prepaid credit

This guide sells a customer prepaid credit with the API, in 3 steps. **At the
end,** the customer has paid $90 and holds $100 of credit, and their later usage
invoices in the same currency draw it down.

Think of a gift card: the customer buys it once, and each purchase after
that spends from it.

In the dashboard, **Sell credit** on the customer's page, or on the Credit
page, does step 1.

## Before you start

- Hardcount running, with its address in `HARDCOUNT` and a test secret key
  in `HARDCOUNT_KEY` ([first invoice](../first-invoice.md#before-you-start)).
- A customer with an email address, with its Hardcount ID (`hc_cus_…`) in
  `CUSTOMER_ID`.
- To take a card payment: Stripe connected in this mode
  ([Connect Stripe](connect-stripe.md)). Recording a payment you received
  does not need it.

From the `hardcount` folder of the quick start:

```bash
export HARDCOUNT=http://localhost:8080
export HARDCOUNT_KEY=$(jq -r .secret_key_test deploy/compose/quickstart-credentials.json)
CUSTOMER_ID=hc_cus_…   # your customer's ID
```

The seller name in the customer's email and on their payment page is the
business name in **Settings → General**.

## Words on this page

| Word | Meaning |
|---|---|
| Top-up | The invoice that sells the credit: `billing_reason` `topup`, with one line. It is a draft with no number until it is paid. |
| Issue | Give an invoice its number and make it final. An ordinary invoice is issued when you finalize it; a top-up is issued by its payment. |
| Bought credit | The credit a paid top-up adds to the customer's balance (`grant_kind` `commit` in the API). |

Money a customer sends for credit, a bank transfer too, goes on a top-up:
create one and record the payment on it. A grant (`POST /v1/credits/grant`)
is for free credit only, and never carries tax.

## 1. Create the top-up

An invoice with one line that carries `commit_granted_cents`, and nothing
else, is a top-up. `unit_amount_cents` is the price, before tax, and
`commit_granted_cents` is the credit they get. Here the price is $90 for
$100 of credit: a $10 discount.

```bash
TOPUP=$(jq -n --arg cus "$CUSTOMER_ID" \
    '{customer_id: $cus, line_items: [{description: "Prepaid credit",
      quantity: 1, unit_amount_cents: 9000,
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
details to fix, and `503` means try again.

Do not finalize a top-up. Its payment issues it, and finalizing it is refused
with `409` `invalid_state`.

### How long the credit lasts

Credit bought with a top-up stays usable for `topup_credit_valid_days` after
its payment, from 1 to 3650 days. Set it in the dashboard: **Settings →
Invoicing → Bought credit lasts (days)**. Leave it blank and the credit never
expires, which is the default.

A top-up copies the setting when it is created, so a change applies to
top-ups created after it. An API key cannot change it: `PUT /v1/settings` then
answers `403`. The top-up's line, read with `GET /v1/invoices/$TOPUP_ID`, shows
`credit_valid_days` when the credit expires, and leaves it out when it never does.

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

<a id="its-history"></a>

The top-up's page in the dashboard shows its history, and so does this call, also
for a top-up nobody has paid:

```bash
curl -s "$HARDCOUNT/v1/invoices/$TOPUP_ID/payment-timeline" \
  -H "Authorization: Bearer $HARDCOUNT_KEY" | jq -c '.events[] | .line.title'
```

**You see**, for the top-up paid by bank transfer above: `"Top-up created"`,
`"Invoice issued"`, `"Offline payment received"`, `"Credit added"`. Declined
charges, emails sent for it and `"Top-up withdrawn"` show here too. The credit
row carries the amount and, when the credit expires, its expiry.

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

Each customer can have a credit page, which shows their credit left and can sell
them more by card. Selling is off until you set **Settings → Invoicing → Smallest
purchase from the credit page**. It also needs Stripe connected, and
`HOSTED_INVOICE_BASE_URL` on the server.

To get the page's address, click **Generate URL** on the customer's page, and
send it to them. Your app can get it with one call, and can also start a purchase
itself: [Let customers buy credit](let-customers-buy-credit.md) shows both, each
refusal, and what the customer sees.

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
  ([how](refund-unused-credit.md)) is your decision in Hardcount, for each
  top-up.
- **What your terms and your invoices must say** about the credit, its
  validity and refunds.

## More about prepaid credit

- <a id="what-the-customer-sees"></a>[Let customers buy credit](let-customers-buy-credit.md):
  the credit page, a purchase from your own app, the email, the payment page and
  the receipt.
- <a id="what-the-customer-sees-when-their-credit-runs-out"></a>[What the customer
  sees when their credit runs out](../stop-usage-when-credit-runs-out.md#what-the-customer-sees-when-their-credit-runs-out).
- <a id="automatic-top-up-with-your-own-code"></a>[Automatic top-up with your own
  code](automatic-top-up.md): charge the saved card when credit runs low.
- <a id="refund-unused-credit"></a><a id="money-returned-in-stripe-revokes-the-credit"></a>[Refund
  unused credit](refund-unused-credit.md), and what a refund made in Stripe does to
  the credit.
- <a id="move-customers-you-invoice-each-month"></a>[Move customers you invoice each
  month to prepaid credit](move-customers-to-prepaid-credit.md).

**Next:** gate usage on what the customer can still spend:
[Stop usage when credit runs out](../stop-usage-when-credit-runs-out.md).

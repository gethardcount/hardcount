# Let customers buy credit

This page shows how a customer buys prepaid credit by card, and what they see:
on their own credit page, from a button in your app, or from a link you send
them. To sell a customer credit yourself, see
[Sell prepaid credit](sell-prepaid-credit.md).

## Before you start

- Hardcount running, with its address in `HARDCOUNT` and a test secret key
  in `HARDCOUNT_KEY` ([first invoice](../first-invoice.md#before-you-start)).
- A customer, with its Hardcount ID (`hc_cus_…`) in `CUSTOMER_ID`.
- Stripe connected in the customer's mode ([Connect Stripe](connect-stripe.md)),
  and `HOSTED_INVOICE_BASE_URL` on the server.

## Turn on the credit page

A customer's credit page shows their credit left, and can also sell them
credit. Selling is off until you set the smallest purchase:
**Settings → Invoicing → Smallest purchase from the credit page**. 5.00 is a
good start, and 0.50 is the least it takes.

Then send the customer their credit page,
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

The credit page shows their credit left in each currency, an amount box that
starts at the smallest purchase, and **Buy credit**, which opens the top-up's
payment page. A refusal shows the customer the message in
[the table below](#when-a-purchase-is-refused). When one of the table's first two
refusals applies, or the customer's currency conflicts, the page shows the credit only, and the link's JSON has `"purchase": null`;
otherwise `purchase` holds the `currency` and the `min_amount_cents`.

## Start a purchase from your own app

Your server sends the amount, in minor units of the customer's currency,
with the customer's token in `COST_TOKEN` (`token` in the answer above). No API
key is sent: the token is the credential. A browser on your own site can send it only if the site is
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

### When a purchase is refused

The answer says why, and nothing is made:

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

## A purchase nobody pays

A purchase the customer does not pay is withdrawn by Hardcount at the first
hourly billing run 2 hours after it was made, unless a payment may be under
way on it. That sends `invoice.voided`, with `customer_started: true` on the
invoice.

Anyone with the link can start purchases, but no money moves until someone
pays. To stop a link, rotate its token. A purchase page already made stays
open until the top-up is paid or withdrawn.

## What the customer sees

**The email** with a payment link, which you send with
[`send`](sell-prepaid-credit.md#send-the-payment-link): the subject "Buy prepaid
credit from Acme Cloud", then:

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

**Next:** what the customer sees at zero:
[Stop usage when credit runs out](../stop-usage-when-credit-runs-out.md#what-the-customer-sees-when-their-credit-runs-out).

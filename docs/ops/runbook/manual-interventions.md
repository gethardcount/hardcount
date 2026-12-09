# Manual fixes

Operator actions for incidents. A fix below that writes to the database
directly writes no audit log entry, and Hardcount has no way to add one by
hand: keep your own record of what you ran, when and why. Back to the [runbook index](index.md).

## Mark an invoice paid (offline payment received)

This is for an invoice you made, a top-up, or one written off. A usage
invoice still being collected refuses a recorded payment (`409`
`paid_from_credit`): sell the customer a top-up whose credit is the amount
due, priced so its total with tax is what they sent, and record the payment
on the top-up. Its credit pays the usage invoice.

1. **Check that Stripe has no payment for the invoice.** Every payment
   Hardcount starts carries the invoice's ID as `hardcount_invoice_id`
   metadata. Use the secret key of the Stripe account connected in the
   invoice's mode:

   ```bash
   curl -sS -G https://api.stripe.com/v1/payment_intents/search -u "$STRIPE_SECRET_KEY:" \
     --data-urlencode "query=metadata['hardcount_invoice_id']:'<invoice id>'" \
     | jq '.data[] | {id, status, amount, currency, created}'
   ```

   - **Nothing, or only `requires_payment_method` or `canceled`:** no money
     moved through Stripe. Go on to step 2. Stripe's search can take up to
     a minute to show a new payment.
   - **`succeeded`:** the customer paid through Stripe, and Hardcount has
     not recorded it yet. Do not record a payment: the money would be
     counted twice. See [A charge's result is unclear](unclear-charge.md).
   - **`processing`, `requires_action` or `requires_capture`:** the payment
     can still go through. Wait until it ends.
   - **`requires_confirmation`:** a payment Hardcount created and has not
     confirmed, so it has taken no money. Hardcount confirms a payment only
     after putting it on the invoice. From then on the invoice's
     `payment_status` is `unknown`, and step 2 is refused while the charge
     holds the invoice, 5 minutes from the charge's start. Go on to step 2.
     If it is refused, try again a few minutes later. If Stripe takes that
     payment after all, Hardcount flags it for you to refund.

   Stripe's search is not offered to Stripe accounts in India. There,
   list the customer's payments instead, with the customer's
   `stripe_customer_id` from `GET /v1/customers/{id}`, and read the
   statuses the same way:

   ```bash
   curl -sS -G https://api.stripe.com/v1/payment_intents -u "$STRIPE_SECRET_KEY:" \
     --data-urlencode "customer=<stripe_customer_id>" --data-urlencode "limit=100" \
     | jq '.data[] | select(.metadata.hardcount_invoice_id == "<invoice id>") | {id, status, amount, currency, created}'
   ```

2. **Record the payment.** Use **Record offline payment** in the invoice's
   ⋯ menu (on a written-off invoice, the **Record payment** button), or
   `POST /v1/invoices/{id}/record-payment` (optional body
   `{"note": "Cheque #1234"}`). It also sends `invoice.paid` and writes the
   audit row. Record payment is refused while
   a card charge on the invoice is at Stripe: the invoice's `payment_status`
   is `processing`, or a charge holds the invoice. Every charge does this
   for the second or so it takes. On an unclear charge (`unknown`) it is
   allowed once the hold has ended, 5 minutes after the charge began; if
   that charge succeeds later, it is flagged as `payment.duplicate_charge`
   for you to refund. If it lasts, see
   [A charge's result is unclear](unclear-charge.md). Do not mark an
   invoice paid with SQL: an SQL update skips all of this.

## A customer has no usable payment method on file

Saved cards are stored in the `payment_methods` table. Hardcount writes it when
Stripe's `setup_intent.succeeded` webhook arrives, or `checkout.session.completed`
for a card saved on a hosted page. If a webhook was missed, do not change
the data with SQL. Instead:

- send the webhook again from the Stripe dashboard, or
- ask the customer to add a card again on the hosted payment-setup page.

## Skip the emails and webhooks queued before a restore

After a restore, Hardcount sends every `pending` row of `email_outbox` and
`webhook_outbox` once it starts. Rows the old database had already sent
after the backup go out a second time. To skip the rows the backup holds,
mark them sent before you start the restored Hardcount
([Restore Hardcount](../restore.md#queued-emails-and-webhooks)). Put the time
you noted just before the catch-up in both lines. The rows queued after it
stay `pending`: they are the receipts and webhooks of the payments the
catch-up recorded.

```sql
SET app.bypass_rls = 'on';
UPDATE email_outbox SET status = 'dispatched', dispatched_at = now(),
  payload = payload - '{setup_url,update_url,password_reset_url,invite_url,public_token,pdf}'::text[]
  WHERE status = 'pending' AND created_at < '2026-10-20 09:15:00+00';
UPDATE webhook_outbox SET status = 'dispatched', dispatched_at = now()
  WHERE status = 'pending' AND created_at < '2026-10-20 09:15:00+00';
```

**You see:** `SET`, then `UPDATE <n>` twice. The `payload - '{…}'` part
removes the links and the PDF from the email rows, so they are not kept for
emails that were never sent.

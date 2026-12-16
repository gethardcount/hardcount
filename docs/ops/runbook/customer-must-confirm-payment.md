# The customer's bank wants them to confirm a payment

Some banks ask the cardholder to confirm a card payment, usually with 3-D
Secure: a code or an app prompt. A charge Hardcount makes at finalize, or
when you press **Collect payment**, has no customer present to
confirm it, so Stripe refuses it with `authentication_required`. Only an
invoice you made by hand, or a top-up, is charged that way: a usage invoice
is paid from credit, and no card is charged for it. This page
says what Hardcount does then, and what you can do. Back to the
[runbook index](index.md).

## Symptom

One of these:

- An invoice shows the notice "Customer must confirm payment".
- The invoice's Activity shows "Payment failed · The bank asked the customer
  to confirm this payment".

## Why

- **The card works, but only with the customer.** On the hosted invoice
  page, Stripe asks the customer's bank to confirm the payment and shows
  the customer the bank's check. A charge made without them can't pass it.
- **The invoice is a failed payment.** `payment_status` is `failed`, and
  the invoice stays open as for any failed payment.
- **The customer is asked to confirm, on an invoice you made.** The payment-failed email says "Your bank asked you to confirm the payment" with a link to
  the hosted invoice page, where they pay; their bank may ask them to
  confirm. It says nothing about a decline. Emails need SMTP set up and an
  email address on the customer, and the link needs
  `HOSTED_INVOICE_BASE_URL`. Without it the email asks the customer to
  contact you to pay. A top-up gets no email: send its payment link.
- **A different card ends it.** A card the customer saves through a setup
  link becomes the default, and **Collect payment** charges it.
- **Paying on the hosted page with the same card ends it too.** That
  payment saves a new copy of the card, which replaces the old one as the
  default, so the customer's next charges use it. A different
  card paid with there is added beside the default and doesn't replace it.
- **The newest answer for the card decides.** If a later charge on the same
  card gets an ordinary decline instead, the notice is the ordinary
  decline one again.

## Check

Read the invoice:

```bash
curl -s "$API/v1/invoices/$INVOICE_ID" -H "Authorization: Bearer $KEY"
```

**You see:** `invoice.payment_status` `failed`, `invoice.attention.code`
`payment.authentication_required`, and Stripe's message in
`invoice.attention.provider_response`.

To list every such invoice of every account (in `psql`), by the rule
the notice uses: on the customer's default card, a hard decline first, else
the newest answer:

```sql
SET app.bypass_rls = 'on';
SELECT * FROM (
  SELECT DISTINCT ON (a.invoice_id)
         i.tenant_id, i.id, i.invoice_number, a.stripe_payment_method_id, a.decline_code, a.created_at
  FROM invoice_charge_attempts a
  JOIN invoices i ON i.id = a.invoice_id
  JOIN payment_methods pm ON pm.tenant_id = i.tenant_id AND pm.customer_id = i.customer_id
       AND pm.is_default AND pm.detached_at IS NULL
       AND pm.stripe_payment_method_id = a.stripe_payment_method_id
  WHERE i.status = 'finalized' AND i.payment_status = 'failed' AND a.decline_code <> ''
  ORDER BY a.invoice_id,
           a.decline_code IN ('incorrect_number', 'lost_card', 'pickup_card', 'stolen_card',
             'revocation_of_authorization', 'revocation_of_all_authorizations',
             'transaction_not_allowed') DESC,
           a.created_at DESC, a.id DESC
) newest
WHERE decline_code = 'authentication_required';
```

The codes in the list are Stripe's hard declines (`internal/domain/hard_decline.go`).

## Fix

- **Send the customer the payment link.** Use **Email payment link** on the
  notice. The customer pays on the hosted invoice page and confirms with
  their bank there. When the server can't send email, the notice offers
  **Copy payment link** instead: send the link yourself.
- **Or ask for a different card.** **Add payment method** on the customer
  page sends a setup link; the card saved on it becomes the default, and
  **Collect payment** charges it.

Don't use **Collect payment** for this invoice with the same card. It
charges without the customer, and Stripe asks for the confirmation again.
On an invoice you made, the customer gets another email.

## Verify

Read the invoice again. Once the customer has paid, `status` is `paid` and
`attention` is gone. Once a different card is the default, the notice is the
ordinary "Payment failed" one until **Collect payment** charges that card.

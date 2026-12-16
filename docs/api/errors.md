# Errors

When a request fails, Hardcount answers with an HTTP status and a JSON body
that names the problem with a `code`. This page shows the body, what each
status means, and every code the API sends, with what to do about it.

## The error body

Every error has this shape, including an unknown path and a method the path
does not take:

```json
{
  "error": {
    "type": "invalid_request_error",
    "code": "validation_error",
    "message": "external_id is required",
    "request_id": "req_<id>",
    "param": "external_id"
  }
}
```

| Field | Always there | What it is |
|---|---|---|
| `type` | Yes | The kind of error; see [Statuses](#statuses) |
| `code` | Yes | A stable name for the problem. Branch on it in your code. |
| `message` | Yes | A sentence for people. Do not parse it: the words can change. |
| `request_id` | Yes | The request's ID; see [Find a request in your logs](#find-a-request-in-your-logs) |
| `param` | No | The field or query parameter that failed, when one did |

A few answers add fields beside `error`; see
[Answers in another shape](#answers-in-another-shape).

## Statuses

| Status | `type` | Meaning | Retry? |
|---|---|---|---|
| `400` | `invalid_request_error` | The request cannot be read: the body is not JSON, or a field has the wrong JSON type | No. Fix the request. |
| `401` | `authentication_error` | No key, or a wrong, revoked or expired one | No. Fix the key. |
| `402` | `card_error` | The card did not pay: the bank declined it, or wants the customer to confirm. Nothing was charged. | See the code |
| `403` | `authentication_error` | The key or session may not do this | No |
| `404` | `invalid_request_error` | The resource or the path does not exist | No |
| `405` | `invalid_request_error` | The path does not take this method. The `Allow` header lists the ones it takes. | No |
| `409` | `invalid_request_error` | It conflicts with what exists: a duplicate, or the resource is in the wrong state for this action | Sometimes; see the code |
| `413` | `invalid_request_error` | The body is too large | No. Send less. |
| `422` | `invalid_request_error` | A field or a business rule failed | No. Fix the request. |
| `429` | `rate_limit_error` | Too many requests | Yes, after `Retry-After` seconds |
| `500` | `api_error` | Something went wrong on the server | See [Retry after an error](#retry-after-an-error) |
| `502` | `api_error` | Stripe or the email server refused or did not answer | See the code |
| `503` | `api_error` | A part of Hardcount was not available for a moment | Mostly; see the code |
| `504` | `api_error` | The request ran past its time limit before any answer was written | See [Retry after an error](#retry-after-an-error) |

## Every code

The status sets the default code. A more specific code replaces it where
the API has one.

### 400 Bad Request

| `code` | When | What to do |
|---|---|---|
| `invalid_request` | The body is not one JSON value, or a field has the wrong JSON type (`invalid JSON body`). A usage batch has no events or more than 1,000. | Fix the request |
| `snapshot_events_only` | The Stripe webhook endpoint got a thin event, Stripe's other payload style. Nothing was recorded. | In Stripe, add an event destination with the Snapshot payload style, save its signing secret in **Settings → Payments**, and delete the thin one |

### 401 Unauthorized

| `code` | When | What to do |
|---|---|---|
| `unauthorized` | No key or session, or a wrong, revoked or expired one. Also a wrong sign-in, and a bad public cost-dashboard link. | Fix the key. The messages: [When a key is refused](authentication.md#when-a-key-is-refused). |

### 402 Payment Required

Only `POST /v1/invoices/{id}/collect` answers `402`. The answer is stored
under the request's `Idempotency-Key`: the same key gets it again and charges
nothing, and a new key charges the card again.

| `code` | When | What to do |
|---|---|---|
| `card_declined` | The bank declined the card. The message gives the reason when Stripe sent one, such as "Card was declined: Insufficient funds." | Charge again later with a new key, or ask the customer for another card. If the bank refused the card for good, Collect answers `409` `card_refused` until the customer saves another. |
| `authentication_required` | The bank wants the customer to confirm this payment, which a charge made without them can't do | Send the customer the payment link: they pay and confirm on the hosted invoice page |

### 403 Forbidden

| `code` | When | What to do |
|---|---|---|
| `forbidden` | The key's type may not call this route. A route that takes only a dashboard session. A browser request from another site. The other mode's Stripe connection. | Use the right key; see [Authentication](authentication.md) |

### 404 Not Found

| `code` | When | What to do |
|---|---|---|
| `not_found` | The resource, or one the body names, does not exist in this account and mode. A bad hosted invoice link gets it too. | Check the ID and the key's mode |
| `route_not_found` | No route has this path | Check the URL |

### 405 Method Not Allowed

| `code` | When | What to do |
|---|---|---|
| `method_not_allowed` | The path does not take this method | Use a method from the `Allow` header |

### 409 Conflict

Most of these say the resource is in the wrong state now. Read it again, then
decide.

**Duplicates and state**

| `code` | When | What to do |
|---|---|---|
| `already_exists` | A value that must be unique is taken, such as a customer's `external_id`. `param` names it. | Use another value, or read the one that exists |
| `invalid_state` | The resource is in the wrong state for this action | Read it, wait or change it, then try again |
| `concurrent_change` | Another change to the same records stopped the request: Postgres broke a deadlock or ended the request's wait for a lock; for a move or end of a customer's plan, or an archive, the plan changed twice while its final invoice was priced; for a plan update or a recipe install, another plan became the default for new customers at the same time. For a customer create with a plan or a move: a price change on that plan, effective from now, committed while the request ran. For a move: the customer's plan ended after the move arrived. Only the routes listed below answer it. | Send the same request again. With an `Idempotency-Key`, the same key works. Some steps stay done (below). |
| `already_bootstrapped` | `POST /v1/bootstrap` after the first account exists | Do not retry |
| `member_elsewhere` | `GET /v1/auth/invite/{token}` or `POST /v1/auth/accept-invite`, which the invited person's browser calls: the invited email already belongs to another account on this server, and an email can belong to only one. | Do not retry. The person who sent the invitation invites a different address. |

These routes answer `concurrent_change`:

- Customers: create, update (an archive included), write the billing
  profile, and move or end their plan.
- Plans: update.
- Recipes: install, when it makes its plan the default for new customers.
- Invoices: create, record payment, and collect when it settles the invoice
  without a card charge.

Postgres ends a wait for a lock only when a `lock_timeout` is set, for
example on the database user Hardcount runs as. On any other route or step,
a deadlock or an ended lock wait answers `500` `internal_error`, which an
`Idempotency-Key` stores ([Idempotency](idempotency.md)).

A move or end of a customer's plan, and an archive, price the final
invoice before they write anything. When the plan changes in
that time, for example because its billing period closes, the request
writes nothing and prices once more on its own. If the plan changes again,
the request answers `concurrent_change` and nothing changes.

A customer create with a plan, or a move, starts the customer on the plan
at the request's time. A price change on that plan, effective from now
(`effective: from_now`), can commit after the request arrived and before
it starts the customer. Then the request writes nothing, a move's final
invoice included, and answers `concurrent_change`. Sent again, it starts
after the change.

A move also answers `concurrent_change` when the customer's plan ended after
the move arrived: an end sent a moment later finished first. A plan started
before that end could bill a day twice. Sent again, the move starts after
the end.

After `concurrent_change`, a step that the request saved on its own before
Postgres stopped it stays done. The routes not listed here save nothing
first:

- **A move or end of a customer's plan, and an archive:** the
  invoice for a billing period that had already ended. Credit may already
  have paid it. The request sent again does not bill that period twice.
- **Collect:** the customer's credit that the request applied to the invoice
  before the settle that Postgres stopped. If Postgres stopped the credit apply
  itself, nothing was applied. Sent again, Collect applies only what is still
  due, and marks the invoice paid when credit covers it.

**Idempotency** ([how idempotency keys work](idempotency.md))

| `code` | When | What to do |
|---|---|---|
| `conflict_idempotency` | A request with this `Idempotency-Key` is still running or did not finish. Hardcount answers at once, without waiting for it. | Wait a moment, then retry with the same key. Wait longer before each later try. |
| `conflict_idempotency_unresolved` | A request with this key started more than 15 minutes ago and never recorded an answer | Check whether the change happened; retry with a new key only if not |

**Pricing**

| `code` | When | What to do |
|---|---|---|
| `price_exists` | The plan already prices this meter with the same `dimension_match` | Change that price instead |
| `price_conflict` | Another price on the plan and meter would take the same events with the same number of labels | Make one price more specific |
| `plan_not_from_price_list` | An update-prices route on a plan no price list made, or made by a list this release no longer has | Change the plan's prices by hand |
| `price_list_changed` | `POST /v1/plans/{id}/update-prices`: a price or provider cost the preview shows, the plan's record or the list changed after the preview whose fingerprint was sent, or the `markup_percent` or `providers` sent are not the preview's | Preview again, then send its fingerprint with the same markup and providers |

**Subscriptions**

| `code` | When | What to do |
|---|---|---|
| `unbilled_period` | A billing period has ended and could not be invoiced, so the change waits | Fix the billing failure (`POST /v1/subscriptions/{id}/retry-billing`), then try again |
| `customer_has_plan` | A change would give a customer a second active plan. A customer has one plan at a time, and the plan routes end the old plan first, so this is not expected. | Read the customer, then move them with `POST /v1/customers/{id}/plan` |
| `billing_not_failing` | `retry-billing` on a subscription whose billing is not failing | Nothing to do |

**Invoices and payments**

| `code` | When | What to do |
|---|---|---|
| `payment_in_flight` | A card charge for the invoice is running, or its result is not known yet. Every charge takes a second or so. A void, offline payment, refund of unused credit, collection or email would run at the same time as that charge. | Wait a few minutes, then retry. After an unclear answer from Stripe, Hardcount can take about an hour to settle the charge. On an unclear charge (`unknown`), a void or an offline payment goes through once 5 minutes have passed since the charge began. |
| `payment_in_progress` | A payment for this invoice is already in progress, on the hosted page for example | Wait, then read the invoice |
| `not_payable` | The invoice cannot be paid now, for example it is voided. Collect answers it for a draft that is not a top-up, a voided invoice and a written-off one; the hosted page answers it for a paid one too. | Do not retry. For a written-off debt, record an offline payment or issue a new invoice. |
| `customer_topup_off` | A customer's purchase from their credit page, when the account has no smallest purchase set (`customer_topup_min_cents`), or the customer is archived | Set the smallest purchase in **Settings** to let customers buy. An archived customer cannot buy. |
| `topup_too_old` | The top-up was made more than 60 days ago and is still unpaid, so no payment starts on it and none is recorded. Collect, Record a payment and the hosted page's Pay answer it. A payment that started earlier still settles. | Do not retry. Withdraw the top-up and sell the credit again. |
| `invoice_already_paid` | Collect on a paid invoice | Nothing to do |
| `no_payment_method` | Collect when the customer has no card set up. With no Stripe keys for the mode, Collect answers `stripe_not_connected` instead. | Send the customer a setup link |
| `no_amount_due` | Collect on an invoice that credit covered while the request ran, so it was not marked paid | Send Collect again: it marks the invoice paid. |
| `amount_below_minimum` | The amount is below Stripe's smallest card charge | Void it, record an offline payment, or bill it later |
| `paid_from_credit` | Collect on a usage invoice that credit does not cover, or a payment recorded on one. Credit is the only thing that pays it: the credit applied stays applied, and what is left is taken from the customer's next credit purchase | Wait for that purchase, or void it. For money the customer sent, sell them a top-up whose credit is the amount due, priced so its total with tax is what they sent, and record the payment there |
| `card_refused` | The bank refused the saved card for good | Ask the customer for a new card |
| `invoice_not_sendable` | You asked to email a voided invoice, or a draft that is not a top-up | Finalize the draft first, or do not send it |
| `invoice_lines_changed` | The invoice changed while the request ran | Read it again, then retry |
| `tax_provider_outage` | `POST /v1/invoices/{id}/finalize`: the tax provider did not answer. The invoice stays a draft, with the failure saved. | Finalize again later, with your own backoff: it goes through once the provider answers |
| `tax_unknown` | `POST /v1/invoices/{id}/finalize`: the tax provider failed for a reason Hardcount could not tell. The invoice stays a draft, with the failure saved. | Finalize again once, later. If it answers the same, act on the message, or check the tax setup in **Settings** |
| `tax_provider_auth` | `POST /v1/invoices/{id}/finalize`: the tax provider refused the account's key. The invoice stays a draft, with the failure saved. | Fix the Stripe key under **Settings**, then finalize again. Finalizing again alone answers the same |
| `tax_provider_not_configured` | `POST /v1/invoices/{id}/finalize`: the tax provider in **Settings** is not set up for this mode. The invoice stays a draft, with the failure saved. | Connect Stripe for this mode, or choose another tax provider, which changes both live and test; then finalize again. Finalizing again alone answers the same |
| `tax_customer_data_invalid` | `POST /v1/invoices/{id}/finalize`: the tax provider refused the customer's billing details. The invoice stays a draft, with the failure saved. | Fix the customer's billing details, then finalize again |
| `tax_jurisdiction_unsupported` | `POST /v1/invoices/{id}/finalize`: the tax provider cannot tax the customer's location. The invoice stays a draft, with the failure saved. | Add a tax registration for that place in Stripe, or fix the customer's address, then finalize again |
| `invoice_not_manual` | You tried to add a line to a top-up, which is created whole, or to a usage invoice still a draft from v0.12.0 or earlier | Bill the charge on its own invoice |
| `customer_currency_conflict` | A one-off invoice's currency is not the customer's billing currency | Use the customer's currency |
| `stripe_refund_unresolved` | Retrying a credit note's refund, refunding a top-up's unused credit (commit relief), or marking a refund as returned another way, while a refund made in Stripe for this invoice is not recorded yet, or is still in progress at Stripe | If it is not recorded: record it, attach it or dismiss it on the invoice. If it is in progress: wait for Stripe to settle it. Then send the request again. |
| `dispute_loss_unrecorded` | Refunding a top-up's unused credit (commit relief) while a dispute the customer's bank won on its payment has no credit note yet | Write it with `POST /v1/invoices/{id}/disputes/{dispute_id}/record-loss`, then refund what is left |
| `credit_block_changed` | The customer's credit changed while it was being returned | Retry |
| `payment_disputed` | Refunding a top-up's unused credit (commit relief), or marking a credit note's refund returned another way, while the customer's bank disputes the payment | Answer the dispute in Stripe and wait for its outcome. For unused credit: refund it if you win. For a credit note's refund: retry it if you win, or mark it returned another way if you lose. |
| `stripe_customer_already_set` | Two first card actions for the same customer ran at once, and each made a Stripe customer. The other one's was recorded, and Hardcount could not read it back. | Retry: it uses the Stripe customer recorded |

**Setup on this server**

| `code` | When | What to do |
|---|---|---|
| `email_not_configured` | An action that sends email, on a server with no email set up (`SMTP_HOST`). Nothing was sent. | The person who runs your server sets up email: [Email setup](../ops/email-setup.md) |
| `stripe_not_connected` | An action that needs Stripe, in a mode with no Stripe keys | Connect Stripe under **Settings** |
| `return_address_not_set` | A setup link (`send-setup-email`, or `setup-session` with no `return_url`) on a server with no `CUSTOMER_PORTAL_URL`, so Stripe would have no page to send the customer back to. Nothing was created at Stripe. | The person who runs your server sets `CUSTOMER_PORTAL_URL`: [Settings](../settings.md) |
| `online_payment_unavailable` | The hosted invoice page cannot take a card, or a customer's purchase from their credit page cannot start: the seller has not connected Stripe for this mode, or the server has no address for Stripe to send the customer back to (`HOSTED_INVOICE_BASE_URL`) | The customer pays another way. For a purchase: connect Stripe, or set `HOSTED_INVOICE_BASE_URL` |

**Rare: a record that must be unique already exists**

These guard against a record being written twice, mostly by Hardcount's own
billing run. A request rarely gets one. Do not retry; read the invoice or
the credit ledger, and report it if the state looks wrong:
`invoice_number_taken`, `invoice_billing_period_taken`,
`invoice_public_token_collision`, `invoice_unique_violation`,
`credit_reversal_source_taken`,
`credit_commit_fund_taken`, `credit_unique_violation` and
`credit_source_amount_mismatch`.

### 413 Payload Too Large

| `code` | When | What to do |
|---|---|---|
| `batch_too_large` | A `POST /v1/usage-events/batch` body is over 1 MB, or a `POST /v1/integrations/litellm/spend` body is over 32 MB. Nothing was saved. | Send smaller batches |
| `payload_too_large` | The body is over the 1 MB limit, with or without an `Idempotency-Key`. Nothing was changed, and the answer is not kept for the key. A Stripe webhook body over 64 KB gets it too. | Send a smaller body. For a Stripe webhook, nothing: Stripe's events are smaller. |

### 422 Unprocessable Entity

| `code` | When | What to do |
|---|---|---|
| `validation_error` | A field failed a rule, such as a missing `external_id`, a bad `limit`, a list `sort` or `dir` the list does not take, a field the operation does not take, or a query parameter it does not take. A list filter that takes a fixed set of values got another, such as `status` on the invoice list. `param` names it. | Fix the field |
| `batch_rejected` | At least one event of a usage batch failed. Nothing was stored. The body lists each failure in `errors`. | Fix the events named, then send the whole batch again |
| `idempotency_error` | An `Idempotency-Key` was first used by another caller (another API key or dashboard user) or with a different method, path, query string or body | Use a new key for a new request |
| `customer_has_no_plan` | An invoice preview or a usage summary for a customer with no plan | Send `subscription_id`, or a period with `from` and `to` |
| `subscription_has_no_cycle` | An invoice preview for a subscription with no current billing period | Send a period |
| `missing_email` | You asked to email a payment-method link to a customer with no email | Add an email |
| `note_too_long` | That email's note is over 2,000 characters | Shorten it |
| `invalid_state` | You asked to rotate the public link of a draft invoice | Finalize the invoice first |
| `tax_customer_data_invalid` | A top-up, or a customer's purchase from their credit page: the tax provider refused the customer's billing details. Nothing was made. | Fix the customer's billing details, then retry. The same request unchanged answers the same. |
| `tax_jurisdiction_unsupported` | A top-up, or a purchase from a credit page: the tax provider cannot tax the customer's location. Nothing was made. | Add a tax registration for that place in Stripe, or fix the customer's address, then retry. The same request unchanged answers the same. |
| `invalid_or_expired` | The dashboard's check of a password-reset link (`GET /v1/auth/password-reset/check`) found it unknown, expired or used. Setting the password, or accepting an invite, with a bad token answers `validation_error` with `param: token` instead. | Ask for a new link |

### 429 Too Many Requests

Each sends a `Retry-After` header with the seconds to wait.

| `code` | When | What to do |
|---|---|---|
| `rate_limited` | Over a [rate limit](rate-limits.md), such as a credit page's purchases | Wait `Retry-After` seconds, then retry |
| `login_throttled` | Too many failed sign-ins for an email | Wait, then sign in again |
| `cooldown_active` | Someone asked to email this customer a payment-method link less than a minute ago, and that request passed the checks on the body, the customer, its email and SMTP, even if it then failed. Counted only on a server with Redis. | Wait a minute, then send it with a new `Idempotency-Key`: this answer is stored like any other |

### 500 Internal Server Error

| `code` | When | What to do |
|---|---|---|
| `internal_error` | An unexpected fault. The details are in the server's log, not in the answer. | See [Retry after an error](#retry-after-an-error). Look up the `request_id` in the logs. |

### 502 Bad Gateway

| `code` | When | What to do |
|---|---|---|
| `provider_error` | Stripe refused the request itself, such as a payment method it does not know. Nothing was charged. A declined card is a `402`. | Do not retry blindly. On Collect, the invoice's `last_payment_error` gives Stripe's reason. |
| `payment_outcome_unknown` | Stripe never answered, or did not run a Retry refund request (an invalid Stripe API key) after an earlier request under the same key. The charge or refund may have gone through. | Check the invoice before you retry |
| `stripe_key_unusable` | Stripe refused the account's key, or no key is connected for this mode. Nothing was charged. If Stripe refused the key on the confirm, the invoice shows `unknown` until the first scheduled run after the key works again. A card setup link answers it too when Stripe refuses the key. | Fix the Stripe key under **Settings** |
| `stripe_error` | The hosted page could not start a Stripe Checkout session | Try again later |
| `smtp_error` | The email server refused the test email. The message says what it answered. | Fix the email settings |
| `email_enqueue_failed` | An email could not be queued | Retry |

### 503 Service Unavailable

| `code` | When | What to do |
|---|---|---|
| `authentication_unavailable` | Hardcount could not check the key or session | Retry the same request |
| `idempotency_unavailable` | Hardcount could not record the `Idempotency-Key`, so it ran nothing | Retry with the same key after `Retry-After` (1 second) |
| `ingest_unavailable` | The usage store did not answer, or could not write the events. | Send the same events, with the same keys, after `Retry-After` (1 second): each is recorded once |
| `collect_unavailable` | `POST /v1/invoices/{id}/collect` stopped before it asked Stripe to take money, for example because of a database fault, unreadable Stripe credentials, too many recent Stripe failures, or a `429` or an unclear answer from Stripe to creating the payment. No card was charged. Credit it applied stays applied, and is not applied twice. | Retry the same request after `Retry-After` (1 second), with the same `Idempotency-Key` if you sent one. If that answers `409` `payment_in_flight`, wait as that code says. |
| `gate_unavailable` | `GET /v1/gate` holds no answer younger than 5 minutes for the customer, and the read failed or took over 2 seconds | Use the last answer you kept, and ask again after `Retry-After` (1 second) |
| `currency_unavailable` | `POST /v1/invoices`, or a purchase from a credit page, could not read the customer's currency. No invoice was made. | Retry the same request, with the same `Idempotency-Key` if you sent one |
| `settings_unavailable` | `POST /v1/invoices/{id}/finalize` could not read the account's time zone, which sets the due date of a draft created before invoices carried their own zone. The invoice was not finalized. | Retry the same request after `Retry-After` (1 second), with the same `Idempotency-Key` if you sent one |
| `tax_provider_outage` | A top-up, or a purchase from a credit page: the tax provider did not answer. Nothing was made. | Retry the same request: it goes through once the provider answers |
| `tax_provider_auth` | A top-up, or a purchase from a credit page: the tax provider refused the account's key. Nothing was made. | Fix the Stripe key under **Settings**, then retry. A retry alone answers the same. |
| `tax_provider_not_configured` | A top-up, or a purchase from a credit page: the tax provider in **Settings** is not set up for this mode. Nothing was made. | Connect Stripe for this mode, or choose another tax provider, which changes both live and test; then retry. A retry alone answers the same. |
| `tax_unknown` | A top-up, or a purchase from a credit page: the tax provider failed for a reason Hardcount could not tell. On `POST /v1/invoices`, the message has the provider's words. Nothing was made. | Retry once. If it answers the same, act on the message, or check the tax setup in **Settings**. |
| `tax_unavailable` | A top-up: Hardcount could not read the account's tax settings, or could not work out the tax. Nothing was made. | Retry the same request |
| `unbilled_usage_unavailable` | Record-loss, or a credit note with `stripe_refund_id` on a top-up, could not read the customer's usage not invoiced yet, which the note counts as credit already used. Nothing was written. | Retry the same request after `Retry-After` (1 second), with the same `Idempotency-Key` if you sent one |

### 504 Gateway Timeout

| `code` | When | What to do |
|---|---|---|
| `timeout` | The request ran past its 30-second time limit before any answer was written. A request that runs too long can also end with `500` `internal_error`. | See [Retry after an error](#retry-after-an-error) |

## Retry after an error

- **`4xx`:** do not send the same request again, except after `409` codes
  that say so and after `429`. Fix the request first. If it carried an
  `Idempotency-Key`, send the fixed request with a new key: the answer was
  stored, and the old key with a changed body answers `422`
  `idempotency_error`. A `400` `invalid JSON body` is not stored: send the
  fixed body with the same key. A `402` needs no fix: nothing was charged,
  and to charge again you send the same request with a new key.
- **`429` `rate_limited` and `login_throttled`:** wait `Retry-After`
  seconds, then send the same request, with the same key. Nothing ran and
  nothing was stored. `cooldown_active` is stored: see its row above.
- **`503` `authentication_unavailable` and `idempotency_unavailable`:** send
  the same request with the same key. Nothing ran.
- **`503` `ingest_unavailable`:** send the same events with the same keys.
  Each is recorded once, even if the store wrote them before its answer was
  lost.
- **`503` `collect_unavailable`:** no card was charged. Send the same request
  with the same key. If that answers `409` `payment_in_flight`, wait as that
  code says.
- **`503` `currency_unavailable`, `settings_unavailable` and
  `unbilled_usage_unavailable`:** the change was not made, and a `503` is never
  stored. Send the same request with the same key.
- **`503` `tax_provider_outage`, `tax_unknown` and `tax_unavailable`:** no
  top-up was made. Send the same request. For `tax_provider_auth` and
  `tax_provider_not_configured`, fix the tax setup first: a retry alone gets
  the same answer.
- **`500`, `502` and `504` on a usage route:** send the same events with
  the same keys. A key is never counted twice.
- **`500`, `502` and `504` on another write sent with an `Idempotency-Key`:**
  the answer is stored, so a retry with the same key gets it again. That
  includes the `500` `internal_error` of a crash inside Hardcount. Read the
  resource to see whether the change happened, and retry with a new key only
  if it did not. See
  [Idempotency](idempotency.md#what-a-retry-with-the-same-key-gets).

## Find a request in your logs

Every answer has a `Hardcount-Request-Id` header, such as
`req_d3l2a8c5d6q3f0bnsp0g`. An error has the same value in `request_id`.
Hardcount makes the ID itself; a request cannot set it.

The server writes one JSON log line per request, with the ID in the
`request_id` field. Every other line the request writes, such as the
details of a `500`, carries it too. To find them on a
[quick start](../quick-start.md) install:

```bash
cd deploy/compose
docker compose logs hardcount-api | grep 'req_d3l2a8c5d6q3f0bnsp0g'
```

Under `make dev`, search the terminal output of the API.

## Request bodies

A request body may hold only the fields its operation lists in the
[API reference](../api-surface.md#the-full-reference).

- Any other field is refused with `422` and `param` naming it. That includes
  a misspelled field, a field the operation does not take, a field the
  server sets (such as `id`, `tenant_id` or `created_at`), and a name in
  another case (such as `Email` for `email`). Nothing is changed.
- A usage batch names each such event in `errors` instead.
- An operation with no request body, such as
  `DELETE /v1/customers/{id}/plan`, takes no body, `{}` or `null`.
- A body that is not one JSON value, holds text that is not valid UTF-8 (a
  `\u` escape of half a surrogate pair counts), or sends a field twice in one
  object is refused with `400`, before any other fault in it. A field sent
  twice is named in `param`. In a usage batch this refuses the whole batch.
- A body that is `null` is refused with `400`, unless the body is optional.
- The Stripe webhook and the LiteLLM callback are the exceptions: they take
  their sender's body as it comes.

Bodies are limited to 1 MB, LiteLLM callback bodies to 32 MB, and Stripe
webhook bodies to 64 KB. A larger body gets `413`: `batch_too_large` from
the usage batch and the LiteLLM callback, `payload_too_large` from the
other routes.

## Query parameters

A query string may hold only the parameters its operation lists in the
[API reference](../api-surface.md#the-full-reference).

- Any other is refused with `422` `validation_error`, `param` naming it and
  the message `unknown query parameter "<name>"`. That includes a misspelled
  filter, such as `staus` for `status`. When several are unknown, `param`
  names the first in sorted order.
- A parameter sent with an empty value, such as `status=`, is still one the
  operation takes.
- A query string that does not parse (a bad `%` escape, or `;` between
  parameters) is refused whole, with no `param`.
- The Stripe webhook and the cost dashboard's public link take any query
  string.

## Answers in another shape

- **A rejected usage batch** (`422` `batch_rejected`) has, beside `error`,
  `errors` (one line per failing event), `ingested: 0` and `total`.
- **`POST /v1/billing/run`** answers `206` when some subscriptions could not
  be billed, with `invoices_generated` and `errors`.
- **A replayed `Idempotency-Key`** returns the first answer's body byte for
  byte.
- **A CSV export** that fails partway ends with a row that starts
  `EXPORT_INCOMPLETE`, or stops with no such row when the connection is
  cut. Treat a file as complete only if your client got the whole response
  without an error.
- **`GET /health/ready`** answers `503` with `{"status", "checks"}`.
- **Plain text, not JSON**, comes from two places:
  - The HTTP server itself, before Hardcount sees the request. A request it
    cannot parse gets `400`; headers over about 12 KB get `431`; an unknown
    transfer encoding gets `501`; an unsupported HTTP version gets `505`.
    These answers have no `Hardcount-Request-Id`.
  - `/metrics`, the Prometheus route, answers a plain-text `500` if it
    cannot read the metrics.

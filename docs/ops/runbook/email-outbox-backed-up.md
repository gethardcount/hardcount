# Emails not going out

Hardcount queues every email in the `email_outbox` table, and a background job
sends them through your SMTP relay. Back to the [runbook index](index.md).

## Symptom

- `hardcount_email_outbox_failing_emails{mode="live"}` is above 0. These emails
  were tried 3 or more times and queued over 30 minutes ago, and they keep
  failing.
- `hardcount_email_outbox_oldest_due_age_seconds{mode="live"}` is above 1800.
  An email has been due for 30 minutes and no replica has sent it.
- `hardcount_email_outbox_dead_lettered_total` rises. Emails were dead-lettered:
  set aside as `failed` and never tried again on their own.
- `hardcount_email_outbox_pending` is above 1000.
- Customers report missing invoice emails.

## Why

- **The SMTP relay refuses the mail.** The emails keep failing. The relay's
  reply is in `last_error`. Common ones:
  - `554 Message rejected: Email address is not verified` (AWS SES): the
    sender is not verified with the relay. In the SES sandbox the
    recipient must be verified too.
  - `550 The from address does not match a verified Sender Identity`
    (SendGrid): the sender is not verified with the relay.
  - `535`: the relay rejected the SMTP username or password, often after a
    credential rotation.
  - `454`: the relay's sending quota or rate is used up, as in the SES
    sandbox.

  Hardcount retries these for about 52 hours (15 tries), then dead-letters them
  with `cause="max_attempts"`.
- **The address can never get mail.** It bounced, or it is not a valid
  address. These are dead-lettered at once, with `cause="permanent"`. A bounce is the relay's answer to the
  recipient address: 550 to 553 without a `5.7.x` status, or any 5xx with
  a `5.1.x` or `5.2.x` status. A refusal of the sender or of the message
  is retried, whatever its code.
- **Hardcount has no relay.** `SMTP_HOST` is not set, and `last_error` is
  `email: SMTP not configured (SMTP_HOST unset)`. Hardcount reads the setting
  only at start-up, so a retry cannot succeed until it restarts with it set.
  Each email is dead-lettered at its first try, with `cause="permanent"`, and
  `failing_emails` and the oldest due age stay near 0.
  - On such a server the dashboard refuses to send email. Receipts,
    payment-failed notices and, with `DASHBOARD_BASE_URL` set, password
    resets are still queued. So is any email queued before a restart that
    dropped `SMTP_HOST`.
  - A receipt or payment-failed notice shows on the invoice's Activity card
    as "Receipt email couldn't be sent" (or "Failed payment notice couldn't
    be sent"), with "Email sending is not set up on this server." on the line
    below. The customer's Sent emails card shows it as Failed, with the
    stored error `email: SMTP not configured (SMTP_HOST unset)`. A password
    reset shows on no card; the **Forgot password?** page says email is not
    set up.
  - Only the replica that leads the `email_outbox` role sends, and its mark
    holds for every replica. Set `SMTP_HOST` on every replica. After a
    restart or rollout that sets it, run step 4 of the fix.
- **The sending job is stopped or behind.** Due emails wait, and the oldest
  due age grows. Hardcount sends about 20 to 30 emails a minute, from one
  replica at a time, so a
  billing day that queues many invoice emails at once takes a while to
  drain. If the age grows and no emails are sent at all, see
  [A background job is stuck](background-job-stuck.md) for the
  `email_outbox` role.

## Check

```sql
SET app.bypass_rls = 'on';
-- Emails that keep failing, and the relay's reply
SELECT livemode, email_type, attempts, created_at, last_error
FROM email_outbox
WHERE status = 'pending' AND attempts >= 3
  AND created_at < now() - interval '30 minutes'
ORDER BY created_at
LIMIT 20;

-- The queue by type and status
SELECT email_type, status, count(*), max(attempts) AS max_attempts
FROM email_outbox
WHERE status IN ('pending', 'failed')
GROUP BY email_type, status
ORDER BY count(*) DESC;

-- Most common reasons for dead-lettered emails
SELECT email_type, last_error, count(*)
FROM email_outbox
WHERE status = 'failed' AND last_error IS NOT NULL
GROUP BY email_type, last_error
ORDER BY count(*) DESC
LIMIT 10;
```

A `last_error` that begins `email outbox: unknown email_type` means
different things by row status:

- On a **pending** row: a replica older than the code that wrote the row
  claimed it, during a rolling deploy. It is retried with growing waits (the
  backoff ramp), and a replica that knows the type delivers it.
- On a **failed** row: no replica knew the type for the whole ramp. The
  code that writes this email type shipped without its dispatcher case.

A `last_error` that begins `email: recipient is not a single valid email
address` is not a provider problem. The row holds an address saved by
v0.8.2 or earlier, before Hardcount refused names, quotes and angle brackets,
so it failed at once with
no retry. Retrying the row sends the same address and fails again. Fix the
customer's email or CC list (or the member's email) and send again.

A `last_error` that begins `email outbox: handler panic` is a bug in
Hardcount, not a provider problem. The email is retried with growing waits,
like any other error.

1. Find the ERROR line `email outbox: handler panicked; counting a failed
   attempt` with the row's `outbox_id`. Its `stack` field shows where.
2. Report the stack as a bug. A row that keeps panicking fails after 15
   tries. Once a version that fixes the bug runs, step 4 of the fix sends
   it again, unless it is a password reset or payment setup email (see
   step 4). If the row was queued more than 7 days ago, widen step 4's
   `created_at` window to include it.

An email that panicked on an earlier version failed on its first try. Its
`last_error` begins `email outbox: payload decode failed: handler panic`,
and step 4 leaves it out. To send one again:

```sql
SET app.bypass_rls = 'on';
UPDATE email_outbox
SET status = 'pending', attempts = 0, next_attempt_at = now()
WHERE status = 'failed' AND id = '<the row id>'
  AND email_type NOT IN ('password_reset', 'payment_setup_link', 'payment_setup_request');
```

The `email_type` filter leaves out password resets and payment setup
emails, as step 4 does. Their links expire: a reset link after 1 hour, a
setup link after 24 hours. For those, follow step 4: the user asks for a
new reset, or you send a new setup link.

## Fix

1. Fix the cause in `last_error`. Verify the sender with the relay, correct
   `SMTP_USERNAME` and `SMTP_PASSWORD`, raise the relay's quota, or set
   `SMTP_HOST`. Hardcount reads the `SMTP_*` settings at start-up, so restart it
   after changing them.
2. Once the relay accepts mail, run step 3. If you skip it, each pending
   email waits for its next try, up to 12 hours away, and
   `hardcount_email_outbox_failing_emails` keeps paging until then.
3. Set `next_attempt_at` to now for every pending row:

   ```sql
   SET app.bypass_rls = 'on';
   UPDATE email_outbox SET next_attempt_at = now()
   WHERE status = 'pending' AND attempts < 15;
   ```

4. Send dead-lettered emails again. Narrow the `created_at` window to the
   incident:

   ```sql
   SET app.bypass_rls = 'on';
   -- status = 'failed' keeps this off emails that are being sent or were sent.
   -- It takes emails that ran out of tries, and emails that failed because
   -- SMTP_HOST was not set.
   UPDATE email_outbox
   SET status = 'pending', attempts = 0, next_attempt_at = now()
   WHERE status = 'failed'
     AND (attempts >= 15 OR last_error LIKE '%SMTP not configured (SMTP_HOST unset)%')
     AND email_type NOT IN ('password_reset', 'payment_setup_link', 'payment_setup_request')
     AND created_at > now() - interval '7 days';
   ```

   - A failed row keeps its links and PDF, so it can be sent again.
   - Other emails that failed at once are left out: a bounce, or an invalid
     address. A requeued email goes to the address saved in it, so
     it would fail again. Fix the customer's email, then send the email
     again from the dashboard.
   - Password resets and payment setup emails are left out: their links
     expire (a reset link after 1 hour, a setup link after 24 hours), so a
     requeued one may carry a dead link. The user asks for a new reset with
     **Forgot password?**, or you make a link with
     [`hardcount password-link`](../email-setup.md#reset-a-password-without-email);
     send a new setup link from the customer's page.
   - To accept the loss instead, tell the affected customers.

## Verify

`hardcount_email_outbox_failing_emails` falls to 0 as the pending emails are
sent,
`hardcount_email_outbox_oldest_due_age_seconds` stays near 0, and
`hardcount_email_outbox_dead_lettered_total` stops rising.

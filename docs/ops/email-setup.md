# Set up email

Hardcount sends email through your email provider's SMTP server. SMTP is the standard way programs hand email to a provider. This page connects a provider, checks that email arrives, and says what happens when an address bounces.

Hardcount sends:

- invoices, receipts and credit notes,
- payment-failed emails and links to add a payment method,
- password resets.

Hardcount sends about 20 to 30 emails a minute, and you cannot change that. Emails above that rate wait in a queue and go out in order. Hardcount sends only through SMTP, so it cannot show opens or clicks.

## Connect a provider

1. Set the SMTP settings on the Hardcount server. Your provider gives you these values; [Settings for each provider](#settings-for-each-provider) has them for common ones.

   ```bash
   SMTP_HOST=smtp.your-provider.com
   SMTP_PORT=587
   SMTP_USERNAME=your-username-or-apikey
   SMTP_PASSWORD=your-password-or-apikey-secret
   SMTP_FROM=billing@yourdomain.com
   SMTP_TLS=starttls         # starttls (default) | implicit | none
   ```

   `SMTP_TLS` is how the connection is encrypted: `starttls` for port 587, `implicit` for port 465. `none` sends in plain text: use it only for a local test inbox, never in production, where Hardcount refuses to send with it. Any other value, such as `tls`, stops start-up.

2. Set the web addresses that the links in emails point to. With the one-VM install, all of them use your dashboard's address.

   ```bash
   HOSTED_INVOICE_BASE_URL=https://billing.example.com
   DASHBOARD_BASE_URL=https://billing.example.com
   ```

   What each one is for: [What breaks when a setting is missing](#what-breaks-when-a-setting-is-missing).

3. Restart Hardcount. With Docker Compose, run `docker compose up -d`.

   **You see:** a start-up log line `SMTP configured` with your host. A missing setting logs a warning instead; see [What breaks when a setting is missing](#what-breaks-when-a-setting-is-missing).

4. In the dashboard, open **Settings → Email**.

   **You see:** the badge reads **Ready**, and each setting under "Email links" reads **Set**.

5. Click **Send test email**.

   **You see:** "Sent to" and your address. The email arrives within a few minutes. If it does not, check spam and the server log.

## Keep email out of spam

Before you go live, set up your sending domain at your provider, so emails are trusted. Hardcount cannot do this for you, because the domain's DNS is yours.

- **SPF**: a DNS record that lists the servers allowed to send for your domain.
- **DKIM**: a signature on each email. Most providers turn it on when you add their DNS records.
- **DMARC**: a policy for email that fails the two checks above. Start with `p=none`, which only reports, then move to `p=quarantine` once SPF and DKIM pass.

Each provider has step-by-step DNS instructions. You do this once per sending domain.

Use a `SMTP_FROM` address on that domain. Every email Hardcount sends carries a `Date` and a `Message-ID` header, and the Message-ID ends with the `SMTP_FROM` domain.

## Reset a password without email

If someone forgot their password and no reset email can reach them, make the link yourself. `DASHBOARD_BASE_URL` must be set, and the database must be running. On one VM, set it in `.env`. A new quick start has it already; one from v0.15.0 or earlier [needs the upgrade and one line](../upgrades.md#upgrade-a-quick-start). Hardcount itself and email are not needed.

On one VM, in the folder with your Compose files:

```bash
docker compose run --rm hardcount-api password-link maya@example.com
```

Elsewhere, run `hardcount password-link maya@example.com` with the same settings as the server.

**You see:** a link to the **Reset password** page. It works once, for 1 hour. Whoever opens it can set the password, so send it only to that person.

Setting the password signs them out everywhere, and their other reset links stop working. Each link you make adds an entry to the audit log. To see it, switch the dashboard to test mode.

## Add a person to the team

A person is added on the server, and needs no email from Hardcount. The settings are the same as for [a password link](#reset-a-password-without-email).

On one VM, in the folder with your Compose files:

```bash
docker compose run --rm hardcount-api password-link --add sam@example.com
```

Elsewhere, run `hardcount password-link --add sam@example.com` with the same settings as the server.

**You see:** "Added sam@example.com to the workspace", then a link. Send it to them. It works once, for 1 hour: they choose a password, then sign in. If it runs out, make a new one with `password-link sam@example.com`. The audit log has an entry for each step, in test mode.

- Every member has full access. **Settings → Team** lists them and removes one.
- Someone who is a member already is not changed, and their password still works. You only get the link.
- Someone you removed can be added back. Their old password does not work again: they choose a new one with the link.
- An email can belong to one workspace. A member of another workspace on the server is refused.
- If the server has several workspaces, the command lists them. Choose one with `--workspace ID` before the email.

## What breaks when a setting is missing

Hardcount starts without any of these. It logs one warning at start-up for each one that is missing, starting with the setting's name (`SMTP NOT CONFIGURED` for `SMTP_HOST`, `… NOT SET` for the others).

| Setting | What Hardcount uses it for | Without it |
|---|---|---|
| `SMTP_HOST` | Your provider's SMTP server | No email is sent. Receipts, payment-failed notices and, with `DASHBOARD_BASE_URL` set, password resets are still queued, and each is marked failed at its first try. Set it on every replica: an email marked failed stays failed. Actions that send email right away (send an invoice or a credit note, send a setup link) refuse with 409 `email_not_configured`. |
| `HOSTED_INVOICE_BASE_URL` | The "View & pay invoice" and "View receipt" buttons. Hardcount adds `/invoice/<token>`. Stripe also sends a customer who paid on that page back there, and one who saved a card from a setup link to `/payment-method-added`. It is also the address of a customer's credit page, `/credit/<token>`. | Invoice, receipt and payment-failed emails have no link in their button, and the hosted invoice page shows no **Pay** button. The credit page's address is a path, and it sells no credit. Setup links are refused with 409 `return_address_not_set`; a `setup-session` call that sends its own `return_url` still works. |
| `DASHBOARD_BASE_URL` | Password-reset links | Password-reset emails are not sent, and [`hardcount password-link`](#reset-a-password-without-email) makes no link. Hardcount never builds these links from the address in a request. |

## Settings for each provider

Each example assumes you have already set up the sending domain at the provider.

### SendGrid

```bash
SMTP_HOST=smtp.sendgrid.net
SMTP_PORT=587
SMTP_USERNAME=apikey
SMTP_PASSWORD=SG.xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx
SMTP_FROM=billing@yourdomain.com
SMTP_TLS=starttls
```

`SMTP_USERNAME` is the word `apikey`; the password is your API key. [SendGrid SMTP docs](https://docs.sendgrid.com/for-developers/sending-email/integrating-with-the-smtp-api)

### Postmark

```bash
SMTP_HOST=smtp.postmarkapp.com
SMTP_PORT=587
SMTP_USERNAME=YOUR-SERVER-API-TOKEN
SMTP_PASSWORD=YOUR-SERVER-API-TOKEN
SMTP_FROM=billing@yourdomain.com
SMTP_TLS=starttls
```

The user name and the password are both the same Server API Token. Postmark is for transactional email only, so send billing email through it, not marketing. `SMTP_FROM` must be a verified Sender Signature or on a verified domain: Postmark accepts email from an unverified address and then drops it, so Hardcount shows it as sent while nothing arrives. [Postmark SMTP docs](https://postmarkapp.com/developer/user-guide/send-email-with-smtp)

### AWS SES, port 587

```bash
SMTP_HOST=email-smtp.us-east-1.amazonaws.com   # use your region
SMTP_PORT=587
SMTP_USERNAME=YOUR-SMTP-USERNAME-FROM-IAM
SMTP_PASSWORD=YOUR-SMTP-PASSWORD-FROM-IAM
SMTP_FROM=billing@yourdomain.com
SMTP_TLS=starttls
```

The user name and password are not your AWS credentials. Create SMTP credentials in the SES console (IAM → Create SMTP credentials). Verify your sending domain in SES first. A new SES account starts in sandbox mode, where it sends only to verified addresses. [SES SMTP docs](https://docs.aws.amazon.com/ses/latest/dg/send-email-smtp.html)

### AWS SES, port 465

```bash
SMTP_HOST=email-smtp.us-east-1.amazonaws.com
SMTP_PORT=465
SMTP_USERNAME=YOUR-SMTP-USERNAME-FROM-IAM
SMTP_PASSWORD=YOUR-SMTP-PASSWORD-FROM-IAM
SMTP_FROM=billing@yourdomain.com
SMTP_TLS=implicit
```

Use this when your firewall blocks port 587. Only the connection differs.

### Mailgun

```bash
SMTP_HOST=smtp.mailgun.org
SMTP_PORT=587
SMTP_USERNAME=postmaster@yourdomain.mailgun.org
SMTP_PASSWORD=YOUR-MAILGUN-SMTP-PASSWORD
SMTP_FROM=billing@yourdomain.com
SMTP_TLS=starttls
```

`SMTP_USERNAME` is the SMTP user from the Mailgun dashboard (domain → SMTP credentials), not your account email. [Mailgun SMTP docs](https://documentation.mailgun.com/docs/mailgun/user-manual/sending-messages/send-smtp)

### Resend

```bash
SMTP_HOST=smtp.resend.com
SMTP_PORT=587
SMTP_USERNAME=resend
SMTP_PASSWORD=re_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx
SMTP_FROM=billing@yourdomain.com
SMTP_TLS=starttls
```

`SMTP_USERNAME` is the word `resend`. [Resend SMTP docs](https://resend.com/docs/send-with-smtp)

### Mailtrap (test inbox, not for production)

Mailtrap catches every email in its own inbox, so nothing reaches a real person. Use it on a staging server.

```bash
SMTP_HOST=sandbox.smtp.mailtrap.io
SMTP_PORT=2525
SMTP_USERNAME=YOUR-MAILTRAP-USERNAME
SMTP_PASSWORD=YOUR-MAILTRAP-PASSWORD
SMTP_FROM=billing@example.com
SMTP_TLS=starttls
```

[Mailtrap getting started](https://help.mailtrap.io/article/12-getting-started-guide)

### Mailpit (local development)

Mailpit is a local email catcher with a web inbox. It comes with the source code: the repository's root `docker-compose.yml` runs it next to Postgres. The steps below are for Hardcount run from source on the same computer (`go run ./cmd/hardcount` or `make dev`).

1. Start it, from the repository's root folder.

   ```bash
   docker compose up -d mailpit
   ```

2. Point Hardcount at it. Set the link settings too, or the links in the emails are empty.

   ```bash
   SMTP_HOST=localhost
   SMTP_PORT=1025
   SMTP_USERNAME=
   SMTP_PASSWORD=
   SMTP_FROM=billing@local.test
   SMTP_TLS=none
   HOSTED_INVOICE_BASE_URL=http://localhost:5173
   DASHBOARD_BASE_URL=http://localhost:5173
   ```

3. Send an email from Hardcount.

   **You see:** it in the inbox at <http://localhost:8025>. Nothing leaves your machine.

Hardcount in a container, such as the quick start or the Compose stack, cannot use these settings as they are:

- **`localhost` is the container itself**, not your computer, so `SMTP_HOST=localhost` reaches no Mailpit. With Docker Desktop (macOS, Windows), `SMTP_HOST=host.docker.internal` reaches the Mailpit on your computer. With Docker Engine on Linux, a container cannot reach this Mailpit: it listens only on your computer's 127.0.0.1. Use a test inbox such as Mailtrap instead.
- **`SMTP_TLS=none` works only outside production.** The quick start runs with `APP_ENV=local`. The Compose stack runs with `APP_ENV=production` unless you set it, and then Hardcount refuses to send in plain text.

## Common mistakes

| Mistake | What you see | Fix |
|---|---|---|
| Sending domain not set up | Emails land in spam | Set up SPF and DKIM at your provider |
| Wrong user name | `535 authentication failed` | The user name differs per provider (see above) |
| `SMTP_FROM` not verified at the provider | `550 not authorized` | Verify the sending domain, or use a verified address |
| Provider still in sandbox mode | `554 recipient not verified` | Move the account out of sandbox mode (SES), or verify the recipient |
| Firewall blocks port 587 | Connection timeout | Use port 465 and `SMTP_TLS=implicit` |
| Provider limits your sending rate | `421 throttled` | Raise the limit in your provider's dashboard |

## Check a real invoice email

Send one invoice email and follow it.

1. Set three shell variables:
   - `API`: your Hardcount address, such as `https://billing.example.com`.
   - `KEY`: a secret API key (`hc_secret_…`) in the same mode, test or live, as the invoice. See [API keys](../api-keys.md).
   - `INV_ID`: the ID of a finalized invoice.
2. Send it.

   ```bash
   curl -X POST -H "Authorization: Bearer $KEY" \
     -H "Content-Type: application/json" \
     -d '{"email":"you@yourdomain.com","additional_emails":[]}' \
     "$API/v1/invoices/$INV_ID/send"
   ```

   `"additional_emails": []` keeps the customer's CC addresses off this
   test. Without it, they get a copy too.

   **You see:** a 2xx answer, and soon after, the email in your inbox.

3. Open the customer's page in the dashboard and find **Sent emails**.

   **You see:** the email marked **Sent** (`dispatched` in the API), which means your provider accepted it.

If the email stays **Queued** (`pending`), Hardcount is retrying it. The server log shows the provider's error; fix the cause it names. Hardcount retries for about 52 hours, then marks the email **Failed**.

If the email is **Failed** (`failed`) at once with `email: recipient is not a single valid email address`, the customer's email or a CC entry is not one bare address, such as `Bob <bob@example.com>`. Hardcount checks every address when it is entered, so only an address written another way, such as by hand in SQL, can have this form. Hardcount does not retry this email. Change the address to the bare form (`bob@example.com`) and send again.

## Bounces and spam complaints

A bounce is an email that could not be delivered. Hardcount does not keep track of bounces or spam complaints: it emails a customer's address whatever happened to earlier emails. Most providers keep a suppression list (a do-not-send list) of addresses that bounced or marked email as spam, and stop sending to them. Check in your provider's dashboard that it is on.

When the SMTP server rejects the recipient address while Hardcount is still connected, Hardcount gives the email up at once and marks it `failed`. A rejection is the server's answer to the recipient address: a 550, 551, 552 or 553 reply, or any 5xx reply whose status starts with 5.1 or 5.2. Fix the customer's address and send again.

Hardcount retries these instead, for about 52 hours:

- an authentication error (535),
- a policy rejection (a 5.7.x status such as `550 5.7.1 relaying denied`),
- a 4xx reply,
- a network error such as a timeout,
- a refusal of the sender or of the message, whatever its code, such as SendGrid's `550 The from address does not match a verified Sender Identity`.

**Next:** [Connect Stripe](../production-one-vm.md#6-connect-stripe).

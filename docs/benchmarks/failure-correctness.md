# What a crash does to your bills

Hardcount bills all your customers in one run. This page answers one question: if a server dies in the middle of that run, is anyone billed twice, or not at all?

**Short answer: no.** In our tests, each customer got one bill for each month, whatever we did to the server.

## What we did

On 27 December 2026 we ran two Hardcount servers (two copies of the program on one laptop) with one database. We gave them 300 customers, 90 of them with an email address, and recorded usage for each one. Then we made all 300 bills due at the same moment.

Only one server bills at a time, and the other waits. After about 40 bills we stopped the one that was billing. We did this four times, in three ways:

| Round | What we did to the server that was billing | The other one took over after |
|---|---|---|
| 1 | Froze it for 25 seconds, then let it go on | 9 seconds |
| 2 | Cut it off at once, as a crash does | 8 seconds |
| 3 | Stopped it the normal way, as an upgrade does | 2 seconds |
| 4 | Cut it off at once again | 11 seconds |

The takeover takes up to about 11 seconds because the waiting server first makes sure that the other one has been silent for 10.

We also froze a server while it was sending emails and webhooks. A webhook is a message Hardcount sends to your own program, for example when an invoice is made.

## What happened

- **Bills:** 1,200 bills for 1,200 billing periods. No customer was billed twice, and none was missed. The usage on the bills was exactly the usage we sent.
- **Emails:** 360 emails, and none was sent twice.
- **Webhooks:** 21 arrived twice, out of about 1,500. Each pair had the same event ID. We had frozen the server while it was sending them, so it never saw your program's answer. When it cannot tell whether a webhook arrived, Hardcount sends it again.

Afterwards we ran `hardcount doctor`, the command that checks the books for mistakes. It found none.

## Why it matters to you

- **A crash needs no repair of your bills.** Start the server again and it bills whoever is left. With two servers, the second one goes on by itself.
- **Your webhook receiver must accept the same event twice.** After you handle an event, save its ID, and skip an ID you have already saved ([how](../webhooks.md#three-rules-for-your-receiver)).

## What we did not test

- **A crash of the database.** Only Hardcount's own servers were stopped. Your backups cover the database.
- **Servers on separate machines.** Both ran on one laptop, with Postgres 16 in Docker.
- **Card payments.** Stripe was not connected. What happens when a payment is interrupted is in [Payments](../payments.md).
- **A server that dies while it sends an email.** We only froze one. If a server dies after the mail server took an email and before Hardcount saved that, the customer can get it twice.
- **A large number of customers.** This was a test of correct bills, not of speed. For speed, see [How fast Hardcount takes usage](sustained-throughput.md).

The first three rounds ran on the code of 27 December. The fourth ran after a fix, made the same day, to how many emails and webhooks a server takes at a time. We ran these rounds by hand, so there is no script for them in the repository.

## Earlier tests

- **15 August 2026:** we cut the billing server off at five different points while it billed 40 customers, and ran four copies of the billing code at once. Each run ended with 40 bills. To check that the test can see double billing, we then took away the database rule that refuses a second bill for the same period. The four copies made 103 bills instead of 40.
- **30 August 2026:** another copy took over about 9.5 seconds after a kill, and 9 seconds after its network was cut.

You can run these again, except the one with 103 bills: Hardcount now has a second guard against it. The tables, conditions and commands are in [the record of the August runs](../dev/records/failure-correctness-2026-08.md).

# How fast Hardcount takes usage

Your gateway or app sends Hardcount a usage event each time a customer uses something, such as 1,200 tokens on one model. This page answers one question: how many events can Hardcount save each second, for a long stretch, without slowing down?

**Short answer: 12,000 a second on a large database server,** measured in August 2026 (4 of 5 runs passed). Hardcount's code has changed since then and we have not measured it again, so take these figures as a guide.

## What we did

On 16 and 17 August 2026 we rented servers from Amazon (AWS) in one data center: one for Hardcount, one for the Postgres database, and one to send the events. All events belonged to one account with 200 customers.

The sender kept to a fixed speed, even if Hardcount fell behind. Each run took 10 minutes, and we repeated it five times. A run passed only if every event we sent was in the database afterwards, once, and the answers did not get slower during the run.

An app can put several events in one request, which is faster than sending them one by one.

## What happened

| Memory of the database server | Events each second | Events in one request | 99 of 100 requests finished within | Runs passed |
|---|---|---|---|---|
| 32 GB | 1,000 | 10 | 0.009 seconds | 5 of 5 |
| 64 GB | 12,000 | 10 | 0.023 seconds | 4 of 5 |
| 64 GB | 15,000 | 100 | 0.044 seconds | 4 of 5 |

- **The two failed runs.** The database stalled for a minute or two, so about 460 requests in each run could not be sent on time.
- **A second series passed 5 of 5 at both speeds.** Postgres first writes each change to a set of files, and this series gave those files more space ([the setting](../failure-modes/rfm-001-wal-pool-exhaustion.md)). At 12,000, a repeat without that change passed 5 of 5 too.
- **The database was the limit,** after we fixed one slow point in Hardcount that the first runs found. Hardcount's own server was mostly idle.
- **The smaller database slowed down as it filled up.** We also tried 5,000 events a second on it. At about 60 million stored events, the data no longer fit in its memory, and only 1 of 3 runs passed.

## Why it matters to you

- **Compare it with your own number.** 1,000 events a second is about 86 million a day. A small server at €6.49 a month took 12 a second, about 1 million a day, in [another test](../scale.md#what-one-small-server-handles).
- **Send events in groups if you have many.** One request can hold up to 1,000.
- **If you need more, start with the database's memory,** then its disk. [What to do, in order](../scale.md#if-you-need-more).

## What we did not test

- **Sudden peaks.** The events came at an even speed.
- **Longer than 10 minutes at a time.**
- **More than one account at once.**
- **Events sent twice,** as an app does when it tries again.
- **Hardcount behind a web server,** which is how our Docker setup runs it.
- **Today's code.** The runs have not been repeated since August 2026.

The exact machines, all the results, the method and the commands to run it yourself are in [the record of the August runs](../dev/records/sustained-throughput-2026-08.md). More about size and cost: [How much traffic Hardcount handles](../scale.md).

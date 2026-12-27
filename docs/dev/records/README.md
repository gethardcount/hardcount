# Records

These are dated working records: audits, reviews and plans. Each one
describes the state on its date and is kept as written. They are here for
history. You do not need them to use, run or change Hardcount.

For the current truth, read the code and the docs in
[docs/README.md](../../README.md).

| Record | Date | What it is |
|---|---|---|
| [Full-product audit](audit-2026-07-02-full-product.md) | 2026-07-02 | A review of the whole product that recorded 117 findings. |
| [Audit remediation plan](audit-2026-07-02-remediation-plan.md) | 2026-07-02 | The plan that fixed every high and medium finding from that audit. |
| [HA readiness](ha-readiness-2026-07-06.md) | 2026-07-06, amended later | What was checked before running two or more copies of Hardcount. Today's guide is [High availability](../../ops/high-availability.md). |
| [Design review](design-review-2026-07-10.md) | 2026-07-10 | A review of which parts of the design to keep and which to change. |
| [Money-path census](money-path-census-2026-07.md) | 2026-07 | Which money-path failure classes the code still had at the time. |
| [Product stability plan](product-stability-plan.md) | 2026-07 to 2026-08 | The maintainer's plan for keeping the number of live bugs low. |
| [Agent prompting standards](agent-prompting-standards.md) | Undated | How the maintainer writes prompts for the AI agents that work on this repo. |
| [Restore drill: first run](restore-drill-first-run-2026-08-11.md) | 2026-08-11 | The first backup-and-restore drill, which found four defects in the scripts. |
| [Sustained throughput: results and method](sustained-throughput-2026-08.md) | 2026-08-16 to 2026-08-19 | The full tables, method and commands behind [How fast Hardcount takes usage](../../benchmarks/sustained-throughput.md). |
| [Sustained throughput: the run journal](sustained-throughput-runs-2026-08.md) | 2026-08-16 to 2026-08-19 | Every run behind [those results](sustained-throughput-2026-08.md), superseded figures and the mechanisms. |
| [Correctness under failure: the August runs](failure-correctness-2026-08.md) | 2026-08-15 and 2026-08-30 | Billing killed at five points, four copies at once, and the time to replace a dead server. |
| [Correctness under failure: the retired advisory lock](failure-correctness-advisory-lock-2026-08.md) | 2026-08 | How long the session advisory lock that ADR-114 replaced took to release. |

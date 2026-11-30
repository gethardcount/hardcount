# Base fees missed at a scheduled plan change

This page finds the period invoices that an older Hardcount under-billed, and
says how to bill what they missed. Back to the [runbook index](index.md).

A scheduled plan change is a plan change set to take effect at the end of the
current billing period. Before the fix, the period invoice built when one took
effect could miss base fees. It happened when the subscription has more than
one item and bills its base fees in advance. That invoice opens the period
that starts at the change. It billed the base fee of each item whose plan
changed, and the usage of every item, but not the base fee of any other item.

## Symptom

- A customer was billed less than usual for one period: the period that
  started when a plan change on one of their items took effect.
- That invoice has a base fee line only for the items whose plan changed.
  The invoice for the next period bills every item again.

## Why

At the end of a period, the billing run first applies the plan changes due
then, and then builds the period's invoice. The older code built the invoice
from the changed items only, so each other item's base fee was left out.
Base fees billed at the end of the period (in arrears) and usage were billed
in full. Hardcount 0.9.2 and earlier have this bug
([#1620](https://github.com/gethardcount/hardcount/issues/1620)).

## Check

The check reads each subscription's items, which the release after v0.11.0
removes: a subscription then holds one plan (migration 00260). Run it on
v0.11.0, before you upgrade. The query, how to confirm each fee and how to
bill it are on
[this page as of v0.11.0](https://github.com/gethardcount/hardcount/blob/v0.11.0/docs/ops/runbook/plan-change-missed-base-fees.md#check).
After the upgrade the query cannot run, and nothing else finds these
invoices.

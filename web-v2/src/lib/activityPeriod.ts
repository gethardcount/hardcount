import { formatCivilPeriod } from './dates'

// The customer Activity card's header line for the window it shows.
//
// The server answers with a half-open window [from, to). On the Cycle preset
// (source "current_billing_cycle") that window is the subscription's current
// billing period, and `to` is the exclusive boundary where the next period
// starts. Printed raw it read "Oct 1, 2026 → Nov 1, 2026" right under the
// Upcoming card's "Oct 1, 2026 – Oct 31, 2026" for the same period. A cycle is
// therefore shown as its inclusive civil period, the same string the server
// authors as current_billing_period_display (formatCivilPeriod mirrors it).
//
// An explicit window (7d, 30d, 90d) is not a billing period: this returns
// null and the caller shows its plain from → to dates.
//
// `timezone` undefined → the tenant (org) timezone, the subscription's anchor.
export function activityCyclePeriodLabel(
  period: { from: string; to: string; source: string },
  timezone: string | undefined,
): string | null {
  if (period.source !== 'current_billing_cycle') return null
  return formatCivilPeriod(period.from, period.to, timezone) || null
}

// The line under a usage figure says what the figure counts (ADR-130 §10):
//   - a window the operator chose (source "explicit": the Activity card's
//     7d, 30d and 90d, and every Margin card window, Current period
//     included) counts every plan of the customer in it, one that ended
//     included, each at the prices of its latest period, not at the prices
//     each past period had;
//   - the Activity card's Cycle (no window) is the current plan's period as
//     its invoices bill it, so a plan that ended this period is not in it.
export const USAGE_ESTIMATE_NOTE = "Estimate of each plan's usage in this window, including a plan that ended in it, at its latest period's prices. Past invoices may differ."
// The Margin card's last invoiced period: the usage is priced again, so it
// can differ from the invoice.
export const INVOICED_PERIOD_NOTE = "Usage is an estimate at each plan's current prices. The period's invoice has what was billed."
export const USAGE_CYCLE_NOTE = 'What the current plan bills for this period so far.'

// activityTotalLabel heads the Activity card's total. The Cycle total is this
// period's usage, which no invoice has billed yet, so it is never called
// billed; a chosen window (7d, 30d, 90d) is an estimate over every plan in it.
export function activityTotalLabel(period: { source: string }): string {
  return period.source === 'current_billing_cycle' ? 'Usage this period' : 'Usage in this window'
}

export function usageNote(period: { source: string }): string {
  return period.source === 'explicit' ? USAGE_ESTIMATE_NOTE : USAGE_CYCLE_NOTE
}

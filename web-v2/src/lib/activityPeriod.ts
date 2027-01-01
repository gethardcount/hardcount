import { formatCivilPeriod } from './dates'

// activityCyclePeriodLabel returns the dates of the billing period for the
// Activity card, such as "Oct 1, 2026 – Oct 31, 2026". The server's period ends
// where the next one starts, so show the day before, as the Upcoming card
// beside it does. It returns null for a chosen time (7d, 30d, 90d), which is
// not a billing period.
//
// Without a timezone it uses the account's.
export function activityCyclePeriodLabel(
  period: { from: string; to: string; source: string },
  timezone: string | undefined,
): string | null {
  if (period.source !== 'current_billing_cycle') return null
  return formatCivilPeriod(period.from, period.to, timezone) || null
}

// Says what the number above it counts (ADR-130). For a time that the operator
// chose, and always in the Margin card, it is the usage of every plan in it,
// also of one that has ended, at the prices of that plan's newest period. For
// Cycle in the Activity card it is what the current plan will bill, so a plan
// that ended in this period is not in it.
export const USAGE_ESTIMATE_NOTE = "Estimate of each plan's usage in this window, including a plan that ended in it, at its latest period's prices. Past invoices may differ."
// For the last invoiced period in the Margin card. The usage is priced again,
// so it can differ from the invoice.
export const INVOICED_PERIOD_NOTE = "Usage is an estimate at each plan's current prices. The period's invoice has what was billed."
export const USAGE_CYCLE_NOTE = 'What the current plan bills for this period so far.'

// activityTotalLabel is the label of the total. For the current period do not
// say "billed", because there is no invoice for it yet. For a chosen time it is
// an estimate.
export function activityTotalLabel(period: { source: string }): string {
  return period.source === 'current_billing_cycle' ? 'Usage this period' : 'Usage in this window'
}

export function usageNote(period: { source: string }): string {
  return period.source === 'explicit' ? USAGE_ESTIMATE_NOTE : USAGE_CYCLE_NOTE
}

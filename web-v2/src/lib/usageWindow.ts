import { endOfDayInTZ, formatYMDInTZ, startOfDayInTZ } from './dates'
import { rollingWindow, type EffectiveNow } from './effectiveNow'

// The time that the Activity and Margin cards on the customer's page show
// (ADR-121). They start with the billing period of the active subscription, as
// GET /v1/customers/{id}/usage does without dates. The last 30 days would never
// fit a billing period, so the totals would differ from the invoice on the same
// page. They can still be chosen. The cards always show the dates.

// The fields of an invoice that are needed here.
export interface InvoicePeriodRow {
  status: string
  subscription_id?: string
  billing_period_start?: string
  billing_period_end?: string
}

// lastInvoicedPeriod returns the period of the invoice whose period ends last,
// or null. The end is the start of the next one. It leaves out drafts, voided
// invoices, and invoices without a subscription, which have no period.
export function lastInvoicedPeriod(invoices: InvoicePeriodRow[]): { from: string; to: string } | null {
  let best: { from: string; to: string; endMs: number; startMs: number } | null = null
  for (const inv of invoices) {
    if (inv.status === 'draft' || inv.status === 'voided') continue
    if (!inv.subscription_id || !inv.billing_period_start || !inv.billing_period_end) continue
    const startMs = new Date(inv.billing_period_start).getTime()
    const endMs = new Date(inv.billing_period_end).getTime()
    if (Number.isNaN(startMs) || Number.isNaN(endMs) || endMs <= startMs) continue
    if (!best || endMs > best.endMs || (endMs === best.endMs && startMs > best.startMs)) {
      best = { from: inv.billing_period_start, to: inv.billing_period_end, endMs, startMs }
    }
  }
  return best ? { from: best.from, to: best.to } : null
}

// isOutsideWindow says whether a time is outside. from is still inside and to
// is not, as in every request for usage.
export function isOutsideWindow(iso: string, from: string, to: string): boolean {
  const t = new Date(iso).getTime()
  return t < new Date(from).getTime() || t >= new Date(to).getTime()
}

// rangeIncluding returns the days from the latest usage to today, in the
// account's zone, for the button that shows that usage. Usage can have a time
// in the future. Then the end is that day.
export function rangeIncluding(latestISO: string, nowMs: number, timezone?: string): { from: string; to: string } {
  const from = formatYMDInTZ(latestISO, timezone)
  const today = formatYMDInTZ(new Date(nowMs).toISOString(), timezone)
  return { from, to: today < from ? from : today }
}

// What is needed of the margin to see whether there was usage.
export interface MarginTotals {
  revenue_cents: number
  // With two or more, revenue_cents is 0 although there is usage.
  revenue_currencies: string[]
  // Cents, as text.
  cost_cents: string
  unresolved_events: number
  by_model: unknown[]
}

// For a time without usage. It does not speak about costs, because whether
// there are any cost rates is not known here.
export const MARGIN_EMPTY_NOTE = 'No usage in this window yet.'

// marginWindowIsEmpty is true if there is no revenue, no cost, no event without
// a cost, and no model.
export function marginWindowIsEmpty(rep: MarginTotals): boolean {
  return rep.revenue_cents === 0 && rep.revenue_currencies.length === 0 && Number(rep.cost_cents) === 0 && rep.unresolved_events === 0 && rep.by_model.length === 0
}

// usageWindowIsEmpty is true if there was no usage at all. It reads the days,
// because they also count usage without a price.
export function usageWindowIsEmpty(buckets: { per_meter: Record<string, string | number> }[]): boolean {
  return buckets.every(b => Object.values(b.per_meter).every(q => Number(q) === 0))
}

// The choices of the Margin card. 'cycle' and 'last_invoiced' are billing
// periods.
export type MarginPreset = 'cycle' | 'last_invoiced' | '7d' | '30d' | '90d' | 'custom'

export const MARGIN_PRESETS: { key: MarginPreset; label: string; days: number }[] = [
  { key: 'cycle', label: 'Current period', days: 0 },
  { key: 'last_invoiced', label: 'Last invoiced period', days: 0 },
  { key: '7d', label: 'Last 7 days', days: 7 },
  { key: '30d', label: 'Last 30 days', days: 30 },
  { key: '90d', label: 'Last 90 days', days: 90 },
  { key: 'custom', label: 'Custom', days: 0 },
]

// What the Margin card can load:
//
// - ready: the time from from to to. period is true for a billing period, and
//   the card then shows its last day and not its end.
// - waiting: the period or the current time is still loading.
// - pick-dates: one of the two dates is missing.
// - no-cycle: the customer has no billing period now.
// - no-invoice: the customer has no invoice for a subscription yet.
export type MarginWindow =
  | { kind: 'ready'; from: string; to: string; period: boolean }
  | { kind: 'waiting' | 'pick-dates' | 'no-cycle' | 'no-invoice' }

// marginWindowFor returns that for a choice. cycle and lastInvoiced are
// undefined while they load, and null if there is none. now is undefined while
// it is not known.
export function marginWindowFor(
  preset: MarginPreset,
  inputs: {
    cycle: { from: string; to: string } | null | undefined
    lastInvoiced: { from: string; to: string } | null | undefined
    now: EffectiveNow | undefined
    customFrom: string
    customTo: string
    // The account's zone, for the dates that an operator picks.
    timezone: string
  },
): MarginWindow {
  switch (preset) {
    case 'cycle':
      if (inputs.cycle === undefined) return { kind: 'waiting' }
      if (inputs.cycle === null) return { kind: 'no-cycle' }
      return { kind: 'ready', from: inputs.cycle.from, to: inputs.cycle.to, period: true }
    case 'last_invoiced':
      if (inputs.lastInvoiced === undefined) return { kind: 'waiting' }
      if (inputs.lastInvoiced === null) return { kind: 'no-invoice' }
      return { kind: 'ready', from: inputs.lastInvoiced.from, to: inputs.lastInvoiced.to, period: true }
    case 'custom':
      if (!inputs.customFrom || !inputs.customTo) return { kind: 'pick-dates' }
      return {
        kind: 'ready',
        from: startOfDayInTZ(inputs.customFrom, inputs.timezone),
        to: endOfDayInTZ(inputs.customTo, inputs.timezone),
        period: false,
      }
    default: {
      if (inputs.now === undefined) return { kind: 'waiting' }
      const days = MARGIN_PRESETS.find(p => p.key === preset)?.days ?? 30
      return { kind: 'ready', ...rollingWindow(days, inputs.now), period: false }
    }
  }
}

// What the cards start with.
export const DEFAULT_MARGIN_PRESET: MarginPreset = 'cycle'
export const DEFAULT_ACTIVITY_PRESET = 'cycle' as const

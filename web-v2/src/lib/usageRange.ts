// The time that the Usage Events page shows. It starts with the last 30 days,
// because the totals count every event in that time, and for all events ever
// that is slow. All time can still be chosen.
//
// 'custom' is a choice of its own. With two date boxes beside an active choice,
// nobody would know which of them counts.

import { civilDateAgo, endOfDayInTZ, startOfDayInTZ } from './dates'

export type RangeKey = '7d' | '30d' | '90d' | '12m' | 'all' | 'custom'

export const RANGES: Record<RangeKey, { label: string; amount: number; unit: 'day' | 'month' }> = {
  '7d': { label: 'Last 7 days', amount: 7, unit: 'day' },
  '30d': { label: 'Last 30 days', amount: 30, unit: 'day' },
  '90d': { label: 'Last 90 days', amount: 90, unit: 'day' },
  '12m': { label: 'Last 12 months', amount: 12, unit: 'month' },
  all: { label: 'All time', amount: 0, unit: 'day' },
  custom: { label: 'Custom range', amount: 0, unit: 'day' },
}

export const RANGE_KEYS = Object.keys(RANGES) as RangeKey[]
export const DEFAULT_RANGE: RangeKey = '30d'

// parseRange reads the choice from the address. An unknown one becomes the
// default and never 'all', which is slow.
export function parseRange(raw: string | null | undefined): RangeKey {
  return raw && (RANGE_KEYS as string[]).includes(raw) ? (raw as RangeKey) : DEFAULT_RANGE
}

export interface Window {
  from: string // yyyy-mm-dd, or '' for no start
  to: string // yyyy-mm-dd, or '' for up to now
}

// resolveWindow returns the days for a choice. All but 'custom' leave the end
// open, so new events are shown too. civilAgo is passed in, so that a test can
// use fixed days.
export function resolveWindow(
  range: RangeKey,
  custom: Window,
  civilAgo: (amount: number, unit: 'day' | 'month') => string,
): Window {
  if (range === 'custom') return { from: custom.from, to: custom.to }
  if (range === 'all') return { from: '', to: '' }
  const { amount, unit } = RANGES[range]
  return { from: civilAgo(amount, unit), to: '' }
}

// windowQueryBounds turns these days into times in UTC for the server, or ''
// without a limit. They are days in timezone. It must be passed, so that the
// page works them out again when the account's zone changes.
export function windowQueryBounds(
  range: RangeKey,
  custom: Window,
  timezone: string,
  now?: Date,
): { window: Window; from: string; to: string } {
  const civil = resolveWindow(range, custom, (amount, unit) => civilDateAgo(amount, unit, timezone, now))
  return {
    window: civil,
    from: civil.from ? startOfDayInTZ(civil.from, timezone) : '',
    to: civil.to ? endOfDayInTZ(civil.to, timezone) : '',
  }
}

// rangeCaption says which time the totals cover. Otherwise an operator could
// think that events are missing. For 'custom' it names the dates.
export function rangeCaption(range: RangeKey, window: Window): string {
  if (range === 'all') return 'Totals across all time'
  if (range !== 'custom') return `Totals for the ${RANGES[range].label.replace(/^Last /, 'last ')}`
  if (window.from && window.to) return `Totals for ${window.from} to ${window.to}`
  if (window.from) return `Totals from ${window.from} onwards`
  if (window.to) return `Totals up to ${window.to}`
  return 'Totals across all time'
}

// usageEmptyKind says why the list is empty: "none-yet" if there never was an
// event, and "no-match" if the time or the filters hide them. anyEver says
// whether there is any event at all, and is null while that is not known or
// could not be loaded. The answer is then "no-match", because "No events match"
// is never wrong for an empty list.
export function usageEmptyKind(
  range: RangeKey,
  filters: { customer?: string; meter?: string; dim?: string },
  anyEver: boolean | null,
): 'none-yet' | 'no-match' {
  const filtered = !!(filters.customer || filters.meter || filters.dim)
  if (filtered) return 'no-match'
  // Without any limit, an empty list means that there are none.
  if (range === 'all') return 'none-yet'
  return anyEver === false ? 'none-yet' : 'no-match'
}

// needsAnyEventCheck says whether to ask if there is any event at all. That is
// only useful with a time and no other filter. With a filter it is "no-match"
// anyway.
export function needsAnyEventCheck(
  range: RangeKey,
  filters: { customer?: string; meter?: string; dim?: string },
): boolean {
  return range !== 'all' && !(filters.customer || filters.meter || filters.dim)
}

// usageExportWindow returns the days for the CSV file (GET
// /v1/exports/usage-events.csv). The server allows at most 366 days in one
// file. For a longer time, or one without a start, take the last 365. That is
// one day less than allowed, so that a change to summer time cannot make it too
// long. clamped is true if the file starts later than the page does, and the
// page then says so.
export const EXPORT_MAX_DAYS = 365

export function usageExportWindow(window: Window, today: string): { from: string; to: string; clamped: boolean } {
  const to = window.to || today
  const earliest = civilAddDays(to, -(EXPORT_MAX_DAYS - 1))
  if (!window.from || window.from < earliest) return { from: earliest, to, clamped: true }
  return { from: window.from, to, clamped: false }
}

function civilAddDays(date: string, n: number): string {
  const [y, m, d] = date.split('-').map(Number)
  return new Date(Date.UTC(y, m - 1, d + n)).toISOString().slice(0, 10)
}

// parseDimensionFilter checks the text of the label filter before it is used:
// pairs such as "key=value", with commas between them. The server would refuse
// half of a pair, and the page would show an error while the operator is still
// typing.
export function parseDimensionFilter(raw: string): { ok: true; value: string } | { ok: false; error: string } {
  const trimmed = raw.trim()
  if (trimmed === '') return { ok: true, value: '' }
  const parts = trimmed.split(',').map(p => p.trim()).filter(Boolean)
  for (const part of parts) {
    const eq = part.indexOf('=')
    if (eq <= 0 || part.slice(eq + 1).trim() === '') {
      return { ok: false, error: `"${part}" needs a value: use key=value, for example model=gpt-4o` }
    }
  }
  return { ok: true, value: parts.map(p => p.split('=').map(x => x.trim()).join('=')).join(',') }
}

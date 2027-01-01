import { format } from 'date-fns'
import { formatInTimeZone, fromZonedTime } from 'date-fns-tz'
import { formatDateTime, getTenantTimezone } from '@/lib/api'
import type { EffectiveNow } from './effectiveNow'

// Turns days that an operator picks, in the account's zone, into times in UTC
// for the server (ADR-010).
//
// A function whose result is sent to the server needs the zone as an argument
// (useTenantTimezone). One that only shows something may leave it out, and gets
// the account's zone (tenantTZ). That throws until the settings have loaded. A
// guess could be the wrong zone, and nobody would notice.

function tenantTZ(): string {
  const tz = getTenantTimezone()
  if (!tz) throw new Error('No account time zone yet: the account settings have not loaded. Render under AccountSettingsGate, or pass the zone.')
  return tz
}

// endOfDayInTZ returns the last moment of a day, 23:59:59.999, for the end of a
// date filter and for when a key expires. For credit use startOfNextDayInTZ.
export function endOfDayInTZ(yyyymmdd: string, timezone: string): string {
  return fromZonedTime(`${yyyymmdd} 23:59:59.999`, timezone).toISOString()
}

// startOfNextDayInTZ returns the midnight that ends a day, for credit that is
// valid through it. "Valid through Nov 30" is Dec 1 00:00. The invoice for
// November is issued at that moment, and credit still counts then, so it pays
// that invoice. Credit that ends at 23:59:59.999 would miss it. Work in UTC,
// because the browser's zone could change the day. creditExpiryLabel does the
// reverse.
export function startOfNextDayInTZ(yyyymmdd: string, timezone: string): string {
  const [y, m, d] = yyyymmdd.split('-').map(Number)
  const next = new Date(Date.UTC(y, m - 1, d + 1)).toISOString().slice(0, 10)
  return fromZonedTime(`${next} 00:00:00.000`, timezone).toISOString()
}

// creditExpiryLabel says when credit expires. For midnight in the account's
// zone it names the day before: Dec 1 00:00 is "Valid through Nov 30". For any
// other time, such as one from the API, it says "Expires" with the time,
// because the credit does not last through that day.
export function creditExpiryLabel(expiresAtISO: string, timezone?: string): string {
  const tz = timezone || tenantTZ()
  const at = new Date(expiresAtISO)
  if (formatInTimeZone(at, tz, 'HH:mm:ss.SSS') === '00:00:00.000') {
    return `Valid through ${formatInTimeZone(new Date(at.getTime() - 1), tz, 'MMM d, yyyy')}`
  }
  return `Expires ${formatDateTime(expiresAtISO, tz)}`
}

// startOfDayInTZ returns the first moment of a day, for the start of a date
// filter.
export function startOfDayInTZ(yyyymmdd: string, timezone: string): string {
  return fromZonedTime(`${yyyymmdd} 00:00:00.000`, timezone).toISOString()
}

// civilDateAgo returns the day that is some days or months before today, as
// yyyy-mm-dd. Date filters keep days, like those that an operator picks, and
// turn them into times later.
//
// A month is a calendar month. A day that the month does not have goes into the
// next one: a month before Mar 31 is Mar 3. For a filter that is good enough.
export function civilDateAgo(amount: number, unit: 'day' | 'month', timezone?: string, now: Date = new Date()): string {
  const tz = timezone || tenantTZ()
  const todayStr = formatInTimeZone(now, tz, 'yyyy-MM-dd')
  const [y, m, d] = todayStr.split('-').map(Number)
  const target = unit === 'day' ? new Date(y, m - 1, d - amount) : new Date(y, m - 1 - amount, d)
  return `${target.getFullYear()}-${String(target.getMonth() + 1).padStart(2, '0')}-${String(target.getDate()).padStart(2, '0')}`
}

// addDaysInTZ returns the last moment of the day that is some days from today,
// in the account's zone.
export function addDaysInTZ(days: number, timezone: string): string {
  const todayStr = formatInTimeZone(new Date(), timezone, 'yyyy-MM-dd')
  const [y, m, d] = todayStr.split('-').map(Number)
  const target = new Date(y, m - 1, d + days)
  const targetStr = `${target.getFullYear()}-${String(target.getMonth() + 1).padStart(2, '0')}-${String(target.getDate()).padStart(2, '0')}`
  return endOfDayInTZ(targetStr, timezone)
}

// addCalendarMonthInTZ returns the same time a calendar month later, in the
// zone. A day that the month does not have becomes its last day: from Jan 31 to
// Feb 28. The server ends a billing period in the same way
// (domain.advanceAnchored, ADR-055). Never use the browser's zone, where it
// could be another day.
export function addCalendarMonthInTZ(instant: Date, timezone: string): Date {
  const [y, m, d] = formatInTimeZone(instant, timezone, 'yyyy-MM-dd').split('-').map(Number)
  const wall = formatInTimeZone(instant, timezone, 'HH:mm:ss.SSS')
  // m counts from 1 and Date.UTC from 0, so this is the next month. After
  // December it is January of the next year.
  const next = new Date(Date.UTC(y, m, 1))
  const ny = next.getUTCFullYear()
  const nm = next.getUTCMonth() + 1
  const lastDay = new Date(Date.UTC(ny, nm, 0)).getUTCDate()
  const day = Math.min(d, lastDay)
  const civil = `${ny}-${String(nm).padStart(2, '0')}-${String(day).padStart(2, '0')}`
  return fromZonedTime(`${civil}T${wall}`, timezone)
}

// formatExpiryHintInTZ shows a day and time with the zone, for a text such as
// "Key will expire on ...".
export function formatExpiryHintInTZ(iso: string, timezone?: string): string {
  const tz = timezone || tenantTZ()
  return formatInTimeZone(new Date(iso), tz, "MMMM d, yyyy 'at' h:mm a (zzz)")
}

// formatInvoiceDate shows a date of an invoice in the invoice's own zone, as
// the PDF and the customer's page do (ADR-077). If the account's zone has
// changed, it could be another day there. An old invoice without a zone uses
// the account's. The zone must always be passed, so that it is not forgotten.
export function formatInvoiceDate(iso: string, billingTimezone: string | null | undefined): string {
  const tz = billingTimezone || tenantTZ()
  return formatInTimeZone(new Date(iso), tz, 'MMM d, yyyy')
}

// formatYMD returns a Date as yyyy-MM-dd, for a date picker.
export function formatYMD(d: Date): string {
  return format(d, 'yyyy-MM-dd')
}

// formatYMDInTZ returns the day of a time in the account's zone, as yyyy-MM-dd.
// Use it to compare a row with a day that an operator picked. In UTC it could
// be the day before.
export function formatYMDInTZ(iso: string, timezone?: string): string {
  const tz = timezone || tenantTZ()
  return formatInTimeZone(new Date(iso), tz, 'yyyy-MM-dd')
}

// isBeforeCivilToday says whether a day is before today in the account's zone.
// Today itself is allowed for credit, which then lasts until midnight. Do not
// take today in UTC, where it can already be tomorrow.
export function isBeforeCivilToday(yyyymmdd: string, nowMs: number, timezone: string): boolean {
  return yyyymmdd < formatYMDInTZ(new Date(nowMs).toISOString(), timezone)
}

// calendarDaysUntil counts the days from today to a time, in the account's
// zone: 0 is today, 1 tomorrow and -1 yesterday. Use it where the date is shown
// too. Counting in hours could say "Due in 1d" on the day itself. It returns
// NaN for a time that it cannot read.
export function calendarDaysUntil(iso: string, now: EffectiveNow, timezone?: string): number {
  const t = new Date(iso).getTime()
  if (Number.isNaN(t)) return NaN
  const tz = timezone || tenantTZ()
  return dayNumber(t, tz) - dayNumber(now, tz)
}

// dayNumber counts the days since 1970-01-01, so that two days can be
// subtracted.
function dayNumber(ms: number, tz: string): number {
  const [y, m, d] = formatInTimeZone(new Date(ms), tz, 'yyyy-MM-dd').split('-').map(Number)
  return Date.UTC(y, m - 1, d) / 86_400_000
}

// cycleProgress says how far a billing period is: "Day N of M · P%". It returns
// undefined for a start or end that it cannot read.
//
// The days are those of the account's zone, from the first to the last that the
// period covers (ADR-058). A day with 23 or 25 hours is one day. The percent is
// the part of the time that has passed, so it is 100 only at the end.
export function cycleProgress(
  start: string,
  end: string,
  now: EffectiveNow,
  timezone?: string,
): { day: number; totalDays: number; pct: number } | undefined {
  const startMs = new Date(start).getTime()
  const endMs = new Date(end).getTime()
  if (Number.isNaN(startMs) || Number.isNaN(endMs)) return undefined
  const tz = timezone || tenantTZ()
  const first = dayNumber(startMs, tz)
  const totalDays = dayNumber(lastCovered(startMs, endMs), tz) - first + 1
  const day = Math.max(1, Math.min(totalDays, dayNumber(now, tz) - first + 1))
  const pct = now >= endMs ? 100 : now <= startMs ? 0 : ((now - startMs) / (endMs - startMs)) * 100
  return { day, totalDays, pct }
}

// civilDateFrom returns the day that is some days after nowMs, as yyyy-mm-dd in
// the account's zone. It is for the first day of a date picker.
export function civilDateFrom(nowMs: number, days: number, timezone: string): string {
  const [y, m, d] = formatInTimeZone(new Date(nowMs), timezone, 'yyyy-MM-dd').split('-').map(Number)
  const target = new Date(y, m - 1, d + days)
  return formatYMD(target)
}

// Periods with their last day (ADR-058)
//
// A period is stored with the moment when the next one starts as its end. Show
// the day before: "Jun 1 – Jun 30". Use the server's text where there is one
// (billing_period_display, current_billing_period_display). These functions do
// the same for what has none, such as a line of an invoice.
//
// Pass the zone of the period: billing_timezone for an invoice, and undefined
// for a subscription, which uses the account's.

// lastCovered returns the last moment of a period. Its day is the last one that
// is shown. An end at midnight gives the day before, and an end at 14:00 that
// same day. It works like domain.FormatInclusivePeriod on the server.
function lastCovered(start: string | number, end: string | number): number {
  return Math.max(new Date(end).getTime() - 1, new Date(start).getTime())
}

// usageFilterEndYMD returns the last day for the link from an invoice line to
// its usage. The filter shows whole days, so after a period that ends at 14:00
// it also shows the rest of that day.
export function usageFilterEndYMD(startISO: string, endISO: string, timezone?: string): string {
  return formatInTimeZone(lastCovered(startISO, endISO), timezone || tenantTZ(), 'yyyy-MM-dd')
}

// formatCivilPeriod shows a period as "<start> – <last day>", like the server's
// billing_period_display. It returns "" if the start is the end. The zone must
// always be passed (ADR-076): the invoice's billing_timezone, or undefined for
// a subscription.
export function formatCivilPeriod(
  startISO: string | null | undefined,
  endISO: string | null | undefined,
  timezone: string | undefined,
): string {
  if (!startISO || !endISO) return ''
  if (new Date(startISO).getTime() === new Date(endISO).getTime()) return ''
  const tz = timezone || tenantTZ()
  const day = (d: Date) => formatInTimeZone(d, tz, 'MMM d, yyyy')
  return `${day(new Date(startISO))} – ${day(new Date(lastCovered(startISO, endISO)))}`
}

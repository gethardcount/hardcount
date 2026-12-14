import { format } from 'date-fns'
import { formatInTimeZone, fromZonedTime } from 'date-fns-tz'
import { formatDateTime, getTenantTimezone } from '@/lib/api'
import type { EffectiveNow } from './effectiveNow'

// Date helpers that interpret operator-picked civil dates in tenant
// timezone, returning UTC ISO 8601 timestamps suitable for the wire.
// See ADR-010 for the model.
//
// A helper whose result is sent to the server takes the zone as a required
// argument: the caller passes the settings query's zone (useTenantTimezone).
// A display helper may leave the zone out and get the account zone that
// AccountSettingsGate set (tenantTZ). Before the settings load there is no
// account zone, and tenantTZ throws: guessing UTC moved a credit's expiry or
// a date by the account's offset, with no error.

function tenantTZ(): string {
  const tz = getTenantTimezone()
  if (!tz) throw new Error('No account time zone yet: the account settings have not loaded. Render under AccountSettingsGate, or pass the zone.')
  return tz
}

// endOfDayInTZ returns UTC ISO 8601 of "yyyy-mm-dd at 23:59:59.999
// in tenant TZ". Used for the inclusive "to" end of date-range filters
// and for API key expiry, so the operator-intended last moment of the
// day matches regardless of who's viewing or where they are physically.
// Credit expiry uses startOfNextDayInTZ instead (see there).
export function endOfDayInTZ(yyyymmdd: string, timezone: string): string {
  return fromZonedTime(`${yyyymmdd} 23:59:59.999`, timezone).toISOString()
}

// startOfNextDayInTZ returns UTC ISO 8601 of the midnight in tenant TZ that
// starts the day after yyyy-mm-dd. A credit expiry picked as "valid through
// Nov 30" is sent as Dec 1 00:00: the server treats a credit as live up to
// and including its expires_at, and a November period ends (and its invoice
// is issued) at that same instant, so the credit pays November's invoice.
// endOfDayInTZ (23:59:59.999) fell 1 ms short of it. The day step runs on
// UTC civil fields, never a browser-local Date, so the browser's own zone
// can't move it. creditExpiryLabel reads the stored instant back.
export function startOfNextDayInTZ(yyyymmdd: string, timezone: string): string {
  const [y, m, d] = yyyymmdd.split('-').map(Number)
  const next = new Date(Date.UTC(y, m - 1, d + 1)).toISOString().slice(0, 10)
  return fromZonedTime(`${next} 00:00:00.000`, timezone).toISOString()
}

// creditExpiryLabel reads a credit's stored expires_at. When it is a midnight
// in the tenant zone, the shape startOfNextDayInTZ sends, it names the day
// before: Dec 1 00:00 reads "Valid through Nov 30". Any other instant (an API
// grant at 17:00, a dashboard grant saved at 23:59:59.999 before
// startOfNextDayInTZ existed, a midnight that DST skipped) reads "Expires"
// with its time, since the credit is not valid through the end of that day.
export function creditExpiryLabel(expiresAtISO: string, timezone?: string): string {
  const tz = timezone || tenantTZ()
  const at = new Date(expiresAtISO)
  if (formatInTimeZone(at, tz, 'HH:mm:ss.SSS') === '00:00:00.000') {
    return `Valid through ${formatInTimeZone(new Date(at.getTime() - 1), tz, 'MMM d, yyyy')}`
  }
  return `Expires ${formatDateTime(expiresAtISO, tz)}`
}

// startOfDayInTZ returns UTC ISO 8601 of "yyyy-mm-dd at 00:00:00.000
// in tenant TZ". Used for date-range filters ("from May 1") so the
// "from" boundary matches the operator's mental model of "from the
// start of that day".
export function startOfDayInTZ(yyyymmdd: string, timezone: string): string {
  return fromZonedTime(`${yyyymmdd} 00:00:00.000`, timezone).toISOString()
}

// civilDateAgo returns the yyyy-mm-dd civil date N days or months before
// today in tenant TZ. Unlike addDaysInTZ it returns the CIVIL date, not an
// instant: date-range filter state is stored as civil dates and converted at
// query time by startOfDayInTZ/endOfDayInTZ, so a preset window has to be
// expressed in the same shape an operator's own picks take.
//
// Month arithmetic is calendar-based, not 30-day: "12 months" from Mar 31
// lands on the previous Mar 31, and JS Date normalizes the overflow days of
// short months (Mar 31 minus 1 month = Mar 3, not Feb 31) — acceptable for a
// coarse filter preset, and the same idiom the helpers above use.
export function civilDateAgo(amount: number, unit: 'day' | 'month', timezone?: string, now: Date = new Date()): string {
  const tz = timezone || tenantTZ()
  const todayStr = formatInTimeZone(now, tz, 'yyyy-MM-dd')
  const [y, m, d] = todayStr.split('-').map(Number)
  const target = unit === 'day' ? new Date(y, m - 1, d - amount) : new Date(y, m - 1 - amount, d)
  return `${target.getFullYear()}-${String(target.getMonth() + 1).padStart(2, '0')}-${String(target.getDate()).padStart(2, '0')}`
}

// addDaysInTZ rolls forward N days from today in tenant TZ and
// returns end-of-day-in-tenant-TZ as UTC ISO. The day-arithmetic
// uses a browser-local Date with explicit y/m/d construction (TZ-
// safe for day-grade math), then re-grounds in tenant TZ.
export function addDaysInTZ(days: number, timezone: string): string {
  const todayStr = formatInTimeZone(new Date(), timezone, 'yyyy-MM-dd')
  const [y, m, d] = todayStr.split('-').map(Number)
  const target = new Date(y, m - 1, d + days)
  const targetStr = `${target.getFullYear()}-${String(target.getMonth() + 1).padStart(2, '0')}-${String(target.getDate()).padStart(2, '0')}`
  return endOfDayInTZ(targetStr, timezone)
}

// addCalendarMonthInTZ steps an instant forward one CALENDAR month on the
// wall clock of `timezone`, clamping the day to the target month's last day
// (Jan 31 → Feb 28) and keeping the wall time. It mirrors the engine's
// domain.advanceAnchored month step (ADR-055 clamp, computed in the tenant
// billing TZ per ADR-058), so a "+1mo" preset lands on the cycle close the
// engine will compute. The month math runs on the zone's civil fields, never
// on the browser's local Date fields: a browser in another zone would
// otherwise step the wrong civil day (Oct 1 00:00Z read in Los Angeles is
// Sep 30, so it stepped to Oct 31 and missed the Nov 1 close). A wall time
// that falls in a DST gap resolves the way fromZonedTime resolves it.
export function addCalendarMonthInTZ(instant: Date, timezone: string): Date {
  const [y, m, d] = formatInTimeZone(instant, timezone, 'yyyy-MM-dd').split('-').map(Number)
  const wall = formatInTimeZone(instant, timezone, 'HH:mm:ss.SSS')
  // Month index m is 1-based, so m is already "next month" for Date.UTC; the
  // UTC constructor normalizes December → January of the next year.
  const next = new Date(Date.UTC(y, m, 1))
  const ny = next.getUTCFullYear()
  const nm = next.getUTCMonth() + 1
  const lastDay = new Date(Date.UTC(ny, nm, 0)).getUTCDate()
  const day = Math.min(d, lastDay)
  const civil = `${ny}-${String(nm).padStart(2, '0')}-${String(day).padStart(2, '0')}`
  return fromZonedTime(`${civil}T${wall}`, timezone)
}

// formatDateInTZ returns a human-readable date+time string in tenant
// TZ with zone abbreviation. Used by the "Key will expire on..."
// hint and similar copy that needs explicit TZ context inline.
export function formatExpiryHintInTZ(iso: string, timezone?: string): string {
  const tz = timezone || tenantTZ()
  return formatInTimeZone(new Date(iso), tz, "MMMM d, yyyy 'at' h:mm a (zzz)")
}

// formatInvoiceDate renders an instant on an invoice document (issued, due,
// paid, voided) as "MMM d, yyyy" in the invoice's own billing timezone, the
// zone the org had when the invoice was issued (ADR-077). The PDF and the
// hosted invoice page print these dates in that zone, so the dashboard must
// too: after the org re-zones, the live tenant zone can name a different day
// (due 2027-07-10T18:30Z is Jul 11 in Asia/Kolkata, Jul 10 in New York).
// An empty billing timezone (legacy or ad-hoc invoices) falls back to the
// tenant zone. `billingTimezone` is required so a caller must choose it.
export function formatInvoiceDate(iso: string, billingTimezone: string | null | undefined): string {
  const tz = billingTimezone || tenantTZ()
  return formatInTimeZone(new Date(iso), tz, 'MMM d, yyyy')
}

// formatYMD returns a yyyy-MM-dd string from a Date object — used
// when we need a date-only string for picker round-trips. Just a
// thin wrapper over date-fns format() so callers don't import
// date-fns directly for one-liners.
export function formatYMD(d: Date): string {
  return format(d, 'yyyy-MM-dd')
}

// formatYMDInTZ returns the yyyy-MM-dd date prefix of a UTC ISO
// timestamp re-projected into tenant TZ. Used by client-side list
// filters that compare a row's date against a picked date string —
// without this, a row with created_at = May 4 22:00 UTC (= May 5
// IST) would compare as "May 4" against an operator's "from May 5"
// pick and get filtered out, contradicting the dashboard's tenant-
// TZ display.
export function formatYMDInTZ(iso: string, timezone?: string): string {
  const tz = timezone || tenantTZ()
  return formatInTimeZone(new Date(iso), tz, 'yyyy-MM-dd')
}

// isBeforeCivilToday reports whether a picked yyyy-mm-dd is an earlier civil
// day than "today" in tenant TZ, where today is the civil date of `nowMs` (the
// entity's effective now). A credit expiry picker
// refuses only those: today is a valid "valid through" day, since
// startOfNextDayInTZ resolves it to tonight's midnight. Taking today from
// toISOString() (the UTC date) instead would make a New York evening count as
// tomorrow, and refuse today.
export function isBeforeCivilToday(yyyymmdd: string, nowMs: number, timezone: string): boolean {
  return yyyymmdd < formatYMDInTZ(new Date(nowMs).toISOString(), timezone)
}

// calendarDaysUntil counts CALENDAR days from the anchor's civil date to the
// civil date of `iso`, both read in tenant TZ: 0 = same day, 1 = tomorrow,
// -1 = yesterday. Use it where the UI prints a date beside the count, as the
// invoice due badge does next to "Due Oct 16". An elapsed-time count (ceil
// over 24h) would disagree with that date because due_at carries the issue
// hour: due Oct 16 20:16 would read "Due in 1d" on the morning of Oct 16 and
// "Due today" until 20:16 the next day. NaN for an unparseable iso.
export function calendarDaysUntil(iso: string, now: EffectiveNow, timezone?: string): number {
  const t = new Date(iso).getTime()
  if (Number.isNaN(t)) return NaN
  const tz = timezone || tenantTZ()
  return dayNumber(t, tz) - dayNumber(now, tz)
}

// dayNumber numbers the civil date of an instant in tz, in days since
// 1970-01-01, so the difference of two is a count of calendar days.
function dayNumber(ms: number, tz: string): number {
  const [y, m, d] = formatInTimeZone(new Date(ms), tz, 'yyyy-MM-dd').split('-').map(Number)
  return Date.UTC(y, m - 1, d) / 86_400_000
}

// cycleProgress reports "Day N of M · P%" for a billing period at the anchor,
// or undefined when start or end does not parse. Its days are dates in tenant
// TZ, from the start's date to the period's last day (lastCovered), as its
// label shows them (ADR-058): day is the date the anchor falls on, the first
// being Day 1, clamped to 1..totalDays. A period normally runs between
// midnights there; a 23- or 25-hour day at a daylight-saving change is one
// day, and a period open when the account's zone changed keeps the old zone's
// midnights. pct is the share of the period's time that has passed, clamped
// to 0..100, so the bar grows through each day and is full only at the end.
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

// civilDateFrom returns the yyyy-mm-dd civil date `days` after the civil date
// of `nowMs` in tenant TZ. Unlike civilDateAgo it takes the anchor as an
// argument, the entity's now. Use it for a date picker's floor in the same
// zone: civilDateFrom(now, 1) is tomorrow, whose start of day is always after
// now.
export function civilDateFrom(nowMs: number, days: number, timezone: string): string {
  const [y, m, d] = formatInTimeZone(new Date(nowMs), timezone, 'yyyy-MM-dd').split('-').map(Number)
  const target = new Date(y, m - 1, d + days)
  return formatYMD(target)
}

// ---------------------------------------------------------------------------
// Inclusive billing-period display (ADR-058).
//
// A billing period is stored half-open, [start, end): `end` is the first
// instant it does not cover, usually the next period's start. It is shown by
// its last covered day instead, "Jun 1 – Jun 30" and not "Jun 1 – Jul 1". The
// backend authors the canonical string (`billing_period_display` on an
// invoice, `current_billing_period_display` on a subscription) with Go's
// domain.FormatInclusivePeriod; prefer it. These helpers mirror it for spans
// the backend does not author, such as a line's "Covers …" and the usage
// link's end day.
//
// Pass the zone of what owns the period: `invoice.billing_timezone` for an
// invoice's (the account zone when it was issued, ADR-077), or undefined for a
// subscription's, which bills in the live account zone.

// lastCovered returns the last millisecond of [start, end), or start if that
// is later, in ms. Its day in the period's zone is the last day shown: a
// midnight end gives the day before, and a 14:00 cancel gives its own day.
// Mirrors Go domain.FormatInclusivePeriod.
function lastCovered(start: string | number, end: string | number): number {
  return Math.max(new Date(end).getTime() - 1, new Date(start).getTime())
}

// usageFilterEndYMD returns the last day, as yyyy-mm-dd, of the usage-page
// filter that a link from an invoice line opens: the line's last covered day.
// The filter includes its whole end day, so for a period that ends at 14:00 it
// also shows the rest of that day's usage.
export function usageFilterEndYMD(startISO: string, endISO: string, timezone?: string): string {
  return formatInTimeZone(lastCovered(startISO, endISO), timezone || tenantTZ(), 'yyyy-MM-dd')
}

// formatCivilPeriod renders a period as "<start> – <last day>", the string the
// backend authors as billing_period_display, so a period reads the same
// wherever it appears. It returns "" when start equals end.
// `timezone` is required (ADR-076), so each caller chooses the zone:
// `invoice.billing_timezone` for an invoice, undefined for a subscription (the
// live account zone).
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

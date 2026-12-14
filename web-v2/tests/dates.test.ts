// Locks MANUAL_TEST FLOW TZ1.3: civil-date pickers/filters interpret the picked
// yyyy-mm-dd as start/end of that day IN THE TENANT TIMEZONE, returning the right
// UTC instant — so a "from May 5" filter or an "expires May 5" key means the
// operator's civil day regardless of who's viewing. Pure functions; runs under
// `npm test` (Vitest).
import { test } from 'vitest'
import assert from 'node:assert/strict'
import { startOfDayInTZ, endOfDayInTZ, startOfNextDayInTZ, creditExpiryLabel, isBeforeCivilToday, formatInvoiceDate, formatCivilPeriod, usageFilterEndYMD, civilDateFrom, addCalendarMonthInTZ, cycleProgress } from '../src/lib/dates.ts'
import type { EffectiveNow } from '../src/lib/effectiveNow.ts'
import { setTenantTimezone } from '../src/lib/api.ts'

test('startOfDayInTZ = 00:00 of the civil day in the given zone, as a UTC instant', () => {
  // 2026-05-05 00:00 IST (UTC+5:30) = the previous UTC evening.
  assert.equal(startOfDayInTZ('2026-05-05', 'Asia/Kolkata'), '2026-05-04T18:30:00.000Z')
  // 2026-05-05 00:00 PDT (May → UTC-7) = same-day 07:00 UTC.
  assert.equal(startOfDayInTZ('2026-05-05', 'America/Los_Angeles'), '2026-05-05T07:00:00.000Z')
  // UTC is the identity case.
  assert.equal(startOfDayInTZ('2026-05-05', 'UTC'), '2026-05-05T00:00:00.000Z')
})

test('endOfDayInTZ = 23:59:59.999 of the civil day in the given zone, as a UTC instant', () => {
  assert.equal(endOfDayInTZ('2026-05-05', 'Asia/Kolkata'), '2026-05-05T18:29:59.999Z')
  // 23:59:59.999 PDT rolls into the next UTC day.
  assert.equal(endOfDayInTZ('2026-05-05', 'America/Los_Angeles'), '2026-05-06T06:59:59.999Z')
  assert.equal(endOfDayInTZ('2026-05-05', 'UTC'), '2026-05-05T23:59:59.999Z')
})

test('the from/to pair brackets a row that is "May 5" in the tenant zone but not in UTC', () => {
  // 2026-05-05T02:00:00Z is 07:30 IST on May 5 — squarely inside an IST "May 5"
  // filter, though a naive UTC-day bracket [May 5 00:00Z, May 5 23:59Z] would also
  // catch it. The real trap is the boundary: this instant is BEFORE the IST-day
  // start expressed in UTC... no — it must fall within the IST bracket.
  const from = startOfDayInTZ('2026-05-05', 'Asia/Kolkata') // 2026-05-04T18:30:00.000Z
  const to = endOfDayInTZ('2026-05-05', 'Asia/Kolkata') //   2026-05-05T18:29:59.999Z
  const rowInISTMay5 = Date.parse('2026-05-05T02:00:00Z')
  assert.ok(
    Date.parse(from) <= rowInISTMay5 && rowInISTMay5 <= Date.parse(to),
    'an IST-May-5 row falls within the IST from/to bracket',
  )
  // And an instant that is May 5 in UTC but May 6 in IST (e.g. 22:00Z = 03:30 IST
  // May 6) must fall OUTSIDE the IST-May-5 bracket — the whole point of TZ anchoring.
  const rowUTCMay5ButISTMay6 = Date.parse('2026-05-05T22:00:00Z')
  assert.ok(rowUTCMay5ButISTMay6 > Date.parse(to), 'a UTC-May-5 / IST-May-6 row is excluded from the IST May-5 bracket')
})

// Backs MANUAL_TEST FLOW TZ1 (dashboard invoice dates): issued/due/paid/voided dates
// render in the invoice's billing timezone, the zone the PDF and hosted page
// use, not the live tenant zone.
test('formatInvoiceDate uses the invoice billing timezone, not the tenant zone', () => {
  // Issued under Asia/Kolkata: due 2027-07-10T18:30Z is Jul 11 there (the PDF
  // date), even if the org has since moved to America/New_York (Jul 10).
  assert.equal(formatInvoiceDate('2027-07-10T18:30:00Z', 'Asia/Kolkata'), 'Jul 11, 2027')
  assert.equal(formatInvoiceDate('2027-07-10T18:30:00Z', 'America/New_York'), 'Jul 10, 2027')
})

test('formatInvoiceDate falls back to the tenant zone when the invoice has none', () => {
  // Signed-in pages set the account zone before they draw (AccountSettingsGate).
  setTenantTimezone('Asia/Kolkata')
  try {
    assert.equal(formatInvoiceDate('2027-07-10T18:30:00Z', ''), 'Jul 11, 2027')
    assert.equal(formatInvoiceDate('2027-07-10T18:30:00Z', undefined), 'Jul 11, 2027')
  } finally {
    setTenantTimezone(null)
  }
})

// Before the account settings load there is no account zone. A helper given
// no zone used to read the day in UTC then: a guess that moved a credit's
// expiry or an invoice's dates by the account's offset, with no error.
test('a helper given no zone throws before the account zone is known, instead of guessing UTC', () => {
  assert.throws(() => creditExpiryLabel('2026-12-01T00:00:00.000Z'), /account time zone/)
  assert.throws(() => formatInvoiceDate('2027-07-10T18:30:00Z', ''), /account time zone/)
  assert.throws(() => formatCivilPeriod('2026-12-01T00:00:00.000Z', '2026-12-02T00:00:00.000Z', undefined), /account time zone/)
})

// The same cases as the backend's TestFormatInclusivePeriod give the same
// strings: a period shows the day of its last millisecond.
test('formatCivilPeriod shows the day before a midnight end, and any other end its own day', () => {
  const start = '2026-05-31T18:30:00Z' // Jun 1 00:00 in Kolkata
  const end = '2026-06-30T18:30:00Z' // Jul 1 00:00 in Kolkata
  assert.equal(formatCivilPeriod(start, end, 'Asia/Kolkata'), 'Jun 1, 2026 – Jun 30, 2026')
  // The same instants read in UTC.
  assert.equal(formatCivilPeriod(start, end, 'UTC'), 'May 31, 2026 – Jun 30, 2026')
  // A cancel at 14:00 on Jun 14 billed usage of Jun 14.
  assert.equal(formatCivilPeriod(start, '2026-06-14T08:30:00Z', 'Asia/Kolkata'), 'Jun 1, 2026 – Jun 14, 2026')
  // Started and ended the same day; and no period at all.
  assert.equal(formatCivilPeriod('2026-06-01T03:30:00Z', '2026-06-01T12:30:00Z', 'Asia/Kolkata'), 'Jun 1, 2026 – Jun 1, 2026')
  assert.equal(formatCivilPeriod(start, start, 'Asia/Kolkata'), '')
  // Cairo's clock skips from 00:00 to 01:00 on Apr 24, 2026: a period ending
  // at 01:00, that day's start, shows Apr 23.
  assert.equal(formatCivilPeriod('2026-03-23T22:00:00Z', '2026-04-23T22:00:00Z', 'Africa/Cairo'), 'Mar 24, 2026 – Apr 23, 2026')
})

// Locks MANUAL_TEST FLOW I1 "drill-down covers a cancel invoice's last day":
// the invoice line → /usage link's `to` is the last day the invoice billed.
test('usageFilterEndYMD steps back a day only when the period ends at civil midnight', () => {
  // Normal cycle Oct 1 → Nov 1 (00:00 UTC): Nov 1 belongs to the next period.
  assert.equal(usageFilterEndYMD('2026-10-01T00:00:00Z', '2026-11-01T00:00:00Z', 'UTC'), '2026-10-31')
  // Same cycle in New York: the boundary is midnight EDT, not UTC.
  assert.equal(usageFilterEndYMD('2026-10-01T04:00:00Z', '2026-11-01T04:00:00Z', 'America/New_York'), '2026-10-31')
})

test('usageFilterEndYMD keeps the end day of a mid-day cancel invoice', () => {
  // Cancel at Oct 16 15:00: usage from Oct 16 00:00-15:00 was billed.
  assert.equal(usageFilterEndYMD('2026-10-01T00:00:00Z', '2026-10-16T15:00:00Z', 'UTC'), '2026-10-16')
})

test('usageFilterEndYMD never ends before the start (same-day cancel)', () => {
  // Period Oct 16 00:00 → Oct 16 14:23: from=2026-10-16 must not get to=2026-10-15.
  assert.equal(usageFilterEndYMD('2026-10-16T00:00:00Z', '2026-10-16T14:23:00Z', 'UTC'), '2026-10-16')
  // A zero-length stub at midnight still yields a non-inverted range.
  assert.equal(usageFilterEndYMD('2026-10-16T00:00:00Z', '2026-10-16T00:00:00Z', 'UTC'), '2026-10-16')
})

// A date picker's floor of tomorrow in tenant TZ, from the record's effective
// now: its start of day is always after now, so a date the server must find in
// the future passes.
test('civilDateFrom(now, 1) is tomorrow in the tenant zone, and its start is in the future', () => {
  // 2026-10-16 21:00 EDT = 2026-10-17T01:00Z: tomorrow is Oct 17 locally.
  const nyEvening = Date.parse('2026-10-17T01:00:00Z')
  assert.equal(civilDateFrom(nyEvening, 1, 'America/New_York'), '2026-10-17')
  assert.ok(Date.parse(startOfDayInTZ(civilDateFrom(nyEvening, 1, 'America/New_York'), 'America/New_York')) > nyEvening)
  // Mid-morning UTC: today's start is already past, tomorrow's is not.
  const utcMorning = Date.parse('2026-10-16T09:00:00Z')
  assert.equal(civilDateFrom(utcMorning, 1, 'UTC'), '2026-10-17')
  assert.ok(Date.parse(startOfDayInTZ(civilDateFrom(utcMorning, 1, 'UTC'), 'UTC')) > utcMorning)
  // Month and year rollover.
  assert.equal(civilDateFrom(Date.parse('2026-12-31T12:00:00Z'), 1, 'UTC'), '2027-01-01')
})

// Backs MANUAL_TEST FLOW TC2 ("+1mo" preset): the month step runs on
// the tenant-zone wall clock with an end-of-month clamp, like the engine's
// advanceAnchored. Every case names its zone explicitly, so the result must not
// depend on the machine TZ — `npm test` is also run with TZ=America/Los_Angeles
// and TZ=Asia/Kolkata to prove it.
const plusMonth = (iso: string, tz: string) => addCalendarMonthInTZ(new Date(iso), tz).toISOString()

test('addCalendarMonthInTZ clamps a month-end day to the next month\'s last day', () => {
  // Jan 31 00:00 UTC → Feb 28, not Mar 1 (browser-local drift) or Mar 3 (overflow).
  assert.equal(plusMonth('2026-01-31T00:00:00Z', 'UTC'), '2026-02-28T00:00:00.000Z')
  // Leap year keeps Feb 29.
  assert.equal(plusMonth('2028-01-31T00:00:00Z', 'UTC'), '2028-02-29T00:00:00.000Z')
  // December rolls into January of the next year.
  assert.equal(plusMonth('2026-12-31T00:00:00Z', 'UTC'), '2027-01-31T00:00:00.000Z')
})

test('addCalendarMonthInTZ lands on the 1st-of-month cycle close in the tenant zone', () => {
  // Oct 1 00:00 UTC is Sep 30 in Los Angeles; stepping browser-local fields gave Oct 31.
  assert.equal(plusMonth('2026-10-01T00:00:00Z', 'UTC'), '2026-11-01T00:00:00.000Z')
  // Asia/Kolkata tenant: Jan 31 00:00 IST (= Jan 30 18:30Z) → Feb 28 00:00 IST.
  assert.equal(plusMonth('2026-01-30T18:30:00Z', 'Asia/Kolkata'), '2026-02-27T18:30:00.000Z')
})

test('addCalendarMonthInTZ keeps the tenant wall time across a DST change', () => {
  // Feb 15 09:00 EST (14:00Z) → Mar 15 09:00 EDT (13:00Z): same wall time, one hour less UTC.
  assert.equal(plusMonth('2026-02-15T14:00:00Z', 'America/New_York'), '2026-03-15T13:00:00.000Z')
  // A UTC tenant has no DST: Feb 15 12:00Z → Mar 15 12:00Z. A Los Angeles browser
  // stepping its own fields crossed its Mar 8 DST change and landed on 11:00Z.
  assert.equal(plusMonth('2026-02-15T12:00:00Z', 'UTC'), '2026-03-15T12:00:00.000Z')
})

// A credit picked as "valid through Nov 30" is sent as the midnight that
// starts Dec 1 in the tenant zone: the instant a November period ends and its
// invoice is issued, so the credit pays that invoice (ADR-071 §2, amended
// 2026-10-22).
test('startOfNextDayInTZ = 00:00 of the next civil day in the given zone', () => {
  assert.equal(startOfNextDayInTZ('2026-11-30', 'America/New_York'), '2026-12-01T05:00:00.000Z')
  assert.equal(startOfNextDayInTZ('2026-11-30', 'Asia/Kolkata'), '2026-11-30T18:30:00.000Z')
  assert.equal(startOfNextDayInTZ('2026-11-30', 'UTC'), '2026-12-01T00:00:00.000Z')
  // Month, year and leap-day rollover.
  assert.equal(startOfNextDayInTZ('2026-12-31', 'UTC'), '2027-01-01T00:00:00.000Z')
  assert.equal(startOfNextDayInTZ('2028-02-28', 'UTC'), '2028-02-29T00:00:00.000Z')
  // The day after the US spring-forward day starts at 00:00 EDT (UTC-4).
  assert.equal(startOfNextDayInTZ('2026-03-08', 'America/New_York'), '2026-03-09T04:00:00.000Z')
  // It is the same instant as the start of the next day.
  assert.equal(startOfNextDayInTZ('2026-05-05', 'America/Los_Angeles'), startOfDayInTZ('2026-05-06', 'America/Los_Angeles'))
})

// "Valid through <day>" only where it is true: the stored instant is a
// midnight in the tenant zone. Anything else names its own time.
test('creditExpiryLabel reads a tenant midnight as the day before, any other instant as its time', () => {
  const ny = (iso: string) => creditExpiryLabel(iso, 'America/New_York')
  // Sent by startOfNextDayInTZ('2026-11-30').
  assert.equal(ny('2026-12-01T05:00:00.000Z'), 'Valid through Nov 30, 2026')
  // Saved before the fix by endOfDayInTZ('2026-11-30'): it misses the
  // invoice issued Dec 1 00:00, so it is not valid through Nov 30's end.
  assert.equal(ny('2026-12-01T04:59:59.999Z'), 'Expires Nov 30, 2026, 11:59 PM EST')
  // An API grant that stops mid-day.
  assert.equal(ny('2026-12-15T17:00:00.000Z'), 'Expires Dec 15, 2026, 12:00 PM EST')
  // The same instant is a midnight only in its own zone.
  assert.equal(creditExpiryLabel('2026-12-01T00:00:00.000Z', 'UTC'), 'Valid through Nov 30, 2026')
  assert.equal(creditExpiryLabel('2026-11-30T18:30:00.000Z', 'Asia/Kolkata'), 'Valid through Nov 30, 2026')
  // Where DST skips midnight (Cairo, 2026-04-24), the stored instant is
  // 23:00 the day before, so it names that time.
  assert.equal(creditExpiryLabel(startOfNextDayInTZ('2026-04-23', 'Africa/Cairo'), 'Africa/Cairo').startsWith('Expires Apr 23, 2026, 11:00 PM'), true)
})

// Locks the New invoice commit line's expiry check: "today" is the tenant
// civil date, and today is accepted, like the grant dialog (it resolves to
// tonight's midnight, which is still ahead).
test('isBeforeCivilToday refuses only earlier tenant days', () => {
  // 2026-10-16 21:00 EDT = 2026-10-17T01:00Z. Locally it is still Oct 16.
  const nowMs = Date.parse('2026-10-17T01:00:00Z')
  assert.equal(isBeforeCivilToday('2026-10-15', nowMs, 'America/New_York'), true, 'yesterday is refused')
  assert.equal(isBeforeCivilToday('2026-10-16', nowMs, 'America/New_York'), false, 'today is accepted')
  assert.equal(isBeforeCivilToday('2026-10-17', nowMs, 'America/New_York'), false, 'tomorrow is accepted')
  // East of UTC: 2026-10-16T20:00Z is Oct 17 01:30 in Kolkata, so Oct 16 is yesterday.
  assert.equal(isBeforeCivilToday('2026-10-16', Date.parse('2026-10-16T20:00:00Z'), 'Asia/Kolkata'), true)
})

const at = (iso: string) => Date.parse(iso) as EffectiveNow

// The label is the date the anchor falls on, morning and afternoon alike, and
// the bar is the time passed. Rounding the days passed read "Day 1" on the
// second morning, and the bar moved in daily steps at midday.
test('cycleProgress: the day is the date it is, and the bar is the time passed', () => {
  const start = '2026-12-13T00:00:00.000Z'
  const end = '2027-01-01T00:00:00.000Z'
  const morning = cycleProgress(start, end, at('2026-12-14T06:47:00.000Z'), 'UTC')
  assert.equal(morning?.day, 2)
  assert.equal(morning?.totalDays, 19)
  assert.equal(morning?.pct.toFixed(1), '6.8')
  assert.equal(cycleProgress(start, end, at('2026-12-14T18:00:00.000Z'), 'UTC')?.day, 2)
  assert.ok(cycleProgress(start, end, at('2026-12-31T23:00:00.000Z'), 'UTC')!.pct < 100)
  const after = cycleProgress(start, end, at('2027-01-05T00:00:00.000Z'), 'UTC')
  assert.equal(after?.day, 19)
  assert.equal(after?.pct, 100)
  assert.equal(cycleProgress('not a date', end, at('2026-12-14T06:47:00.000Z'), 'UTC'), undefined)
})

// The days are dates in the account zone. New York's 14 March 2027 is 23
// hours long, and 00:30 on the 20th is already Day 20. When the account
// moves from New York to Kolkata, the open period keeps New York's midnights
// and counts Dec 1 to Jan 1 (New York's midnight is 10:30 on Jan 1 in
// Kolkata), 32 days, as its label does; the next runs from New York's
// midnight to Kolkata's, and 00:30 in Kolkata on its second date is Day 2.
test('cycleProgress counts the dates in the account zone', () => {
  const ny = cycleProgress('2027-03-01T05:00:00.000Z', '2027-04-01T04:00:00.000Z', at('2027-03-20T04:30:00.000Z'), 'America/New_York')
  assert.equal(ny?.day, 20)
  assert.equal(ny?.totalDays, 31)
  assert.equal(cycleProgress('2026-12-01T05:00:00.000Z', '2027-01-01T05:00:00.000Z', at('2026-12-15T00:00:00.000Z'), 'Asia/Kolkata')?.totalDays, 32)
  const moved = cycleProgress('2027-01-01T05:00:00.000Z', '2027-01-31T18:30:00.000Z', at('2027-01-01T19:00:00.000Z'), 'Asia/Kolkata')
  assert.equal(moved?.day, 2)
  assert.equal(moved?.totalDays, 31)
})

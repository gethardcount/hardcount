import { formatInTimeZone } from 'date-fns-tz'

// Chart bucket labels.
//
// The server buckets the customer usage chart by UTC calendar day and sends
// each bucket's key as the UTC midnight that starts the day
// ("2026-10-01T00:00:00Z"). A key names a calendar day; it is not a moment to
// convert. Projecting it into the tenant timezone moved every label one day
// back west of UTC: bucket 2026-10-01 read "Sep 30" in New York.
//
// So a bucket is labelled by its own UTC calendar date. Which days the server
// groups by is a separate decision; these helpers only name what it sent.

// utcBucketLabel renders a bucket key with a date-fns pattern, reading the
// date in UTC. Unparseable input is returned unchanged so a bad key
// shows as itself, not "Invalid Date".
export function utcBucketLabel(key: string, pattern: string): string {
  const d = new Date(key)
  if (Number.isNaN(d.getTime())) return key
  return formatInTimeZone(d, 'UTC', pattern)
}

// compactAxisTick labels a quantity axis tick in short form: 180000 reads
// "180K", so large numbers keep the axis narrow. The axis takes the width of
// its longest label (width="auto"): a fixed 40px axis cut 180000 to "80000"
// and 0.00008 to "00008". No digit of a tick is rounded away (quantities can
// be fractions): 0.015 reads "0.015" and 1250 reads "1.25K". 15 significant
// digits drop only floating-point noise, so 0.1 + 0.2 reads "0.3".
const compact = new Intl.NumberFormat('en-US', { notation: 'compact', maximumSignificantDigits: 15 })
export function compactAxisTick(value: number): string {
  return compact.format(value)
}

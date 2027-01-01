import { formatInTimeZone } from 'date-fns-tz'

// Labels for the usage chart. The server adds up the usage by day in UTC, and
// the key of a day is its first moment ("2026-10-01T00:00:00Z"). It means a day
// and not a time, so read its date in UTC. In the zone of New York it would be
// the day before.

// utcBucketLabel formats the day of a key. It returns a key that it cannot read
// as it is.
export function utcBucketLabel(key: string, pattern: string): string {
  const d = new Date(key)
  if (Number.isNaN(d.getTime())) return key
  return formatInTimeZone(d, 'UTC', pattern)
}

// compactAxisTick shortens a number for the axis: 180000 is "180K". That keeps
// the axis narrow. It never rounds away a digit: 0.015 stays "0.015", and 1250
// is "1.25K". The limit of 15 digits only removes rounding errors, so that 0.1
// + 0.2 is "0.3".
const compact = new Intl.NumberFormat('en-US', { notation: 'compact', maximumSignificantDigits: 15 })
export function compactAxisTick(value: number): string {
  return compact.format(value)
}

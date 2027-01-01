import { formatInTimeZone } from 'date-fns-tz'
import type { EffectiveNow } from './effectiveNow'

// The days of a date picker are in the account's zone, as yyyy-mm-dd, because a
// chosen day is sent as a time in that zone. So today and the first allowed day
// must be in it too. Never use the browser's zone. In Los Angeles it can still
// be Nov 8 when it is Nov 9 in the account's zone.
export interface PickerDays {
  // Today for the customer. It is marked, and the Today button picks it.
  today: string
  // False if today is before the first allowed day.
  todayAllowed: boolean
}

export function pickerDays(now: EffectiveNow, timeZone: string, min?: string): PickerDays {
  const today = formatInTimeZone(new Date(now), timeZone, 'yyyy-MM-dd')
  // yyyy-mm-dd can be compared as text.
  return { today, todayAllowed: !min || today >= min }
}

// dayAsDate turns a day into a Date for the calendar: its midnight in the
// browser's zone. The calendar only reads the day, so the zone makes no
// difference.
export function dayAsDate(day: string): Date {
  const [y, m, d] = day.split('-').map(Number)
  return new Date(y, m - 1, d)
}

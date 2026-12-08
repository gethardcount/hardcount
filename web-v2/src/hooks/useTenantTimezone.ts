import { useEffect, useState } from 'react'
import { useTenantSettings } from '@/hooks/useTenantSettings'
import { formatYMDInTZ } from '@/lib/dates'
import { wallClockNow } from '@/lib/effectiveNow'

// useTenantTimezone returns the account's time zone from the settings query.
// Every day or time an operator picks is sent as an instant in this zone, so
// a write site takes the zone from here, and a memo that turns days into
// instants lists it as a dependency. A Settings save updates the query, so
// the next render has the new zone.
//
// Signed-in pages render only once the settings have loaded
// (AccountSettingsGate), so there is always a zone here. Called before that,
// it throws: a guessed zone would be sent with no error.
export function useTenantTimezone(): string {
  const { data } = useTenantSettings()
  if (!data?.timezone) throw new Error('useTenantTimezone: the account settings have not loaded. Render under AccountSettingsGate.')
  return data.timezone
}

// useTenantToday returns today's date (YYYY-MM-DD) in the account's time zone.
// It reads the clock again every minute, so a page left open past midnight
// moves to the new day; the page renders again only when the date changes.
export function useTenantToday(): string {
  const tz = useTenantTimezone()
  const [today, setToday] = useState(() => todayIn(tz))
  useEffect(() => {
    const read = () => setToday(todayIn(tz))
    read() // the first run, or a new zone
    const timer = setInterval(read, 60_000)
    return () => clearInterval(timer)
  }, [tz])
  return today
}

function todayIn(tz: string): string {
  return formatYMDInTZ(new Date(wallClockNow()).toISOString(), tz)
}

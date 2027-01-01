import { useEffect, useState } from 'react'
import { useTenantSettings } from '@/hooks/useTenantSettings'
import { formatYMDInTZ } from '@/lib/dates'
import { wallClockNow } from '@/lib/effectiveNow'

// useTenantTimezone returns the account's time zone. Every day or time that an
// operator picks is in this zone, so convert it with this, and list the zone as
// a dependency. After the settings are saved, the next render has the new zone.
//
// Pages are drawn only once the settings have loaded (AccountSettingsGate).
// Called before that, this throws, because nobody would notice a wrong zone.
export function useTenantTimezone(): string {
  const { data } = useTenantSettings()
  if (!data?.timezone) throw new Error('useTenantTimezone: the account settings have not loaded. Render under AccountSettingsGate.')
  return data.timezone
}

// useTenantToday returns today's date (YYYY-MM-DD) in the account's zone. It
// looks every minute, so a page that stays open past midnight gets the new day.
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

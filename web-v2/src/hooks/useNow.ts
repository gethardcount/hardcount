import { useCallback, useMemo } from 'react'
import { wallClockNow, type EffectiveNow } from '@/lib/effectiveNow'

// The current time for a page about a customer, subscription or invoice. Ask
// here before showing anything that depends on it, such as an age. The answer
// is the real time once the record has loaded, and undefined before. Without
// it, show only what is stored: dates, amounts and the status.

/** A record that a page shows ages for: a customer, subscription or invoice. */
export type MeasuredRecord = object

/**
 * useNowFor returns now for one record, or undefined while it loads. The value
 * does not change while the component is there, so it can be in a query key or
 * a dependency array. To show a time that moves on, use useNowResolver.
 */
export function useNowFor(record: MeasuredRecord | undefined): EffectiveNow | undefined {
  const loaded = !!record
  return useMemo(() => (loaded ? wallClockNow() : undefined), [loaded])
}

/**
 * useNowResolver returns a function that gives now for a record, each time
 * anew. Use it for a list, and for what is only shown. It returns undefined
 * for a record that has not loaded.
 */
export function useNowResolver(): (record: MeasuredRecord | undefined) => EffectiveNow | undefined {
  return useCallback((record: MeasuredRecord | undefined) => (record ? wallClockNow() : undefined), [])
}

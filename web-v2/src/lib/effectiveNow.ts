// The current time, for everything that is counted from it, such as "2h ago" or
// "due in 3 days".
//
// Every function here wants an EffectiveNow, and only wallClockNow makes one.
// So a page has to decide where it comes from:
//
// - For a record, use useNowFor or useNowResolver (hooks/useNow). They return
//   undefined while the record loads. Show nothing that depends on the time
//   until then.
// - Where there is no record to wait for, such as in the audit log or for API
//   keys, use wallClockNow().
//
// eslint.config.js forbids Date.now() and new Date() elsewhere.

declare const EFFECTIVE_NOW: unique symbol

// EffectiveNow is milliseconds since 1970. An EffectiveNow can be used as a
// number, but a plain number is not accepted where an EffectiveNow is asked for.
export type EffectiveNow = number & { readonly [EFFECTIVE_NOW]: true }

// wallClockNow returns the real time.
export function wallClockNow(): EffectiveNow {
  // eslint-disable-next-line no-restricted-syntax -- this IS the wall-clock seam
  return Date.now() as EffectiveNow
}

// The parts for other texts, such as the weeks and months in CostDashboard

// sinceMs is how long ago a time was. It is NaN for one that it cannot read, so
// check that before showing it.
export function sinceMs(iso: string, now: EffectiveNow): number {
  return now - new Date(iso).getTime()
}

// untilMs is how long it is until a time.
export function untilMs(iso: string, now: EffectiveNow): number {
  return new Date(iso).getTime() - now
}

// The texts for most places

// timeAgo returns "just now", "5m ago", "2h ago" or "3d ago". A time slightly
// in the future is "just now", and one that it cannot read gives ''.
export function timeAgo(iso: string, now: EffectiveNow): string {
  const t = new Date(iso).getTime()
  if (Number.isNaN(t)) return ''
  const sec = Math.max(0, Math.floor((now - t) / 1000))
  if (sec < 60) return 'just now'
  const min = Math.floor(sec / 60)
  if (min < 60) return `${min}m ago`
  const hr = Math.floor(min / 60)
  if (hr < 24) return `${hr}h ago`
  const days = Math.floor(hr / 24)
  return `${days}d ago`
}

// timeUntil is for a time that should be in the future, such as the next try.
// timeAgo would say "just now" for it. If it has passed, it says "imminently",
// because the try is late and not done.
export function timeUntil(iso: string, now: EffectiveNow): string {
  const t = new Date(iso).getTime()
  if (Number.isNaN(t)) return ''
  const sec = Math.floor((t - now) / 1000)
  if (sec <= 0) return 'imminently'
  if (sec < 60) return 'in under a minute'
  const min = Math.floor(sec / 60)
  if (min < 60) return `in ${min}m`
  const hr = Math.floor(min / 60)
  if (hr < 24) return `in ${hr}h`
  const days = Math.floor(hr / 24)
  return `in ${days}d`
}

// isOlderThan says whether a time is longer ago than thresholdMs. It is false
// for one that it cannot read.
export function isOlderThan(iso: string, thresholdMs: number, now: EffectiveNow): boolean {
  const t = new Date(iso).getTime()
  if (Number.isNaN(t)) return false
  return now - t > thresholdMs
}

// rollingWindow returns the start and end of the last days, up to now. The end
// is a millisecond later, because the server leaves out the end itself.
export function rollingWindow(days: number, now: EffectiveNow): { from: string; to: string } {
  return {
    from: new Date(now - days * 86_400_000).toISOString(),
    to: new Date(now + 1).toISOString(),
  }
}

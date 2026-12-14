// The "now" every relative value on the dashboard is measured from: "2h ago",
// "due in 3 days", "day 12 of 30", a rolling 30-day window.
//
// EffectiveNow is a branded number that only the constructor below makes,
// and every helper in this file requires one. A page therefore cannot measure
// from "now" without saying which now it means:
//   - for a record, take it from useNowFor or useNowResolver (hooks/useNow),
//     which answer with real time, or undefined while the record loads; draw
//     nothing counted from now while it is undefined;
//   - wallClockNow() marks a surface that is real time on purpose: the audit
//     log, the email and webhook outbox, API keys.
// The no-restricted-syntax rule in eslint.config.js bans a bare Date.now() or
// new Date() in display code, so nothing goes around the constructors.

declare const EFFECTIVE_NOW: unique symbol

// EffectiveNow is epoch milliseconds. Arithmetic works, because it is a
// number; a bare number does not assign to it.
export type EffectiveNow = number & { readonly [EFFECTIVE_NOW]: true }

// wallClockNow is real time.
export function wallClockNow(): EffectiveNow {
  // eslint-disable-next-line no-restricted-syntax -- this IS the wall-clock seam
  return Date.now() as EffectiveNow
}

// ---------------------------------------------------------------------------
// Primitives — the arithmetic every formatter shares. Site-specific wording
// (CostDashboard's weeks/months) builds on these so it
// keeps its copy while still requiring an anchor.
// ---------------------------------------------------------------------------

// sinceMs is `now - iso` (positive when iso is in the past). NaN if iso is
// unparseable — callers that render user copy should guard.
export function sinceMs(iso: string, now: EffectiveNow): number {
  return now - new Date(iso).getTime()
}

// untilMs is `iso - now` (positive when iso is in the future).
export function untilMs(iso: string, now: EffectiveNow): number {
  return new Date(iso).getTime() - now
}

// ---------------------------------------------------------------------------
// Canonical helpers
// ---------------------------------------------------------------------------

// timeAgo renders "just now / Nm ago / Nh ago / Nd ago" (day-granularity tail).
// Canonical replacement for the byte-identical api.ts formatRelativeTime and
// InvoiceAttention formatRelative. NaN-safe (→ '') and clamped at 0 so a
// slightly-future timestamp reads "just now" rather than a negative age.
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

// timeUntil is timeAgo's future-tense twin for timestamps that are
// EXPECTED to be ahead of now (retry schedules). Rendering a
// future instant through timeAgo clamps to "just now" — a failed
// webhook delivery with next_retry_at 4h out read "next retry just
// now" for the whole 4 hours. Past inputs (dispatcher lag) collapse
// to "imminently" rather than lying with an age.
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

// isOlderThan gates "since X ago" badges: true when iso predates `now` by more
// than thresholdMs. NaN iso → false (don't gate on garbage).
export function isOlderThan(iso: string, thresholdMs: number, now: EffectiveNow): boolean {
  const t = new Date(iso).getTime()
  if (Number.isNaN(t)) return false
  return now - t > thresholdMs
}

// cycleProgress reports "Day N of M · P%" for a billing period, measured
// against the anchor. day is the ordinal day the anchor falls on: the first
// day is Day 1, clamped to 1..totalDays. pct is the share of the period's time
// that has passed, clamped to 0..100, so the bar grows through each day and
// reaches 100% only at the period's end.
//
// A period runs between midnights in the billing time zone, so a
// daylight-saving change inside it makes one day 23 or 25 hours long. The
// counts are in 24-hour days: totalDays rounds, so it stays right, and after
// the change day is one off for the hour next to each midnight.
export function cycleProgress(
  start: string,
  end: string,
  now: EffectiveNow,
): { day: number; totalDays: number; pct: number } {
  const startMs = new Date(start).getTime()
  const endMs = new Date(end).getTime()
  const totalDays = Math.max(1, Math.round((endMs - startMs) / 86_400_000))
  const day = Math.max(1, Math.min(totalDays, Math.floor((now - startMs) / 86_400_000) + 1))
  const pct = endMs > startMs ? Math.max(0, Math.min(100, ((now - startMs) / (endMs - startMs)) * 100)) : 0
  return { day, totalDays, pct }
}

// rollingWindow returns the {from, to} ISO bounds of a trailing N-day window
// that INCLUDES the anchor — a "last 7/30/90d" usage query.
//
// `to` is one millisecond past the anchor because the usage and margin queries
// treat `to` as exclusive (`timestamp < to`), so an event stamped at the
// anchor itself stays in the window.
export function rollingWindow(days: number, now: EffectiveNow): { from: string; to: string } {
  return {
    from: new Date(now - days * 86_400_000).toISOString(),
    to: new Date(now + 1).toISOString(),
  }
}

// Drift-guard for the relative-time anchor (ADR-086 Phase 4).
//
// The branded EffectiveNow type + required-anchor helper signatures are the
// compile-time gate (you cannot call a relative-time helper without an anchor).
// This is the runtime companion: it proves each helper measures against the
// ANCHOR, not wall-clock. If a helper ever leaked Date.now() back in, the frozen
// 2027 assertions below would flip to real-time deltas (years, or "just now")
// and fail — that's the mutation-verify. Pure functions, no DOM: runs under
// `npm test` (Vitest).
import { test } from 'vitest'
import assert from 'node:assert/strict'
import {
  wallClockNow,
  timeAgo,
  isOlderThan,
  sinceMs,
  untilMs,
  cycleProgress,
  rollingWindow,
  type EffectiveNow,
} from '../src/lib/effectiveNow.ts'

const at = (iso: string) => Date.parse(iso) as EffectiveNow

test('timeAgo anchors on the frozen instant, not wall-clock', () => {
  const now = at('2027-08-08T00:00:00.000Z')
  // Three days before the anchor reads "3d ago" no matter what the real clock
  // says. A leaked Date.now() would make this a multi-year delta today.
  assert.equal(timeAgo('2027-08-05T00:00:00.000Z', now), '3d ago')
  assert.equal(timeAgo('2027-08-07T22:30:00.000Z', now), '1h ago')
  // A timestamp after the anchor clamps to "just now", never a negative age.
  assert.equal(timeAgo('2027-09-01T00:00:00.000Z', now), 'just now')
  // Unparseable input is swallowed (empty string), never "NaNd ago".
  assert.equal(timeAgo('not-a-date', now), '')
})

test('isOlderThan gates on the anchor, guards NaN', () => {
  const now = at('2027-08-08T00:00:00.000Z')
  assert.equal(isOlderThan('2027-08-06T00:00:00.000Z', 24 * 60 * 60 * 1000, now), true)
  assert.equal(isOlderThan('2027-08-07T12:00:00.000Z', 24 * 60 * 60 * 1000, now), false)
  assert.equal(isOlderThan('garbage', 1000, now), false)
})

test('sinceMs / untilMs have opposite signs around the anchor', () => {
  const now = at('2027-08-08T00:00:00.000Z')
  assert.equal(sinceMs('2027-08-07T00:00:00.000Z', now), 86_400_000)
  assert.equal(untilMs('2027-08-09T00:00:00.000Z', now), 86_400_000)
})

test('cycleProgress measures against the anchor and clamps to 100%', () => {
  const now = at('2027-08-20T00:00:00.000Z')
  const p = cycleProgress('2027-08-01T00:00:00.000Z', '2027-08-31T00:00:00.000Z', now)
  assert.equal(p.totalDays, 30)
  assert.equal(p.day, 20)
  const over = cycleProgress('2027-08-01T00:00:00.000Z', '2027-08-10T00:00:00.000Z', now)
  assert.equal(over.pct, 100)
  assert.equal(over.day, over.totalDays)
})

// The label is the day the anchor falls on, morning included, and the bar is
// the time passed. Rounding the days passed read "Day 1" on the second
// morning, and the bar read 100% through the whole last day.
test('cycleProgress counts the day it is in the morning, and the bar is the time passed', () => {
  const start = '2026-12-13T00:00:00.000Z'
  const end = '2027-01-01T00:00:00.000Z'
  const first = cycleProgress(start, end, at('2026-12-13T06:00:00.000Z'))
  assert.equal(first.day, 1)
  const second = cycleProgress(start, end, at('2026-12-14T06:47:00.000Z'))
  assert.equal(second.day, 2)
  assert.equal(second.totalDays, 19)
  assert.equal(second.pct.toFixed(1), '6.8')
  const last = cycleProgress(start, end, at('2026-12-31T23:00:00.000Z'))
  assert.equal(last.day, 19)
  assert.ok(last.pct < 100)
})

// A period with a daylight-saving change in it (New York, 14 March 2027) has
// a 23-hour day. The count stays right but for the hour after each midnight.
test('cycleProgress across a daylight-saving change', () => {
  const start = '2027-03-01T05:00:00.000Z' // 00:00 EST
  const end = '2027-04-01T04:00:00.000Z' // 00:00 EDT
  assert.equal(cycleProgress(start, end, at('2027-03-20T16:00:00.000Z')).day, 20) // noon EDT
  assert.equal(cycleProgress(start, end, at('2027-03-20T04:30:00.000Z')).day, 19) // 00:30 EDT, the hour
  assert.equal(cycleProgress(start, end, at('2027-03-31T16:00:00.000Z')).totalDays, 31)
})

test('rollingWindow includes the anchor instant (to is exclusive on the server)', () => {
  // The server keeps `timestamp < to`, so `to` must be past the anchor or the
  // 30d window misses an event stamped at the anchor.
  const now = at('2026-11-15T23:00:00.000Z')
  const w = rollingWindow(30, now)
  const event = Date.parse('2026-11-15T23:00:00.000Z')
  assert.ok(event < Date.parse(w.to), 'an event stamped at the anchor is inside the window')
  assert.ok(event >= Date.parse(w.from))
  assert.equal(w.to, '2026-11-15T23:00:00.001Z')
  assert.equal(w.from, '2026-10-16T23:00:00.000Z')
})

test('wallClockNow() is real time', () => {
  const before = Date.now()
  const now = wallClockNow()
  assert.ok(now >= before && now <= Date.now())
})

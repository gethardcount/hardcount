// The Activity card's Cycle header shows the same inclusive period as the
// Upcoming card above it (current_billing_period_display), not the exclusive
// end boundary. Explicit rolling windows are left to the caller.
import { test } from 'vitest'
import assert from 'node:assert/strict'
import { activityCyclePeriodLabel, activityTotalLabel, usageNote, USAGE_CYCLE_NOTE, USAGE_ESTIMATE_NOTE } from '../src/lib/activityPeriod.ts'

test('Cycle preset reads Oct 1 – Oct 31, not → Nov 1', () => {
  const period = { from: '2026-10-01T00:00:00Z', to: '2026-11-01T00:00:00Z', source: 'current_billing_cycle' }
  assert.equal(activityCyclePeriodLabel(period, 'UTC'), 'Oct 1, 2026 – Oct 31, 2026')
})

test('Cycle preset is read in the given (org) timezone', () => {
  // New York period Oct 1 00:00 EDT → Nov 1 00:00 EDT.
  const period = { from: '2026-10-01T04:00:00Z', to: '2026-11-01T04:00:00Z', source: 'current_billing_cycle' }
  assert.equal(activityCyclePeriodLabel(period, 'America/New_York'), 'Oct 1, 2026 – Oct 31, 2026')
})

test('explicit windows are not rewritten', () => {
  const period = { from: '2026-09-16T12:00:00Z', to: '2026-10-16T12:00:00.001Z', source: 'explicit' }
  assert.equal(activityCyclePeriodLabel(period, 'UTC'), null)
})

// A chosen window (7d, 30d, 90d, or the margin card's windows) counts every
// plan in it, at each plan's latest prices (ADR-130 §10), so the page says it
// is an estimate of all the usage. The cycle is the current plan's period,
// and says so: a plan that ended this period is not in it.
test('a chosen window says it counts every plan; the cycle says it is the current plan', () => {
  assert.equal(usageNote({ source: 'explicit' }), USAGE_ESTIMATE_NOTE)
  assert.equal(usageNote({ source: 'current_billing_cycle' }), USAGE_CYCLE_NOTE)
  assert.equal(USAGE_ESTIMATE_NOTE, "Estimate of each plan's usage in this window, including a plan that ended in it, at its latest period's prices. Past invoices may differ.")
  assert.equal(USAGE_CYCLE_NOTE, 'What the current plan bills for this period so far.')
})

// The Cycle figure is this period's usage, which no invoice has billed yet:
// it is never called billed. A chosen window is usage priced at today's prices.
test('the Activity total says usage, never billed', () => {
  assert.equal(activityTotalLabel({ source: 'current_billing_cycle' }), 'Usage this period')
  assert.equal(activityTotalLabel({ source: 'explicit' }), 'Usage in this window')
})

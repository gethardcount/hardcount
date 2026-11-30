// The customer page shows the credit left after this period's usage, from the
// live read, with the balance and the usage not invoiced yet beside it. When
// the live read fails it shows the balance and says the usage wasn't read.
import { test } from 'vitest'
import assert from 'node:assert/strict'
import { creditFigure, LIVE_UNREAD } from '../src/lib/liveCredit.ts'

const live = { customer_id: 'hc_cus_1', computed_at: '2026-11-30T09:00:00Z', balances: [{ currency: 'USD', balance_cents: 5000, unbilled_usage_cents: 1680, estimated_remaining_cents: 3320 }] }
const settled = { data: [{ currency: 'USD', balance_cents: 5000 }] }

test('the live read gives what is left, with the balance and the usage beside it', () => {
  assert.deepEqual(creditFigure({ live, settled, liveFailed: false }), {
    label: 'Credit left',
    figures: [{ currency: 'USD', cents: 3320, line: 'Balance $50.00 · Usage not invoiced $16.80' }],
    note: null,
  })
})

test('what is left stops at zero, and the line shows how far past it', () => {
  const over = { ...live, balances: [{ currency: 'USD', balance_cents: 1000, unbilled_usage_cents: 1680, estimated_remaining_cents: 0 }] }
  assert.deepEqual(creditFigure({ live: over, settled, liveFailed: false })?.figures, [
    { currency: 'USD', cents: 0, line: 'Balance $10.00 · Usage not invoiced $16.80' },
  ])
})

test('a failed live read shows the balance and says the usage was not read', () => {
  assert.deepEqual(creditFigure({ live: undefined, settled, liveFailed: true }), {
    label: 'Credit balance',
    figures: [{ currency: 'USD', cents: 5000, line: null }],
    note: LIVE_UNREAD,
  })
  assert.equal(LIVE_UNREAD, "Couldn't read this period's usage, so this is the balance before it.")
})

test('nothing is shown while a read is still loading', () => {
  assert.equal(creditFigure({ live: undefined, settled, liveFailed: false }), null)
  assert.equal(creditFigure({ live: undefined, settled: undefined, liveFailed: true }), null)
})

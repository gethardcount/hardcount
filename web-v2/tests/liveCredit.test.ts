// The customer page shows the credit left, from the live read, with its parts
// beside it and how far past zero the customer has gone. When the live read
// fails it shows the balance and says the usage wasn't read.
import { test } from 'vitest'
import assert from 'node:assert/strict'
import { creditFigure, LIVE_UNREAD } from '../src/lib/liveCredit.ts'

const live = { customer_id: 'hc_cus_1', computed_at: '2026-11-30T09:00:00Z', balances: [{ currency: 'USD', balance_cents: 5000, waiting_for_credit_cents: 0, unbilled_usage_cents: 1680, estimated_remaining_cents: 3320, past_zero_cents: 0 }] }
const settled = { data: [{ currency: 'USD', balance_cents: 5000 }] }

test('the live read gives what is left, with the balance and the usage beside it', () => {
  assert.deepEqual(creditFigure({ live, settled, liveFailed: false }), {
    label: 'Credit left',
    figures: [{ currency: 'USD', cents: 3320, line: 'Balance $50.00 · Usage not invoiced $16.80', pastZero: null }],
    note: null,
  })
})

test('what is left stops at zero; an invoice waiting for credit and past zero show beside it', () => {
  const over = { ...live, balances: [{ currency: 'USD', balance_cents: 1000, waiting_for_credit_cents: 200, unbilled_usage_cents: 1680, estimated_remaining_cents: 0, past_zero_cents: 880 }] }
  assert.deepEqual(creditFigure({ live: over, settled, liveFailed: false })?.figures, [{
    currency: 'USD',
    cents: 0,
    line: 'Balance $10.00 · Waiting for credit $2.00 · Usage not invoiced $16.80',
    pastZero: '$8.80 past zero. Their next credit purchase pays it first.',
  }])
})

test('a failed live read shows the balance and says the usage was not read', () => {
  assert.deepEqual(creditFigure({ live: undefined, settled, liveFailed: true }), {
    label: 'Credit balance',
    figures: [{ currency: 'USD', cents: 5000, line: null, pastZero: null }],
    note: LIVE_UNREAD,
  })
  assert.equal(LIVE_UNREAD, "Couldn't read this period's usage, so this is the balance before it and before invoices waiting for credit.")
})

test('nothing is shown while a read is still loading', () => {
  assert.equal(creditFigure({ live: undefined, settled, liveFailed: false }), null)
  assert.equal(creditFigure({ live: undefined, settled: undefined, liveFailed: true }), null)
})

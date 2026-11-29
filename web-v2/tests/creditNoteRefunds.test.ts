// A credit note's card refund on the Credit notes page and the invoice page:
// which buttons it offers, what the mark says, and how a note reads after.
import { test } from 'vitest'
import assert from 'node:assert/strict'
import {
  adjustmentNotes,
  canMarkReturnedAnotherWay,
  creditNoteChannelLabel,
  markConfirm,
  markOutcome,
  retryRefundOutcome,
  retryRefundShown,
  returnedAnotherWayBadge,
} from '../src/lib/creditNoteRefunds.ts'

const NOW = Date.parse('2026-11-29T12:00:00Z')
const note = (over: Record<string, unknown> = {}) => ({
  status: 'issued', credit_note_number: 'CN-0007', currency: 'USD', total_cents: 5400, refund_amount_cents: 5400,
  credit_amount_cents: 0, out_of_band_amount_cents: 0, refund_status: 'failed', issued_at: '2026-11-29T11:00:00Z',
  created_at: '2026-11-29T11:00:00Z', ...over,
})

// The server retries a refund whose result was never recorded (unknown).
test('Retry refund shows for a failed, pending, unknown or unconfirmed card refund', () => {
  for (const refund_status of ['failed', 'pending', 'unknown']) {
    assert.equal(retryRefundShown(note({ refund_status }), NOW), true, refund_status)
  }
  assert.equal(retryRefundShown(note({ refund_status: 'none', issued_at: '2026-11-29T10:00:00Z' }), NOW), true, 'unconfirmed after an hour')
  assert.equal(retryRefundShown(note({ refund_status: 'none' }), NOW), false, 'under an hour old')
  assert.equal(retryRefundShown(note({ refund_status: 'succeeded' }), NOW), false)
  assert.equal(retryRefundShown(note({ status: 'draft' }), NOW), false)
})

test('only a failed card refund can be marked as returned another way', () => {
  assert.equal(canMarkReturnedAnotherWay(note()), true)
  for (const refund_status of ['pending', 'unknown', 'succeeded', 'none']) {
    assert.equal(canMarkReturnedAnotherWay(note({ refund_status })), false, refund_status)
  }
})

test('the mark asks first, and its toast reads the answer', () => {
  assert.deepEqual(markConfirm(note()), {
    title: 'Mark $54.00 as returned another way?',
    lines: [
      "Use this once you have paid the customer back outside Stripe, or once the customer's bank returned the money in a dispute you lost.",
      'Hardcount stops trying the card and records $54.00 as returned another way on CN-0007.',
      "This can't be undone.",
    ],
    action: 'Mark as returned another way',
  })
  assert.deepEqual(markOutcome(note({ refund_amount_cents: 0, out_of_band_amount_cents: 5400, refund_status: 'none' })), {
    tone: 'success', title: 'Marked as returned another way', description: 'CN-0007 records $54.00 as returned another way.',
  })
})

test('a marked note reads "returned another way"', () => {
  assert.equal(returnedAnotherWayBadge(note({ returned_another_way_at: '2026-11-29T11:30:00Z' })), 'returned another way')
  assert.equal(returnedAnotherWayBadge(note()), null)
  assert.equal(creditNoteChannelLabel(note({ refund_amount_cents: 4000, out_of_band_amount_cents: 1400 })), 'refund + returned another way')
  assert.equal(creditNoteChannelLabel(note({ refund_amount_cents: 0, credit_amount_cents: 5400 })), 'credit')
  assert.equal(creditNoteChannelLabel(note({ refund_amount_cents: 0 })), 'applied to invoice')
})

// A note whose only leg is a card refund that failed is listed too, so its
// buttons are on the invoice page.
test('post-payment adjustments list settled notes and a failed card refund', () => {
  const notes = [
    note({ credit_note_number: 'CN-1', refund_status: 'failed' }),
    note({ credit_note_number: 'CN-2', refund_status: 'pending' }),
    note({ credit_note_number: 'CN-3', refund_status: 'succeeded' }),
    note({ credit_note_number: 'CN-4', refund_amount_cents: 0, out_of_band_amount_cents: 5400, refund_status: 'none' }),
  ]
  assert.deepEqual(adjustmentNotes(notes).map(n => n.credit_note_number), ['CN-1', 'CN-3', 'CN-4'])
})

// Retry refund's toast reads the note it answers with.
test('the retry toast says how the card refund stands', () => {
  assert.deepEqual(retryRefundOutcome(note({ refund_status: 'succeeded' })), { tone: 'success', title: 'Refunded $54.00' })
  assert.deepEqual(retryRefundOutcome(note({ refund_status: 'pending' })), {
    tone: 'info', title: 'Refund on its way', description: 'The card refund of $54.00 is with Stripe.',
  })
})

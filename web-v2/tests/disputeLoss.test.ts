// "Record the loss" on a top-up's lost dispute whose credit note is not
// written yet: it asks first, and its toast reads the note the server wrote.
import { test } from 'vitest'
import assert from 'node:assert/strict'
import { RECORD_LOSS_CONFIRM, recordLossOutcome } from '../src/lib/disputeLoss.ts'

// The server writes the money the bank took back that no credit note holds
// yet, which can be less than the dispute, so the confirm names no amount.
test('Record the loss asks first, naming no amount', () => {
  assert.deepEqual(RECORD_LOSS_CONFIRM, {
    title: 'Record the lost dispute?',
    body: "Hardcount writes a credit note for the money the customer's bank took back that no credit note holds yet, and takes back the unused credit that money paid for. Nothing is sent to the card.",
    action: 'Record the loss',
  })
})

test('the toast reads the note the server wrote', () => {
  assert.deepEqual(recordLossOutcome({ credit_note_number: 'CN-0008', total_cents: 6000, currency: 'USD' }), {
    tone: 'success', title: 'Loss recorded', description: "CN-0008 records $60.00 as returned by the customer's bank.",
  })
})

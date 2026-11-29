// "Record the loss" on a top-up's lost dispute whose credit note is not
// written yet: it asks first, and its toast reads the note the server wrote.
import { test } from 'vitest'
import assert from 'node:assert/strict'
import { recordLossConfirm, recordLossOutcome } from '../src/lib/disputeLoss.ts'

test('Record the loss asks first, naming what the note records', () => {
  assert.deepEqual(recordLossConfirm({ amount_cents: 9000, currency: 'usd' }), {
    title: 'Record the loss of $90.00?',
    body: "Hardcount writes a credit note for $90.00 as returned by the customer's bank, and takes back the unused credit that money paid for. Nothing is sent to the card.",
    action: 'Record the loss',
  })
})

test('the toast reads the note the server wrote', () => {
  assert.deepEqual(recordLossOutcome({ credit_note_number: 'CN-0008', total_cents: 6000, currency: 'USD' }), {
    tone: 'success', title: 'Loss recorded', description: "CN-0008 records $60.00 as returned by the customer's bank.",
  })
})

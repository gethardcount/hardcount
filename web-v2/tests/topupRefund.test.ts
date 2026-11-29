// The "Refund unused credit" dialog on a paid top-up shows only what the
// server's preview says, and sends relief the preview's own split. Its toast
// is decided from the credit note relief answers with.
import { test } from 'vitest'
import assert from 'node:assert/strict'
import {
  KEPT_BACK_LINE,
  REFUND_UNKNOWN,
  movesToAll,
  partAmountSettled,
  previewRefusal,
  refundButtonLabel,
  REFUND_ENDED,
  REFUND_UNANSWERED,
  REFUND_VALUES_DIFFER,
  keepRefundKey,
  refundFailure,
  refundLine,
  refundChoiceStep,
  refundOutcome,
  reliefRequest,
  takesAllLine,
  unusedCreditLine,
  whereItGoes,
} from '../src/lib/topupRefund.ts'
import type { TopupRefundPreview } from '../src/lib/gen/schemas/topupRefundPreview.ts'
import { newRetryKeys } from '../src/lib/retryKeys.ts'

// $90.00 paid for $100.00 of credit, $60.00 of it unused, all of it to the card.
const preview = (over: Partial<TopupRefundPreview> = {}): TopupRefundPreview => ({
  currency: 'USD', unused_credit_cents: 6000, refund_cents: 5400, takes_all: false, room_cents: 9000,
  card_cents: 9000, paid_by_card: true, refund_amount_cents: 5400, out_of_band_amount_cents: 0,
  already_returned_cents: 0, ...over,
})

test('the first lines say what the customer can still spend, with usage kept back', () => {
  assert.equal(unusedCreditLine('Acme Ltd', preview()), 'Acme Ltd can still spend $60.00 of the credit this top-up bought.')
  assert.equal(KEPT_BACK_LINE, 'Usage so far this period is kept back.')
})

// The cash and the credit can differ for a discount or for money already
// returned on the payment, so the line gives both figures and no cause.
test('the refund line gives the cash and, when it differs, the credit it takes back', () => {
  assert.equal(refundLine(preview(), 'all', 0), 'Refund: $54.00 for $60.00 of credit.')
  assert.equal(refundLine(preview({ unused_credit_cents: 5400 }), 'all', 0), 'Refund: $54.00')
  assert.equal(refundLine(preview({ refund_cents: 2700, refund_amount_cents: 2700 }), 'part', 3000), 'Refund: $27.00 for $30.00 of credit.')
  assert.equal(refundLine(preview({ refund_cents: 3000, refund_amount_cents: 3000 }), 'part', 3000), 'Refund: $30.00')
  assert.equal(refundButtonLabel(preview()), 'Refund $54.00')
})

test('where the money goes follows the preview’s split', () => {
  assert.deepEqual(whereItGoes(preview()), ["To the customer's card: $54.00."])
  assert.deepEqual(whereItGoes(preview({ card_cents: 4000, refund_amount_cents: 4000, out_of_band_amount_cents: 1400 })),
    ["To the customer's card: $40.00. Pay the other $14.00 back yourself: Hardcount records it as returned another way."])
  // After a lost dispute the card takes nothing.
  assert.deepEqual(whereItGoes(preview({ card_cents: 0, refund_amount_cents: 0, out_of_band_amount_cents: 5400 })),
    ["The card can't take any more, so pay the customer back yourself. Hardcount records $54.00 as returned another way."])
  assert.deepEqual(whereItGoes(preview({ paid_by_card: false, card_cents: 0, refund_amount_cents: 0, out_of_band_amount_cents: 5400 })),
    ['This top-up was paid outside Stripe, so pay the customer back yourself. Hardcount records $54.00 as returned another way.'])
  assert.deepEqual(whereItGoes(preview({ already_returned_cents: 3600 })),
    ["To the customer's card: $54.00.", 'Already returned on this payment: $36.00.'])
})

// The server refuses a part that returns the last of the payment ("send
// retire_all"); the dialog moves to All of it and says why instead.
test('a part that takes all moves the choice to All of it, never showing the server’s refusal', () => {
  const lastOfIt = preview({ takes_all: true, refund_cents: 4000, refund_amount_cents: 0, refused: { code: 'validation_error', message: 'This refund returns the last of the payment, so it takes all $60.00 of unused credit; send retire_all.' } })
  assert.equal(movesToAll(lastOfIt, 'part'), true)
  assert.equal(previewRefusal(lastOfIt, 'part'), null)
  assert.equal(movesToAll(preview({ takes_all: true }), 'all'), false)
  assert.equal(takesAllLine(lastOfIt), 'This refund returns the last of the payment, so it takes all $60.00 of unused credit.')
})

// Once a part moves to All of it, the amount is cleared, so Part can be
// chosen again with an empty field; why it moved stays until a new amount.
test('after a part moves to All of it, Part can be chosen again with an empty amount', () => {
  const lastOfIt = preview({ takes_all: true, refund_cents: 6300, refused: { code: 'validation_error', message: 'send retire_all.' } })
  let s = refundChoiceStep({ choice: 'part', partInput: '70', movedToAll: false }, { type: 'partPreview', preview: lastOfIt })
  assert.deepEqual(s, { choice: 'all', partInput: '', movedToAll: true })
  s = refundChoiceStep(s, { type: 'choose', choice: 'part' })
  assert.deepEqual(s, { choice: 'part', partInput: '', movedToAll: true })
  // A preview that arrives for All of it moves nothing.
  assert.deepEqual(refundChoiceStep(s, { type: 'partPreview', preview: preview() }), s)
  s = refundChoiceStep(s, { type: 'type', partInput: '3' })
  assert.deepEqual(s, { choice: 'part', partInput: '3', movedToAll: false })
})

// The figures follow the amount after a pause, so Refund waits until they
// are for the amount the field shows.
test('Refund waits until the preview is for the amount typed', () => {
  assert.equal(partAmountSettled('part', '300', '30'), false)
  assert.equal(partAmountSettled('part', ' 300 ', '300'), true)
  assert.equal(partAmountSettled('all', '300', '30'), true)
})

test('a refusal of the whole refund fills the dialog; a refusal of a part goes under its field', () => {
  const disputed = preview({ refused: { code: 'payment_disputed', message: "The customer's bank is disputing this payment." } })
  assert.deepEqual(previewRefusal(disputed, 'all'), { place: 'dialog', message: "The customer's bank is disputing this payment." })
  const tooMuch = preview({ refused: { code: 'validation_error', message: 'Only $60.00 of the $80.00 of credit asked for is unused.' } })
  assert.deepEqual(previewRefusal(tooMuch, 'part'), { place: 'field', message: 'Only $60.00 of the $80.00 of credit asked for is unused.' })
  assert.equal(previewRefusal(preview(), 'all'), null)
})

test('relief is sent the preview’s own split, with retire_all or retire_cents', () => {
  const p = preview({ refund_amount_cents: 4000, out_of_band_amount_cents: 1400 })
  assert.deepEqual(reliefRequest('hc_inv_1', 'all', 0, p), {
    invoice_id: 'hc_inv_1',
    commit_relief: { retire_all: true, refund_amount_cents: 4000, out_of_band_amount_cents: 1400 },
  })
  assert.deepEqual(reliefRequest('hc_inv_1', 'part', 3000, p), {
    invoice_id: 'hc_inv_1',
    commit_relief: { retire_cents: 3000, refund_amount_cents: 4000, out_of_band_amount_cents: 1400 },
  })
})

const note = (over: Record<string, unknown> = {}) => ({
  credit_note_number: 'CN-0007', currency: 'USD', refund_amount_cents: 5400, out_of_band_amount_cents: 0,
  refund_status: 'pending', commit_retired_cents: 6000, ...over,
})

test('the toast says what relief did, read from its credit note', () => {
  assert.deepEqual(refundOutcome(note()), {
    tone: 'info', title: 'Refund on its way', description: '$60.00 of credit taken back on CN-0007. The card refund of $54.00 is with Stripe.',
  })
  assert.deepEqual(refundOutcome(note({ refund_status: 'succeeded' })), {
    tone: 'success', title: 'Refunded $54.00', description: '$60.00 of credit taken back on CN-0007.',
  })
  assert.deepEqual(refundOutcome(note({ refund_amount_cents: 0, out_of_band_amount_cents: 5400, refund_status: 'none' })), {
    tone: 'success', title: 'Refund recorded', description: 'CN-0007 records $54.00 as returned another way and takes back $60.00 of credit.',
  })
  // Part to the card, the rest returned another way.
  assert.equal(refundOutcome(note({ refund_amount_cents: 4000, out_of_band_amount_cents: 1400, refund_status: 'succeeded' })).description,
    '$60.00 of credit taken back on CN-0007. $14.00 is recorded as returned another way.')
  assert.deepEqual(refundOutcome(note({ refund_status: 'failed' })), {
    tone: 'warning', title: 'Card refund failed',
    description: '$60.00 of credit taken back on CN-0007. The card refund of $54.00 failed: retry it, or mark it as returned another way, on the credit note.',
  })
})

test('a lost answer reads as a result unknown, and a refusal as the server’s sentence', () => {
  const lost = Object.assign(new Error('Failed to fetch'), { status: 0, method: 'POST' })
  assert.deepEqual(refundFailure(lost, false), { unknown: true, settles: false, message: REFUND_UNKNOWN })
  assert.equal(REFUND_UNKNOWN, "We didn't hear back. Check the credit notes before trying again: the refund may have gone through.")
  const refused = Object.assign(new Error('This top-up has no unused credit: it is used, expired or already refunded.'), { status: 409, method: 'POST', code: 'invalid_state' })
  assert.deepEqual(refundFailure(refused, false), { unknown: false, settles: true, message: 'This top-up has no unused credit: it is used, expired or already refunded.' })
})

// The page keeps the refund's key per invoice (lib/retryKeys), as Issue credit
// note does: a try after a result unknown, also after closing and reopening the
// dialog, sends the same key; an answer that settles drops it.
test('the refund key outlives the dialog after a result unknown, and an answer that settles drops it', () => {
  const keys = newRetryKeys()
  const first = keys.keyFor('hc_inv_1')
  const lost = Object.assign(new Error('Failed to fetch'), { status: 0, method: 'POST' })
  keepRefundKey(keys, 'hc_inv_1', refundFailure(lost, keys.unknown('hc_inv_1')))
  // Closed and opened again: the same key.
  assert.equal(keys.keyFor('hc_inv_1'), first)
  assert.equal(keys.unknown('hc_inv_1'), true)
  const refused = Object.assign(new Error('This top-up has no unused credit.'), { status: 409, method: 'POST', code: 'invalid_state' })
  keepRefundKey(keys, 'hc_inv_1', refundFailure(refused, keys.unknown('hc_inv_1')))
  assert.notEqual(keys.keyFor('hc_inv_1'), first)
})

test('what a kept key\'s other answers say about a refund', () => {
  const differ = Object.assign(new Error('Keys are for one request.'), { status: 422, method: 'POST', code: 'idempotency_error' })
  assert.deepEqual(refundFailure(differ, true), { unknown: false, settles: true, message: REFUND_VALUES_DIFFER })
  assert.equal(REFUND_VALUES_DIFFER, 'The figures changed since the first try. Check the credit notes: if the first refund is there, close this; if not, refund again.')
  const ended = Object.assign(new Error('the first try has not ended'), { status: 409, method: 'POST', code: 'conflict_idempotency_unresolved' })
  assert.deepEqual(refundFailure(ended, true), { unknown: true, settles: true, message: REFUND_ENDED })
  assert.match(REFUND_ENDED, /the next try is a new refund/)
})

// While the first try under the kept key still runs, the server answers 409
// conflict_idempotency at once. The refund may still go out, so the key is
// kept for the next try, and the dialog says to refund again in a moment.
test('a refund still running under the kept key keeps the key and says to try again in a moment', () => {
  const keys = newRetryKeys()
  const first = keys.keyFor('hc_inv_1')
  const running = Object.assign(new Error('A request with this Idempotency-Key is still running. Retry in a moment with the same key.'), { status: 409, method: 'POST', code: 'conflict_idempotency' })
  const f = refundFailure(running, keys.unknown('hc_inv_1'))
  assert.deepEqual(f, { unknown: true, settles: false, message: REFUND_UNANSWERED })
  keepRefundKey(keys, 'hc_inv_1', f)
  assert.equal(keys.keyFor('hc_inv_1'), first)
  assert.match(REFUND_UNANSWERED, /hasn't answered yet.*in a moment/)
})

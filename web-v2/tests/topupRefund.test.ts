// The "Refund unused credit" dialog on a paid top-up shows only what the
// server's preview says, and sends the refund the preview's own split. Its
// toast is decided from the credit note the refund answers with. Only a paid
// top-up offers it.
import { test } from 'vitest'
import assert from 'node:assert/strict'
import {
  KEPT_BACK_LINE,
  canRefundUnusedCredit,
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
  takesAllLine,
  unusedCreditLine,
  unusedCreditRefundRequest,
  whereItGoes,
} from '../src/lib/topupRefund.ts'
import type { UnusedCreditRefundPreview } from '../src/lib/gen/schemas/unusedCreditRefundPreview.ts'
import { newRetryKeys } from '../src/lib/retryKeys.ts'
import { errorSentence } from '../src/lib/errorCopy.ts'

// $90.00 paid for $100.00 of credit, $60.00 of it unused, all of it to the card.
const preview = (over: Partial<UnusedCreditRefundPreview> = {}): UnusedCreditRefundPreview => ({
  currency: 'USD', unused_credit_cents: 6000, refund_cents: 5400, takes_all: false, room_cents: 9000,
  card_cents: 9000, paid_by_card: true, refund_amount_cents: 5400, out_of_band_amount_cents: 0,
  already_returned_cents: 0, ...over,
})

test('only a paid top-up refunds its unused credit', () => {
  assert.equal(canRefundUnusedCredit({ status: 'paid', billing_reason: 'topup' }), true)
  assert.equal(canRefundUnusedCredit({ status: 'draft', billing_reason: 'topup' }), false)
  assert.equal(canRefundUnusedCredit({ status: 'paid', billing_reason: 'manual' }), false)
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
// all_unused_credit"); the dialog moves to All of it and says why instead.
test('a part that takes all moves the choice to All of it, never showing the server’s refusal', () => {
  const lastOfIt = preview({ takes_all: true, refund_cents: 4000, refund_amount_cents: 0, refused: { code: 'validation_error', message: 'This refund returns the last of the payment, so it takes all $60.00 of unused credit; send all_unused_credit.' } })
  assert.equal(movesToAll(lastOfIt, 'part'), true)
  assert.equal(previewRefusal(lastOfIt, 'part'), null)
  assert.equal(movesToAll(preview({ takes_all: true }), 'all'), false)
  assert.equal(takesAllLine(lastOfIt), 'This refund returns the last of the payment, so it takes all $60.00 of unused credit.')
})

// Once a part moves to All of it, the amount is cleared, so Part can be
// chosen again with an empty field; why it moved stays until a new amount.
test('after a part moves to All of it, Part can be chosen again with an empty amount', () => {
  const lastOfIt = preview({ takes_all: true, refund_cents: 6300, refused: { code: 'validation_error', message: 'send all_unused_credit.' } })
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

test('the refund is sent the preview’s own split, with all_unused_credit or credit_cents', () => {
  const p = preview({ refund_amount_cents: 4000, out_of_band_amount_cents: 1400 })
  assert.deepEqual(unusedCreditRefundRequest('all', 0, p), { all_unused_credit: true, refund_amount_cents: 4000, out_of_band_amount_cents: 1400 })
  assert.deepEqual(unusedCreditRefundRequest('part', 3000, p), { credit_cents: 3000, refund_amount_cents: 4000, out_of_band_amount_cents: 1400 })
})

const note = (over: Record<string, unknown> = {}) => ({
  credit_note_number: 'CN-0007', currency: 'USD', refund_amount_cents: 5400, out_of_band_amount_cents: 0,
  refund_status: 'pending', credit_taken_back_cents: 6000, ...over,
})

test('the toast says what the refund did, read from its credit note', () => {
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

// An API error as lib/api throws it, for the refund's request. replayed: the
// answer is the stored answer of an earlier try under the same key (the
// server's Idempotent-Replayed header).
function apiError(message: string, status: number, code?: string, replayed?: boolean): Error {
  return Object.assign(new Error(message), { status, code, method: 'POST', replayed })
}

// The refund can start a card refund. A try whose answer does not settle it
// may have made the refund, so the dialog says the result is unknown and the
// next try sends the same Idempotency-Key: the server then returns that
// refund instead of making a second one.
test('a try that may have made the refund reads as unknown, so the next try keeps its key', () => {
  const unknown: [string, unknown][] = [
    ['no answer', apiError('Failed to fetch', 0, 'network')],
    ['no answer in 40 seconds', apiError('No response from the server within 40 seconds.', 0, 'timeout')],
    ['a proxy 502 with no body', apiError('Bad Gateway', 502)],
    ['a server fault', apiError('an internal error occurred', 500, 'internal_error')],
    ['an error from the page, not the API', new TypeError('network error')],
  ]
  for (const [name, err] of unknown) {
    for (const earlierUnknown of [false, true]) {
      assert.deepEqual(refundFailure(err, earlierUnknown), { unknown: true, settles: false, message: REFUND_UNKNOWN }, name)
    }
  }
  assert.equal(REFUND_UNKNOWN, "We didn't hear back. Check the credit notes before trying again: the refund may have gone through.")
})

// The server gives these answers before it reads the key: the session check
// (401), the cross-site check (403), the rate limit (429), and a service
// that is unavailable (503), such as a failed reservation of the key. They
// say nothing about an earlier try under the key, so the key is kept.
// Dropping it would let the next try refund twice.
test('a refusal before the server reads the key keeps the key, and says unknown only after an unknown try', () => {
  const beforeTheKey: [string, Error][] = [
    ['the session check', apiError('missing credentials — sign in at /login or send Authorization: Bearer hc_secret_...', 401, 'unauthorized')],
    ['the cross-site check', apiError('cross-site request blocked', 403, 'forbidden')],
    ['the rate limit', apiError('too many requests — please retry after the rate limit resets', 429, 'rate_limited')],
    ['a failed reservation of the key', apiError('could not record the idempotency key — retry the request with the same key', 503, 'idempotency_unavailable')],
  ]
  for (const [name, err] of beforeTheKey) {
    assert.deepEqual(refundFailure(err, true), { unknown: true, settles: false, message: REFUND_UNKNOWN }, `${name}, after an unknown try`)
    assert.deepEqual(refundFailure(err, false), { unknown: false, settles: false, message: errorSentence(err) }, `${name}, on a first try`)
  }
})

test('a refusal is a known failure in the server’s sentence, and the next try is a new refund', () => {
  const refusals: [Error, string][] = [
    [apiError('This top-up has no unused credit: it is used, expired or already refunded.', 409, 'invalid_state'), 'This top-up has no unused credit: it is used, expired or already refunded.'],
    [apiError('reason is required', 422, 'validation_error'), 'Reason is required.'],
    [apiError('unknown field "refund"', 400, 'invalid_request'), 'Unknown field "refund".'],
    [apiError('invoice could not be found', 404, 'invoice_not_found'), 'Invoice could not be found.'],
    [apiError('Stripe refused the refund: charge already refunded', 502, 'provider_error'), 'Stripe refused the refund: charge already refunded.'],
  ]
  for (const [err, message] of refusals) {
    for (const earlierUnknown of [false, true]) {
      assert.deepEqual(refundFailure(err, earlierUnknown), { unknown: false, settles: true, message }, message)
    }
  }
})

test('other values under a kept key: the figures changed, and the next try is a new refund', () => {
  const differ = apiError('Keys are for one request.', 422, 'idempotency_error')
  assert.deepEqual(refundFailure(differ, true), { unknown: false, settles: true, message: REFUND_VALUES_DIFFER })
  assert.equal(REFUND_VALUES_DIFFER, 'The figures changed since the first try. Check the credit notes: if the first refund is there, close this; if not, refund again.')
})

// The server stores a 5xx under the key and answers every later try with
// that key with it, marked Idempotent-Replayed. The try that got it first has
// ended, so keeping the key would only replay the 5xx for 24 hours. A try the
// server never recorded an answer for (it died during the try) has ended too.
test('a try that ended without saying whether it refunded settles the key, and says to check the credit notes', () => {
  const ended: [string, Error][] = [
    ['a stored server fault', apiError('an internal error occurred', 500, 'internal_error', true)],
    ['a stored timeout', apiError('the request ran past its time limit', 504, 'timeout', true)],
    ['a try the server never finished', apiError('A request with this idempotency key started 6m ago and never recorded an outcome', 409, 'conflict_idempotency_unresolved')],
  ]
  for (const [name, err] of ended) {
    assert.deepEqual(refundFailure(err, true), { unknown: true, settles: true, message: REFUND_ENDED }, name)
  }
  // A stored refusal says what happened, in the server's sentence.
  assert.deepEqual(
    refundFailure(apiError('Stripe refused the refund: charge already refunded', 502, 'provider_error', true), true),
    { unknown: false, settles: true, message: 'Stripe refused the refund: charge already refunded.' },
  )
  assert.match(REFUND_ENDED, /the next try is a new refund/)
})

// The page keeps the refund's key per invoice (lib/retryKeys): a try after a
// result unknown, also after closing and reopening the dialog, sends the same
// key; an answer that settles drops it.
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

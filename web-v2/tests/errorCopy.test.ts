// What an operator reads when a request fails. A toast keeps the caller's
// title ("Failed to attach meter") and puts one sentence under it; before,
// every API error threw the title away and showed a lower-case server
// string plus "Request ID: …", even for a simple validation error.
import { test } from 'vitest'
import assert from 'node:assert/strict'
import {
  classifyError,
  errorRequestId,
  errorSentence,
  errorToast,
  CONCURRENT_CHANGE_MESSAGE,
  NO_ANSWER_MESSAGE,
  NO_ANSWER_TITLE,
  outcomeUnknown,
  rawErrorDetail,
  SESSION_ENDED_MESSAGE,
  UNANSWERED_MESSAGE,
  UNANSWERED_TITLE,
  firstTryUnanswered,
} from '../src/lib/errorCopy.ts'

// Same shape as lib/api's ApiError (the real one pulls in the whole client).
class FakeApiError extends Error {
  status: number
  code?: string
  requestId?: string
  method?: string
  constructor(message: string, status: number, opts: { code?: string; requestId?: string; method?: string } = {}) {
    super(message)
    this.name = 'ApiError'
    this.status = status
    this.code = opts.code
    this.requestId = opts.requestId
    this.method = opts.method
  }
}

test('a refused request or a declined card keeps the caller title and shows the server sentence, without an ID', () => {
  const cases: [FakeApiError, string][] = [
    [new FakeApiError('a payment for this invoice is already in progress', 409, { code: 'invalid_state', requestId: 'req_1' }),
      'A payment for this invoice is already in progress.'],
    [new FakeApiError('Card was declined: Insufficient funds.', 402, { code: 'card_declined', requestId: 'req_8', method: 'POST' }),
      'Card was declined: Insufficient funds.'],
  ]
  for (const [err, description] of cases) {
    assert.deepEqual(errorToast(err, "Couldn't charge"), {
      show: true,
      tone: 'error',
      title: "Couldn't charge",
      description,
      copyId: undefined,
    })
  }
})

test('email not set up: the action title over the server sentence, no Copy ID', () => {
  const err = new FakeApiError("Email isn't set up on this server, so nothing was sent.", 409, { code: 'email_not_configured', requestId: 'req_2' })
  assert.deepEqual(errorToast(err, 'Failed to send setup link'), {
    show: true,
    tone: 'error',
    title: 'Failed to send setup link',
    description: "Email isn't set up on this server, so nothing was sent.",
    copyId: undefined,
  })
})

test('a server fault offers Copy ID and replaces the bare internal-error text', () => {
  const err = new FakeApiError('an internal error occurred', 500, { code: 'internal_error', requestId: 'req_9' })
  const t = errorToast(err, 'Failed to attach meter')
  assert.equal(t.title, 'Failed to attach meter')
  assert.equal(t.copyId, 'req_9')
  assert.match(t.description!, /^Something went wrong on the server/)
  // The raw text is kept for Details.
  assert.equal(rawErrorDetail(err), 'an internal error occurred')
})

test('a coded 5xx keeps its own sentence (it explains something)', () => {
  const err = new FakeApiError('Stripe is unavailable right now', 503, { code: 'stripe_unavailable', requestId: 'req_2' })
  assert.equal(errorSentence(err), 'Stripe is unavailable right now.')
  assert.equal(errorRequestId(err), 'req_2')
})

test('a 401 shows no toast: the session handler signs the operator in again', () => {
  const err = new FakeApiError('missing credentials — sign in at /login or send Authorization: Bearer hc_secret_...', 401)
  assert.equal(classifyError(err), 'session')
  assert.equal(errorToast(err, 'Failed to save').show, false)
  // Wherever it is rendered (a load error), the API-caller text is not.
  assert.equal(errorSentence(err), SESSION_ENDED_MESSAGE)
})

test('no response: network failure and timeout read as connection problems', () => {
  assert.equal(classifyError(new TypeError('Failed to fetch')), 'offline')
  assert.equal(classifyError(new TypeError('Load failed')), 'offline')
  assert.match(errorSentence(new TypeError('NetworkError when attempting to fetch resource.')), /Couldn't reach the server/)
  const timeout = new FakeApiError('Request timed out after 40s — …', 0, { code: 'timeout' })
  assert.match(errorSentence(timeout), /didn't respond in time/)
  assert.equal(errorRequestId(timeout), undefined)
})

test('a generic 404 says why it can be missing; a coded one keeps its words', () => {
  assert.match(errorSentence(new FakeApiError('stripe_credentials could not be found', 404, { code: 'not_found' })), /other mode \(test or live\)/)
  assert.equal(errorSentence(new FakeApiError('no open invoice for this customer', 404, { code: 'invoice_missing' })), 'No open invoice for this customer.')
})

test('rate limit reads as a wait, not as server text', () => {
  assert.equal(errorSentence(new FakeApiError('too many requests — please retry after the rate limit resets', 429)), 'Too many requests. Wait a moment, then try again.')
})

test('without a caller title the sentence is the title', () => {
  const t = errorToast(new FakeApiError('name is required', 422))
  assert.equal(t.title, 'Name is required.')
  assert.equal(t.description, undefined)
})

test('a non-API error keeps the message the page threw', () => {
  assert.equal(errorSentence(new Error('Pick a customer first')), 'Pick a customer first.')
  assert.equal(errorSentence('weird'), 'Something unexpected went wrong. Try again.')
})

// Charge now: a title that claims an outcome is a lie when no answer came
// back. The card may have been charged, so the toast must not say it failed.
test('a change with no response says the result is unknown, not that it failed', () => {
  for (const code of ['timeout', 'network']) {
    const err = new FakeApiError('Request timed out after 40s', 0, { code, method: 'POST' })
    assert.equal(outcomeUnknown(err), true)
    assert.deepEqual(errorToast(err, "Couldn't charge"), {
      show: true,
      tone: 'warning',
      title: NO_ANSWER_TITLE,
      description: NO_ANSWER_MESSAGE,
      copyId: undefined,
    })
  }
})

test('a load with no response stays a connection problem (nothing could have changed)', () => {
  const err = new FakeApiError('Failed to fetch', 0, { code: 'network', method: 'GET' })
  assert.equal(outcomeUnknown(err), false)
  assert.equal(errorToast(err, 'Export failed').title, 'Export failed')
  assert.equal(errorToast(err, 'Export failed').tone, 'error')
  assert.match(errorToast(err, 'Export failed').description!, /Couldn't reach the server/)
})

test('Stripe never answering a charge reads as unknown, with its own sentence and Copy ID', () => {
  const err = new FakeApiError(
    "Stripe didn't confirm whether the charge went through. Hardcount will check with Stripe and update the invoice; don't charge again until it does.",
    502,
    { code: 'payment_outcome_unknown', requestId: 'req_7' },
  )
  const t = errorToast(err, "Couldn't charge")
  assert.equal(t.title, 'Payment result unknown')
  assert.equal(t.tone, 'warning')
  assert.match(t.description!, /didn't confirm whether the charge went through/)
  assert.equal(t.copyId, 'req_7')
})

test('a Stripe refusal keeps the caller title: nothing was charged', () => {
  const err = new FakeApiError('Payment provider rejected the request.', 502, { code: 'provider_error', requestId: 'req_9', method: 'POST' })
  assert.equal(outcomeUnknown(err), false)
  assert.equal(errorToast(err, "Couldn't charge").title, "Couldn't charge")
})

// A bare 5xx says nothing about what became of a change. The proxy answers
// 502 or 504 while the API restarts or runs out of time, and the API's own
// 500 can come after the change was saved. The server stores a 5xx under the
// request's Idempotency-Key for that reason. So the toast must not say
// "Couldn't charge" or "Try again".
test('a change answered by a bare 5xx says the result is unknown, with Copy ID', () => {
  const bare: [number, string | undefined][] = [[502, undefined], [504, undefined], [500, 'internal_error'], [504, 'timeout']]
  for (const [status, code] of bare) {
    const err = new FakeApiError('Bad Gateway', status, { code, requestId: 'req_5', method: 'POST' })
    assert.equal(outcomeUnknown(err), true, `${status} ${code}`)
    assert.deepEqual(errorToast(err, "Couldn't charge"), {
      show: true,
      tone: 'warning',
      title: NO_ANSWER_TITLE,
      description: NO_ANSWER_MESSAGE,
      copyId: 'req_5',
    })
  }
  // The server did answer, so the sentence must not say it didn't.
  assert.doesNotMatch(NO_ANSWER_MESSAGE, /didn't answer/)
})

test('a load answered by a 5xx stays a server error: a read changes nothing', () => {
  const err = new FakeApiError('an internal error occurred', 500, { code: 'internal_error', method: 'GET' })
  assert.equal(outcomeUnknown(err), false)
  assert.equal(errorToast(err, 'Export failed').tone, 'error')
  assert.equal(errorToast(err, 'Export failed').title, 'Export failed')
})

// The server answers 409 conflict_idempotency at once while an earlier try
// under the same key is still running. Nothing failed, and trying again from
// the same dialog sends the same key, so the toast says to wait a moment and
// try again here. A caller title such as "Failed to add line item" would
// invite a new try under a new key.
test('a try turned away because the first has not answered reads as not answered yet, not as a failure', () => {
  const err = new FakeApiError('A request with this Idempotency-Key is still running. Retry in a moment with the same key.', 409, { code: 'conflict_idempotency', requestId: 'req_4', method: 'POST' })
  assert.equal(firstTryUnanswered(err), true)
  assert.equal(outcomeUnknown(err), false)
  assert.equal(errorSentence(err), UNANSWERED_MESSAGE)
  assert.deepEqual(errorToast(err, 'Failed to add line item'), {
    show: true,
    tone: 'warning',
    title: UNANSWERED_TITLE,
    description: UNANSWERED_MESSAGE,
    copyId: undefined,
  })
  assert.equal(errorToast(err).title, UNANSWERED_TITLE)
  assert.doesNotMatch(UNANSWERED_MESSAGE, /idempoten/i)
  // A try that died without an answer has ended: it is not still running.
  assert.equal(firstTryUnanswered(new FakeApiError('never recorded an outcome', 409, { code: 'conflict_idempotency_unresolved', method: 'POST' })), false)
})

// A 409 concurrent_change, such as a customer joining a plan while its
// prices changed from now, tells a person to try again, not to send a request.
test('a request stopped by a change at the same moment says to try again', () => {
  const err = new FakeApiError("the plan's prices changed from now while this request ran; send the request again", 409, { code: 'concurrent_change', method: 'POST' })
  assert.deepEqual(errorToast(err, "Couldn't move the customer"), {
    show: true, tone: 'error', title: "Couldn't move the customer", description: CONCURRENT_CHANGE_MESSAGE, copyId: undefined,
  })
})

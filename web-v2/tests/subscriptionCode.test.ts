// "Put on a plan" asks only for the plan and the billing cycle; the dashboard
// names the subscription after the plan and makes its code from the
// customer's own ID and the plan's code, the next free one if that is taken.
import { test } from 'vitest'
import assert from 'node:assert/strict'
import { ApiError } from '../src/lib/api.ts'
import { afterAnswer, alreadyOnPlanSentence, attemptHeld, chooseSubscriptionCode, firstFreeCode, HELD_ATTEMPT_LINE, isTakenCodeError, newSubscriptionNames } from '../src/lib/subscriptionCode.ts'

const plan = { code: 'ai-api', name: 'AI API' }

test('the name is the plan name, the code the external ID and plan code', () => {
  assert.deepEqual(newSubscriptionNames({ id: 'hc_cus_1', external_id: 'acme' }, plan), { code: 'acme-ai-api', display_name: 'AI API' })
})

test('characters a code cannot hold become one hyphen', () => {
  assert.equal(newSubscriptionNames({ id: 'hc_cus_1', external_id: ' Acme Corp.eu/42 ' }, plan).code, 'Acme-Corp-eu-42-ai-api')
})

test('an external ID with no such character left falls back to the customer ID', () => {
  assert.equal(newSubscriptionNames({ id: 'hc_cus_1', external_id: '日本' }, plan).code, 'hc_cus_1-ai-api')
})

test('a taken code gets the next free number', () => {
  assert.equal(firstFreeCode('acme-ai-api', ['acme-ai-api-x']), 'acme-ai-api')
  assert.equal(firstFreeCode('acme-ai-api', ['acme-ai-api']), 'acme-ai-api-2')
  assert.equal(firstFreeCode('acme-ai-api', ['acme-ai-api', 'acme-ai-api-2']), 'acme-ai-api-3')
})

test('only a 409 already_exists on code is a taken code', () => {
  assert.equal(isTakenCodeError(new ApiError('taken', 409, { code: 'already_exists', field: 'code' })), true)
  assert.equal(isTakenCodeError(new ApiError('archived', 409, { code: 'invalid_state' })), false)
  assert.equal(isTakenCodeError(new Error('network')), false)
})

// A customer already on the plan is not put on it twice: a plan with no
// meters passes the server's overlap check, so a second subscription would
// bill its fee twice. The next free code is only for codes held by canceled
// subscriptions or by another customer (two external IDs can clean to one).
const cus = 'hc_cus_1'
test('a holder that is active and this customer: already on the plan', () => {
  assert.deepEqual(chooseSubscriptionCode('acme-ai-api', [{ code: 'acme-ai-api', customer_id: cus, status: 'active' }], cus), { kind: 'already_on_plan' })
  assert.deepEqual(chooseSubscriptionCode('acme-ai-api', [
    { code: 'acme-ai-api', customer_id: cus, status: 'canceled' },
    { code: 'acme-ai-api-2', customer_id: cus, status: 'active' },
  ], cus), { kind: 'already_on_plan' })
})

test('a holder that is canceled: the next free code', () => {
  assert.deepEqual(chooseSubscriptionCode('acme-ai-api', [{ code: 'acme-ai-api', customer_id: cus, status: 'canceled' }], cus), { kind: 'code', code: 'acme-ai-api-2' })
})

test('a holder that is another customer: the next free code', () => {
  assert.deepEqual(chooseSubscriptionCode('acme-ai-api', [
    { code: 'acme-ai-api', customer_id: 'hc_cus_2', status: 'active' },
    { code: 'acme-ai-api-x', customer_id: cus, status: 'active' },
  ], cus), { kind: 'code', code: 'acme-ai-api-2' })
})

test('the sentence names the customer and the plan', () => {
  assert.equal(alreadyOnPlanSentence('ACME Corp', 'AI API'), 'ACME Corp is already on AI API. Cancel that subscription first, or choose another plan.')
})

// One code and one key per opening: an answer that could not be read keeps
// both, so the next press replays the first answer instead of creating again.
const attempt = { key: 'k1', body: { code: 'acme-ai-api', display_name: 'AI API', customer_id: cus, items: [{ plan_id: 'p' }] } }
test('a lost answer resends the same key and body', () => {
  for (const lost of [new ApiError('no answer', 0, { method: 'POST' }), new ApiError('boom', 500, { method: 'POST' }), new ApiError('still running', 409, { code: 'conflict_idempotency', method: 'POST' })]) {
    const next = afterAnswer({ attempt, blocked: false }, lost)
    assert.equal(next.attempt, attempt)
    assert.equal(next.blocked, false)
  }
})

test('a code taken after the read blocks creating until the dialog reopens', () => {
  assert.deepEqual(afterAnswer({ attempt, blocked: false }, new ApiError('taken', 409, { code: 'already_exists', field: 'code', method: 'POST' })), { attempt: null, blocked: true })
})

test('any other answer that was read starts fresh: a new key and a new read', () => {
  assert.deepEqual(afterAnswer({ attempt, blocked: false }, new ApiError('archived', 409, { code: 'invalid_state', method: 'POST' })), { attempt: null, blocked: false })
})

// While an attempt is held after a lost answer, the form is locked, so a
// press can only resend the first try: it never sends a plan picked after.
test('a held attempt locks the form and says that pressing again checks the first try', () => {
  const lost = afterAnswer({ attempt, blocked: false }, new ApiError('no answer', 0, { method: 'POST' }))
  assert.equal(attemptHeld(lost, false), true)
  assert.equal(attemptHeld(lost, true), false) // the resend is running
  assert.equal(attemptHeld({ attempt: null, blocked: false }, false), false)
  assert.equal(HELD_ATTEMPT_LINE, "The first try may have gone through. Press Put on a plan again to check it: it won't be done twice. Closing starts over.")
})

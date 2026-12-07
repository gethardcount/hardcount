// "Put on a plan" asks only for the plan and the billing cycle; the dashboard
// names the subscription after the plan and makes its code from the
// customer's own ID and the plan's code, the next free one if that is taken.
import { test } from 'vitest'
import assert from 'node:assert/strict'
import { ApiError } from '../src/lib/api.ts'
import { afterAnswer, attemptHeld, firstFreeCode, HELD_ATTEMPT_LINE, newSubscriptionNames } from '../src/lib/subscriptionCode.ts'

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

// One code and one key per opening: an answer that could not be read keeps
// both, so the next press replays the first answer instead of creating again.
const attempt = { key: 'k1', body: { code: 'acme-ai-api', display_name: 'AI API', customer_id: 'hc_cus_1', plan_id: 'p' } }
test('a lost answer resends the same key and body', () => {
  for (const lost of [new ApiError('no answer', 0, { method: 'POST' }), new ApiError('boom', 500, { method: 'POST' }), new ApiError('still running', 409, { code: 'conflict_idempotency', method: 'POST' })]) {
    assert.equal(afterAnswer(attempt, lost), attempt)
  }
})

test('any other answer that was read starts fresh: a new key and a new read', () => {
  for (const read of [
    new ApiError('already has a plan', 409, { code: 'customer_has_plan', method: 'POST' }),
    new ApiError('taken', 409, { code: 'already_exists', field: 'code', method: 'POST' }),
  ]) {
    assert.equal(afterAnswer(attempt, read), null)
  }
})

// While an attempt is held after a lost answer, the form is locked, so a
// press can only resend the first try: it never sends a plan picked after.
test('a held attempt locks the form and says that pressing again checks the first try', () => {
  const lost = afterAnswer(attempt, new ApiError('no answer', 0, { method: 'POST' }))
  assert.equal(attemptHeld(lost, false), true)
  assert.equal(attemptHeld(lost, true), false) // the resend is running
  assert.equal(attemptHeld(null, false), false)
  assert.equal(HELD_ATTEMPT_LINE, "The first try may have gone through. Press Put on a plan again to check it: it won't be done twice. Closing starts over.")
})

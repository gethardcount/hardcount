// "Put on a plan" asks only for the plan and the billing cycle; the dashboard
// names the subscription after the plan and makes its code from the
// customer's own ID and the plan's code, the next free one if that is taken.
import { test } from 'vitest'
import assert from 'node:assert/strict'
import { ApiError } from '../src/lib/api.ts'
import { firstFreeCode, isTakenCodeError, newSubscriptionNames } from '../src/lib/subscriptionCode.ts'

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

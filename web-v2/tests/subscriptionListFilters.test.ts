// The Subscriptions list tabs and the API filter each one sends.
import { test } from 'vitest'
import assert from 'node:assert/strict'
import { SUBSCRIPTION_TABS, subscriptionTabEmptyTitle, subscriptionTabParams } from '../src/lib/subscriptionListFilters.ts'
import { ListSubscriptionsStatus } from '../src/lib/gen/schemas/listSubscriptionsStatus.ts'

test('Billing failing asks for failing billing; a status tab asks for its status', () => {
  assert.deepEqual(subscriptionTabParams('billing_failing'), { billing: 'failing' })
  assert.deepEqual(subscriptionTabParams('active'), { status: 'active' })
  assert.deepEqual(subscriptionTabParams(''), {})
})

test('every tab maps to a filter the API accepts', () => {
  const statuses = new Set<string>(Object.values(ListSubscriptionsStatus))
  for (const tab of SUBSCRIPTION_TABS) {
    const params = subscriptionTabParams(tab.value)
    if (params.status !== undefined) assert.ok(statuses.has(params.status), `${tab.value} sends status=${params.status}`)
    if (params.billing !== undefined) assert.equal(params.billing, 'failing')
  }
})

test('an empty tab says what it filtered for', () => {
  assert.equal(subscriptionTabEmptyTitle('billing_failing'), 'No subscriptions with failing billing')
  assert.equal(subscriptionTabEmptyTitle('canceled'), 'No canceled subscriptions')
})

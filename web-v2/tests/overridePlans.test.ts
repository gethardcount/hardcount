// The override form lists the prices of the customer's own plans first
// (design §4.13: pick a price of one of the customer's plans). Ended
// subscriptions do not count.
import { test } from 'vitest'
import assert from 'node:assert/strict'
import { customerPlanIds, customerPlansFirst } from '../src/lib/overridePlans.ts'

test('the plans of subscriptions that can still bill', () => {
  const ids = customerPlanIds([
    { status: 'active', plan_id: 'pln_a' },
    { status: 'active', plan_id: 'pln_b' },
    { status: 'canceled', plan_id: 'pln_x' },
    { status: 'active' },
  ])
  assert.deepEqual([...ids].sort(), ['pln_a', 'pln_b'])
})

test("the customer's plans come first, each group in its own order", () => {
  const prices = [
    { id: 'p1', plan: 'pln_other' },
    { id: 'p2', plan: 'pln_mine' },
    { id: 'p3', plan: 'pln_other' },
    { id: 'p4', plan: 'pln_mine' },
  ]
  const out = customerPlansFirst(prices, p => p.plan, new Set(['pln_mine']))
  assert.deepEqual(out.map(p => p.id), ['p2', 'p4', 'p1', 'p3'])
  assert.deepEqual(customerPlansFirst(prices, p => p.plan, new Set()).map(p => p.id), ['p1', 'p2', 'p3', 'p4'])
})

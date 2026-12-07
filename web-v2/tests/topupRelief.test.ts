// A paid top-up offers "Refund unused credit" (a commit relief). An unpaid
// one granted nothing, and another invoice has no prepaid credit to refund.
import { test } from 'vitest'
import assert from 'node:assert/strict'
import { canRefundUnusedCredit } from '../src/lib/topupRelief.ts'

test('only a paid top-up refunds its unused credit', () => {
  assert.equal(canRefundUnusedCredit({ status: 'paid', billing_reason: 'topup' }), true)
  assert.equal(canRefundUnusedCredit({ status: 'draft', billing_reason: 'topup' }), false)
  assert.equal(canRefundUnusedCredit({ status: 'paid', billing_reason: 'manual' }), false)
})

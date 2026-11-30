// The Edit plan dialog's base fee and billing timing. The server fixes both
// once a subscription has used the plan, and refuses a base of 0 with
// in_advance.
import { test } from 'vitest'
import assert from 'node:assert/strict'
import { editPlanBaseFee } from '../src/lib/planBaseFee.ts'

const inAdvance = { chosenTiming: 'in_advance', storedTiming: 'in_advance', interval: 'monthly' } as const

test('a used plan shows its own timing, fixed, and offers no base of 0', () => {
  const fee = editPlanBaseFee({ ...inAdvance, used: true, baseCents: 900, chosenTiming: 'in_arrears' })
  assert.deepEqual([fee.timing, fee.timingDisabled], ['in_advance', true])
  assert.equal(fee.baseHint, 'Monthly recurring charge.')
  assert.equal(fee.timingHint, 'Customer charged the base fee on day 1 of each period; usage settles at period end. Fixed once a subscription has used the plan.')
})

test('a plan no subscription has used can go to 0, and then bills at the end of each period', () => {
  const zero = editPlanBaseFee({ ...inAdvance, used: false, baseCents: 0, interval: 'yearly' })
  assert.deepEqual([zero.timing, zero.timingDisabled], ['in_arrears', true])
  assert.equal(zero.baseHint, 'Yearly recurring charge. 0 for no base fee.')
  assert.equal(zero.timingHint, 'A plan with no base fee bills its usage at the end of each period.')

  const fee = editPlanBaseFee({ ...inAdvance, used: false, baseCents: 900, chosenTiming: 'in_arrears' })
  assert.deepEqual([fee.timing, fee.timingDisabled], ['in_arrears', false])
})

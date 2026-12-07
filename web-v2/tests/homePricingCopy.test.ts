// Wording on the plan, meter, Dashboard and Usage pages that depends on
// state. Each version gets its own case.
import { test } from 'vitest'
import assert from 'node:assert/strict'
import {
  planPricesNotice, priceRemoveSentence, priceWriteToast,
} from '../src/lib/pricingCopy.ts'
import { formatQuantity, quantityWithUnit, unitFor } from '../src/lib/usageQuantity.ts'
import { setupChecklistState, usageNoneYet } from '../src/lib/homeNotices.ts'

test('price changes say when they apply, before saving', () => {
  assert.match(planPricesNotice(true), /^Price changes apply from each subscriber's next billing period\./)
  // A plan is priced where the subscription first joined it in the period
  // (ADR-130 §4 step 3, amended 2026-10-26).
  assert.match(planPricesNotice(true), /joins this plan after a change, by subscribing or moving to it, pays the new prices from then, unless the same subscription was on this plan earlier in that billing period\.$/)
  assert.doesNotMatch(planPricesNotice(true), /midnight|later today|next period/)
  // The pin belongs to the subscription: a customer that cancels and
  // subscribes again is a new join.
  assert.doesNotMatch(planPricesNotice(true), /unless they were/)
  assert.match(planPricesNotice(false), /apply at once/)
})

test('the toast follows the server answer', () => {
  assert.equal(priceWriteToast({ effective: 'now' }), 'Price saved.')
  assert.equal(priceWriteToast({ effective: 'next_period' }), "Price saved, from each subscriber's next billing period.")
  assert.equal(priceWriteToast({ effective: 'next_period', removed: true }), "Price removed, from each subscriber's next billing period.")
})

test('removing a price says when it stops billing', () => {
  assert.equal(
    priceRemoveSentence(false),
    "It is removed at once. Its events go to another price of the plan that matches them, or aren't billed if none does.",
  )
  assert.match(priceRemoveSentence(true), /^From each subscriber's next billing period/)
  assert.match(priceRemoveSentence(true), /joins this plan after the removal, by subscribing or moving to it, doesn't pay this price, unless the same subscription was on this plan earlier in that billing period\./)
  assert.doesNotMatch(priceRemoveSentence(true), /midnight|later today|still pays|unless they were/)
})

test('quantities get thousands separators and stay exact', () => {
  assert.equal(formatQuantity('1234567.000000000000'), '1,234,567')
  assert.equal(formatQuantity('1234.500000000000'), '1,234.5')
  assert.equal(formatQuantity('0.000000000001'), '0.000000000001')
  assert.equal(formatQuantity('999'), '999')
  assert.equal(formatQuantity('0.000000000000'), '0')
  assert.equal(formatQuantity('-1500'), '-1,500')
  assert.equal(formatQuantity('n/a'), 'n/a')
})

test('units read plural for any quantity but 1, and typed abbreviations stay as typed', () => {
  assert.equal(unitFor('1', 'call'), 'call')
  assert.equal(unitFor('2', 'call'), 'calls')
  assert.equal(unitFor('0', 'call'), 'calls')
  assert.equal(unitFor('2', 'query'), 'queries')
  assert.equal(unitFor('2', 'batch'), 'batches')
  assert.equal(unitFor('2', 'tokens'), 'tokens')
  assert.equal(unitFor('2', 'GB'), 'GB')
  assert.equal(unitFor('2', ''), '')
  assert.equal(quantityWithUnit('12500.000000000000', 'token'), '12,500 tokens')
  assert.equal(quantityWithUnit('1.000000000000', 'token'), '1 token')
})

test('Usage "Set up a meter" only when no meter exists', () => {
  assert.equal(usageNoneYet(0).setUpMeter, true)
  assert.equal(usageNoneYet(2).setUpMeter, false)
  assert.equal(usageNoneYet(null).setUpMeter, false)
  assert.doesNotMatch(usageNoneYet(2).description, /create one/)
})

test('"Show setup checklist" is offered only when it would bring the pill back', () => {
  // hidden with a step left: offered, and the pill stays away until clicked
  assert.deepEqual(setupChecklistState(true, true, 3, 5), { showPill: false, offerShowAgain: true })
  // hidden with every step done: clicking would show nothing, so no item
  assert.deepEqual(setupChecklistState(true, true, 5, 5), { showPill: false, offerShowAgain: false })
  // not hidden: the pill shows while a step is left, never the menu item
  assert.deepEqual(setupChecklistState(false, true, 3, 5), { showPill: true, offerShowAgain: false })
  assert.deepEqual(setupChecklistState(false, true, 5, 5), { showPill: false, offerShowAgain: false })
  // still loading: neither
  assert.deepEqual(setupChecklistState(true, false, 0, 5), { showPill: false, offerShowAgain: false })
})

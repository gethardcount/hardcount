// Wording on the plan, meter, Dashboard and Usage pages that depends on
// state. Each version gets its own case.
import { test } from 'vitest'
import assert from 'node:assert/strict'
import {
  clashedPriceId, effectiveHint, planPricesNotice, priceRemoveSentence, priceWriteToast, waitingRemovalClashCopy,
} from '../src/lib/pricingCopy.ts'
import { formatQuantity, quantityWithUnit, unitFor } from '../src/lib/usageQuantity.ts'
import { setupChecklistState, usageNoneYet } from '../src/lib/homeNotices.ts'

test('price changes say when they apply, before saving', () => {
  // A used plan asks when a change counts (ADR-130 §4, amended 2026-12-08).
  assert.match(planPricesNotice(true), /^When you change a price, you choose when it counts: from each customer's next billing period, or from now\./)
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
  assert.equal(priceWriteToast({ effective: 'next_period' }), "Price saved, from each customer's next billing period.")
  assert.equal(priceWriteToast({ effective: 'next_period', removed: true }), "Price removed, from each customer's next billing period.")
  assert.equal(priceWriteToast({ effective: 'from_now', removed: true }), 'Price removed. It stops counting from now.')
})

test('removing a price says when it stops billing', () => {
  assert.equal(
    priceRemoveSentence(false),
    "It is removed at once. Its events go to another price of the plan that matches them, or aren't billed if none does.",
  )
  assert.match(priceRemoveSentence(true), /^From each customer's next billing period/)
  assert.match(priceRemoveSentence(true), /joins this plan after the removal, by subscribing or moving to it, doesn't pay this price, unless the same subscription was on this plan earlier in that billing period\./)
  assert.doesNotMatch(priceRemoveSentence(true), /midnight|later today|still pays|unless they were/)
})

// Usage with no price today stays unbilled until an added price counts.
test('adding prices from the next period says their usage can stay unbilled until then', () => {
  assert.match(effectiveHint('add', 'next_period'), /^Until then, .* or not at all\.$/)
  assert.match(effectiveHint('update_adds', 'next_period'), /usage that only an added price matches is not billed\.$/)
  for (const what of ['price', 'update'] as const)
    assert.equal(effectiveHint(what, 'next_period'), "This period keeps today's prices.")
})

// An added price has no old rate. Before it, its events went to a broader
// price, to none, or to a price waiting to be removed; the hint is true for all.
test('adding a price from now promises no old rate', () => {
  assert.equal(effectiveHint('add', 'from_now'),
    'Events this price matches pay it from the moment you save. Before that they are billed as they were: by another price of the plan that matched them, or not at all.')
})

test('a tie names the price it ties with; other refusals name none', () => {
  const msg = 'Price hc_prc_dcc7s3jmajd could take the same events with the same number of labels, so neither would win. Add a label to make one of them more specific, or give a shared label a different value.'
  assert.equal(clashedPriceId({ code: 'price_conflict', message: msg }), 'hc_prc_dcc7s3jmajd')
  assert.equal(clashedPriceId({ code: 'price_exists', message: msg }), null)
})

// The page does not list a price waiting to be removed, so the notice names
// it and says the way to remove it from now is the API.
test('a clash with a price being removed says what to do, and the call that does it', () => {
  const c = waitingRemovalClashCopy('update', 'hc_pln_1', 'hc_prc_2')
  assert.match(c.sentence, /^Nothing was updated: price hc_prc_2 is still billed this period and /)
  assert.match(c.sentence, /\. Choose “From each customer's next billing period”, or first remove that price from now through the API\.$/)
  assert.equal(c.call, 'DELETE /v1/plans/hc_pln_1/prices/hc_prc_2?effective=from_now')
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

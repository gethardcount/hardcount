// The price form reads the rate in the unit the rate card shows for the
// meter, and refuses what it cannot read, under the box: a blank, a negative
// rate, "9,50", a rate finer than the server keeps. None is rounded or
// filled in.
import { test } from 'vitest'
import assert from 'node:assert/strict'
import { buildPriceShape, rateInBox } from '../src/lib/priceShapeForm.ts'
import { priceRate } from '../src/lib/priceDisplay.ts'

test('on a tokens meter the rate is typed per 1M tokens, and the card shows what was typed', () => {
  const built = buildPriceShape({ unitAmount: '3' }, 'tokens')
  assert.deepEqual(built, { shape: { unit_amount_cents: '0.0003' } })
  assert.equal(priceRate({ ...('shape' in built ? built.shape : {}) }, 'tokens'), '3.00 / 1M tokens')
  assert.deepEqual(buildPriceShape({ unitAmount: '0.15' }, 'token'), { shape: { unit_amount_cents: '0.000015' } })
})

test('a price opened for a change shows its rate as the card does, and saves back unchanged', () => {
  assert.equal(rateInBox('0.0005', 'tokens'), '5')
  assert.equal(rateInBox('0.2', 'call'), '0.002')
  for (const [cents, unit] of [['0.0005', 'tokens'], ['0.000000000001', 'tokens'], ['0.2', 'call'], ['0', 'tokens']]) {
    assert.deepEqual(buildPriceShape({ unitAmount: rateInBox(cents, unit) }, unit), { shape: { unit_amount_cents: cents } })
  }
})

test('on any other meter the rate is typed per unit', () => {
  assert.deepEqual(buildPriceShape({ unitAmount: '0.002' }, 'call'), { shape: { unit_amount_cents: '0.2' } })
  assert.deepEqual(buildPriceShape({ unitAmount: '0' }, 'call'), { shape: { unit_amount_cents: '0' } })
})

test('a blank, negative or comma rate is refused under its box', () => {
  assert.deepEqual(buildPriceShape({ unitAmount: '' }, 'call'), { error: { field: 'unitAmount', message: 'Enter an amount, for example 0.01. Use 0 for free.' } })
  assert.deepEqual(buildPriceShape({ unitAmount: '-1' }, 'call'), { error: { field: 'unitAmount', message: "Enter 0 or more. An amount can't be negative." } })
  assert.deepEqual(buildPriceShape({ unitAmount: '9,50' }, 'tokens'), { error: { field: 'unitAmount', message: 'Use a point for decimals, not a comma: for example 3.00.' } })
})

test('a rate finer than the server keeps is refused in the unit it was typed in', () => {
  // The server keeps 12 decimals of cents a unit: 8 decimals of dollars per
  // 1M tokens, 14 per unit.
  assert.deepEqual(buildPriceShape({ unitAmount: '0.00000001' }, 'tokens'), { shape: { unit_amount_cents: '0.000000000001' } })
  assert.deepEqual(buildPriceShape({ unitAmount: '0.000000001' }, 'tokens'), { error: { field: 'unitAmount', message: 'A price per 1M tokens takes at most 8 decimals.' } })
  assert.deepEqual(buildPriceShape({ unitAmount: '0.000000000000001' }, 'call'), { error: { field: 'unitAmount', message: 'A price per call takes at most 14 decimals.' } })
})

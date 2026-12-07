// The price form refuses what it cannot read, under the box: a blank, a
// negative rate, "9,50". None is rounded or filled in.
import { test } from 'vitest'
import assert from 'node:assert/strict'
import { buildPriceShape } from '../src/lib/priceShapeForm.ts'

test('a rate is sent in cents, exactly', () => {
  assert.deepEqual(buildPriceShape({ unitAmount: '0.002' }), { shape: { unit_amount_cents: '0.2' } })
  assert.deepEqual(buildPriceShape({ unitAmount: '0' }), { shape: { unit_amount_cents: '0' } })
})

test('a blank, negative or comma rate is refused under its box', () => {
  assert.deepEqual(buildPriceShape({ unitAmount: '' }), { error: { field: 'unitAmount', message: 'Enter an amount, for example 0.01. Use 0 for free.' } })
  assert.deepEqual(buildPriceShape({ unitAmount: '-1' }), { error: { field: 'unitAmount', message: "Enter 0 or more. An amount can't be negative." } })
  assert.deepEqual(buildPriceShape({ unitAmount: '9,50' }), { error: { field: 'unitAmount', message: 'Use a point for decimals, not a comma: for example 0.01.' } })
})

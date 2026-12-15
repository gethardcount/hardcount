// The invoice page's legend for Hardcount's own tax reasons: the PDF's
// sentence, once per invoice, only when a line carries the reason.
import { test } from 'vitest'
import assert from 'node:assert/strict'
import { ownReasonLegends, taxReasonLabel } from '../src/lib/taxReasons.ts'

test('a usage invoice paid from credit says where its tax went, once', () => {
  assert.deepEqual(ownReasonLegends(['paid_from_prepaid_credit', 'paid_from_prepaid_credit']),
    ['Paid from prepaid credit. Any tax was charged when the credit was bought.'])
})

test('a usage invoice credit does not cover yet says so, as its PDF and hosted page do', () => {
  assert.deepEqual(ownReasonLegends(['paid_from_prepaid_credit'], true), [
    'Your prepaid credit does not cover this invoice yet. Your next credit purchase pays it first.',
    'Any tax is charged when the credit that pays this invoice is bought.',
  ])
  assert.equal(taxReasonLabel('paid_from_prepaid_credit', true), 'Not covered by credit yet')
  assert.equal(taxReasonLabel('paid_from_prepaid_credit'), 'Paid from prepaid credit')
})

test('lines with Stripe reasons or none add no legend', () => {
  assert.deepEqual(ownReasonLegends(['standard_rated', 'reverse_charge', '', null, undefined]), [])
})

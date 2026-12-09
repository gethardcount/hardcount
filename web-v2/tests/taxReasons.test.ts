// The invoice page's legend for Hardcount's own tax reasons: the PDF's
// sentence, once per invoice, only when a line carries the reason.
import { test } from 'vitest'
import assert from 'node:assert/strict'
import { ownReasonLegends } from '../src/lib/taxReasons.ts'

test('a usage invoice paid from credit says where its tax went, once', () => {
  assert.deepEqual(ownReasonLegends(['paid_from_prepaid_credit', 'paid_from_prepaid_credit']),
    ['Paid from prepaid credit. Any tax was charged when the credit was bought.'])
})

test('lines with Stripe reasons or none add no legend', () => {
  assert.deepEqual(ownReasonLegends(['standard_rated', 'reverse_charge', '', null, undefined]), [])
})

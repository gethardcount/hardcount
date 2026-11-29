// Which invoices can take a credit note (E8 / D-13). The Credit Notes page's
// invoice picker and the invoice page's "Issue credit note" action use this
// one rule, and it is the server's: a finalized or paid invoice whose payment
// is not in flight. The invoice page offered the action on written-off
// invoices too, and the server refused every one.
import { test } from 'vitest'
import assert from 'node:assert/strict'
import { canIssueCreditNote, canRefundUnusedCredit } from '../src/lib/creditNoteCeilings.ts'

test('finalized and paid invoices can take a credit note', () => {
  assert.equal(canIssueCreditNote({ status: 'finalized', payment_status: 'pending' }), true)
  assert.equal(canIssueCreditNote({ status: 'finalized', payment_status: 'failed' }), true)
  assert.equal(canIssueCreditNote({ status: 'paid', payment_status: 'succeeded' }), true)
})

test('draft, voided and written-off invoices cannot', () => {
  for (const status of ['draft', 'voided', 'uncollectible']) {
    assert.equal(canIssueCreditNote({ status, payment_status: 'pending' }), false, status)
  }
})

test('an invoice whose payment is processing or unknown cannot, until it settles', () => {
  assert.equal(canIssueCreditNote({ status: 'finalized', payment_status: 'processing' }), false)
  assert.equal(canIssueCreditNote({ status: 'finalized', payment_status: 'unknown' }), false)
})

// The server refuses an ordinary credit note on a top-up: a paid one refunds
// its unused credit instead, from "Refund unused credit".
test('a paid top-up takes no credit note: it refunds its unused credit', () => {
  const topup = { status: 'paid', payment_status: 'succeeded', billing_reason: 'topup' }
  assert.equal(canIssueCreditNote(topup), false)
  assert.equal(canRefundUnusedCredit(topup), true)
  assert.equal(canRefundUnusedCredit({ status: 'draft', billing_reason: 'topup' }), false)
  assert.equal(canRefundUnusedCredit({ status: 'paid', billing_reason: 'manual' }), false)
})

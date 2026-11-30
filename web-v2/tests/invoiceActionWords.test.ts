// While a top-up is unpaid its link is how the customer pays, so the invoice
// page calls it the payment link, and the menu uses the notice's words. Any
// other invoice keeps "public link".
import { test } from 'vitest'
import assert from 'node:assert/strict'
import { invoiceActionWords } from '../src/lib/invoiceDocument.ts'

test('an unpaid top-up says payment link, with the notice words', () => {
  const w = invoiceActionWords({ status: 'draft', billing_reason: 'topup' })
  assert.deepEqual(w, {
    link: 'payment link',
    Link: 'Payment link',
    copyLink: 'Copy payment link',
    rotateLink: 'Rotate payment link',
    emailLink: 'Email payment link',
    recordPayment: 'Record a payment',
  })
})

test('a paid top-up and an ordinary invoice keep public link', () => {
  for (const inv of [{ status: 'paid', billing_reason: 'topup' }, { status: 'finalized', billing_reason: 'manual' }]) {
    assert.deepEqual(invoiceActionWords(inv), {
      link: 'public link',
      Link: 'Public link',
      copyLink: 'Copy public link',
      rotateLink: 'Rotate public link',
      emailLink: 'Email invoice',
      recordPayment: 'Record offline payment',
    })
  }
})

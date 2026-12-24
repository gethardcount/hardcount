// While a top-up is unpaid its link is how the customer pays, so the invoice
// page calls it the payment link, and the menu uses the notice's words. Any
// other invoice keeps "public link".
import { test } from 'vitest'
import assert from 'node:assert/strict'
import { invoiceActionWords, menuOffersLink } from '../src/lib/invoiceDocument.ts'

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

// The menu never contradicts the notice: on an unpaid top-up it offers the
// payment link only when the server's notice does (the page can take a card,
// and email works for Email). Other invoices keep their own rules.
test('an unpaid top-up offers the link in the menu only when its notice does', () => {
  const topup = (codes: string[] | null) => ({ status: 'draft', billing_reason: 'topup', attention: codes ? { actions: codes.map(code => ({ code })) } : null })
  assert.deepEqual(['copy_payment_link', 'email_payment_link'].map(c => menuOffersLink(topup(['copy_payment_link', 'email_payment_link', 'record_payment']), c)), [true, true])
  assert.deepEqual(['copy_payment_link', 'email_payment_link'].map(c => menuOffersLink(topup(['copy_payment_link', 'record_payment']), c)), [true, false])
  assert.deepEqual(['copy_payment_link', 'email_payment_link'].map(c => menuOffersLink(topup(['record_payment']), c)), [false, false])
  assert.deepEqual(['copy_payment_link', 'email_payment_link'].map(c => menuOffersLink(topup(null), c)), [false, false])
  assert.equal(menuOffersLink({ status: 'finalized', billing_reason: 'manual', attention: null }, 'copy_payment_link'), true)
})

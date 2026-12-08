// The customer page's words for saved payment methods Hardcount can't charge.
// The page reads chargeable from the API; the type only picks a label.
import { test } from 'vitest'
import assert from 'node:assert/strict'
import { cardLabel, methodDetail, methodLabel, removeMethodSentence, unchargeableNotice } from '../src/lib/paymentMethodCopy.ts'

const card = { type: 'card', chargeable: true, card_brand: 'visa', card_last4: '4242' }
const link = { type: 'link', chargeable: false }
const bank = { type: 'us_bank_account', chargeable: false }
const acme = { type: 'acme_pay', chargeable: false }
const ask = 'Hardcount charges cards only: send the customer a setup link to add a card.'

test('a method is named by its card, by its type label, or by its type as Stripe sends it', () => {
  assert.equal(methodLabel(card), 'Visa ····4242')
  assert.equal(methodLabel(link), 'Link')
  assert.equal(methodLabel(bank), 'US bank account')
  assert.equal(methodLabel(acme), 'acme_pay')
  assert.equal(methodDetail({ ...card, card_exp_month: 3, card_exp_year: 2029 }), 'Expires 03/2029')
  assert.equal(methodDetail(link), "Hardcount can't charge it")
})

test('the notice shows only when no saved method can be charged, and names what is saved', () => {
  assert.equal(unchargeableNotice([]), null)
  assert.equal(unchargeableNotice([card, link]), null)
  assert.equal(unchargeableNotice([link]), `A Link payment method is saved. ${ask}`)
  assert.equal(unchargeableNotice([bank]), `A US bank account payment method is saved. ${ask}`)
  assert.equal(unchargeableNotice([acme]), `A payment method of type acme_pay is saved. ${ask}`)
  assert.equal(unchargeableNotice([link, acme]), `Link and acme_pay payment methods are saved. ${ask}`)
})

test('removing a method Hardcount can not charge changes no card, with or without one on file', () => {
  assert.equal(removeMethodSentence({ chargeable: false, hasCard: true, onlyCard: false, isDefault: false }), 'The payment method is also removed in Stripe. The cards on file stay as they are.')
  assert.equal(removeMethodSentence({ chargeable: false, hasCard: false, onlyCard: false, isDefault: false }), 'The payment method is also removed in Stripe. The customer still has no card to charge.')
  assert.match(removeMethodSentence({ chargeable: true, hasCard: true, onlyCard: true, isDefault: true }), /only card/)
})

test('remove card: only card, default with others left, non-default', () => {
  assert.equal(cardLabel({ card_brand: 'visa', card_last4: '4242' }), 'Visa ····4242')
  assert.equal(cardLabel({}), 'Card ····????')
  assert.doesNotMatch(removeMethodSentence({ chargeable: true, hasCard: true, onlyCard: true, isDefault: true }), /emailed/)
  assert.match(removeMethodSentence({ chargeable: true, hasCard: true, onlyCard: false, isDefault: true }), /newest remaining card becomes the default/)
  assert.match(removeMethodSentence({ chargeable: true, hasCard: true, onlyCard: false, isDefault: false }), /default card stays the same/)
})

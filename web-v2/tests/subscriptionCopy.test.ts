// Subscription dialogs and toasts say what really happens, branching on the
// state the server returns.
import { test } from 'vitest'
import assert from 'node:assert/strict'
import {
  billingCycleChoice,
  CANCEL_IMMEDIATELY_SENTENCE,
} from '../src/lib/subscriptionCopy.ts'
import { cardLabel, removeMethodSentence } from '../src/lib/paymentMethodCopy.ts'

test('cancel immediately names the final invoice', () => {
  assert.match(CANCEL_IMMEDIATELY_SENTENCE, /final invoice/)
  assert.doesNotMatch(CANCEL_IMMEDIATELY_SENTENCE, /Stops billing right now/)
})

test('cancel immediately says invoices already made stay owed, not credited', () => {
  assert.match(CANCEL_IMMEDIATELY_SENTENCE, /Invoices already made stay as they are/)
  assert.match(CANCEL_IMMEDIATELY_SENTENCE, /unpaid ones stay owed/)
  assert.doesNotMatch(CANCEL_IMMEDIATELY_SENTENCE, /credited|refund/i)
})

test('remove card: only card, default with others left, non-default', () => {
  assert.equal(cardLabel({ card_brand: 'visa', card_last4: '4242' }), 'Visa ····4242')
  assert.equal(cardLabel({}), 'Card ····????')
  assert.match(removeMethodSentence({ chargeable: true, hasCard: true, onlyCard: true, isDefault: true }), /only card/)
  assert.doesNotMatch(removeMethodSentence({ chargeable: true, hasCard: true, onlyCard: true, isDefault: true }), /emailed/)
  assert.match(removeMethodSentence({ chargeable: true, hasCard: true, onlyCard: false, isDefault: true }), /newest remaining card becomes the default/)
  assert.match(removeMethodSentence({ chargeable: true, hasCard: true, onlyCard: false, isDefault: false }), /default card stays the same/)
})

// The billing cycle in an operator's words. A monthly plan can start each
// period on the 1st or on the day it starts; a yearly plan always renews on
// the day it starts, so there is nothing to choose.
test('a monthly plan chooses the 1st or the day it starts; a yearly plan has no choice', () => {
  assert.deepEqual(billingCycleChoice('monthly'), { kind: 'choose', options: [
    { value: 'calendar', label: 'The 1st of each month' },
    { value: 'anniversary', label: 'The day it starts, each month' },
  ] })
  assert.deepEqual(billingCycleChoice(undefined), billingCycleChoice('monthly'))
  assert.deepEqual(billingCycleChoice('yearly'), { kind: 'fixed', sentence: 'Renews on the day it starts, each year.' })
})

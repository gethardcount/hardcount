// Subscription dialogs and toasts say what really happens, branching on the
// state the server returns.
import { test } from 'vitest'
import assert from 'node:assert/strict'
import {
  CANCEL_IMMEDIATELY_SENTENCE,
  changePlanHelper,
  PAUSE_DIALOG_SENTENCE,
  pauseCollectionToast,
  planChangeToast,
  scheduleCancelToast,
} from '../src/lib/subscriptionCopy.ts'
import { cardLabel, removeMethodSentence } from '../src/lib/paymentMethodCopy.ts'

test('schedule cancel toast names the end of the current period', () => {
  assert.deepEqual(scheduleCancelToast('Nov 1, 2026'), {
    title: 'Cancellation scheduled',
    description: 'Cancels at the end of the current period, Nov 1, 2026.',
  })
  assert.equal(scheduleCancelToast(undefined).description, 'Cancels at the end of the current period.')
})

test('pause toast names the resume date only when one was saved', () => {
  assert.equal(pauseCollectionToast('Nov 1, 2026').description, 'New invoices are saved as drafts until Nov 1, 2026.')
  assert.equal(pauseCollectionToast(undefined).description, 'New invoices are saved as drafts until you resume collection.')
})

// A draft made while paused stays a draft after the resume
// (subscription.Service.ResumeCollection), so no pause text may say it gets
// charged then.
test('pause words never promise a charge on resume', () => {
  const texts = [PAUSE_DIALOG_SENTENCE, pauseCollectionToast('Nov 1').description!, pauseCollectionToast(undefined).description!]
  for (const t of texts) {
    assert.doesNotMatch(t, /charged until|charged when|charged once|charged after|billed then|skip charge until/i, t)
  }
  assert.match(PAUSE_DIALOG_SENTENCE, /stay drafts after you resume/)
  assert.match(PAUSE_DIALOG_SENTENCE, /finalize them to collect/)
})

// A pause does not stop a dunning run already open on an unpaid invoice
// (ADR-036 amendment 2026-10-22; Stripe keeps retrying invoices created
// before a pause too). The dialog is where the operator decides, so it says
// the retries continue and how to stop them.
test('pause dialog says retries already running continue', () => {
  assert.match(PAUSE_DIALOG_SENTENCE, /retries already running on unpaid invoices continue/i)
  assert.match(PAUSE_DIALOG_SENTENCE, /To stop them, void each invoice or mark it uncollectible\./)
})

// A plan change applies at the end of the current period; nothing moves
// money now, whatever the plan's bill timing.
test('change plan words name the end of the current period', () => {
  assert.equal(
    changePlanHelper('Nov 30, 2026'),
    'The new plan starts at the end of the current period, Nov 30, 2026. Until then the item stays on its current plan, and nothing is charged or credited now.',
  )
  assert.match(changePlanHelper(undefined), /^The new plan starts at the end of the current period\. /)
  for (const t of [changePlanHelper('Nov 30, 2026'), changePlanHelper(undefined)]) {
    assert.doesNotMatch(t, /prorat|immediately|starts now|invoiced now/i, t)
  }
})

test('cancel immediately names the final invoice', () => {
  assert.match(CANCEL_IMMEDIATELY_SENTENCE, /final invoice/)
  assert.doesNotMatch(CANCEL_IMMEDIATELY_SENTENCE, /Stops billing right now/)
})

test('cancel immediately says a fee billed in advance is kept, not credited', () => {
  assert.match(CANCEL_IMMEDIATELY_SENTENCE, /Fees already billed stay billed/)
  assert.match(CANCEL_IMMEDIATELY_SENTENCE, /unpaid invoices stay owed/)
  assert.doesNotMatch(CANCEL_IMMEDIATELY_SENTENCE, /credited|refund/i)
})

test('plan change toast names when the change takes effect', () => {
  assert.deepEqual(planChangeToast('Nov 1, 2026'), {
    title: 'Plan change scheduled',
    description: 'The new plan starts Nov 1, 2026.',
  })
  assert.equal(planChangeToast(undefined).description, 'The new plan starts at the next billing period.')
})

test('remove card: only card, default with others left, non-default', () => {
  assert.equal(cardLabel({ card_brand: 'visa', card_last4: '4242' }), 'Visa ····4242')
  assert.equal(cardLabel({}), 'Card ····????')
  assert.match(removeMethodSentence({ chargeable: true, hasCard: true, onlyCard: true, isDefault: true }), /only card/)
  assert.doesNotMatch(removeMethodSentence({ chargeable: true, hasCard: true, onlyCard: true, isDefault: true }), /emailed/)
  assert.match(removeMethodSentence({ chargeable: true, hasCard: true, onlyCard: false, isDefault: true }), /newest remaining card becomes the default/)
  assert.match(removeMethodSentence({ chargeable: true, hasCard: true, onlyCard: false, isDefault: false }), /default card stays the same/)
})

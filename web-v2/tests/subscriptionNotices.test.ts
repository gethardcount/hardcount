// The customer page's notices about a customer's plan.
import { test } from 'vitest'
import assert from 'node:assert/strict'
import {
  NO_CARD_SENTENCE,
  NO_CARD_TITLE,
  billingFailureNextLine,
  billingFailureTitle,
} from '../src/lib/subscriptionNotices.ts'

test('billing failure: attempt count in the title, next try or stop after the reason', () => {
  assert.equal(billingFailureTitle({ parked: false, attempts: 2, max_attempts: 5 }), 'Billing failed (attempt 2 of 5)')
  assert.equal(billingFailureTitle({ parked: true, attempts: 5, max_attempts: 5 }), 'Billing has stopped')
  assert.equal(billingFailureNextLine({ parked: false, attempts: 2 }, 'Oct 15, 2026, 10:00 AM'), 'Next automatic try after Oct 15, 2026, 10:00 AM.')
  assert.equal(billingFailureNextLine({ parked: false, attempts: 2 }), null)
  assert.equal(billingFailureNextLine({ parked: true, attempts: 5 }, 'ignored'), 'It failed 5 times. No invoice is created until you retry.')
  assert.equal(billingFailureNextLine({ parked: true, attempts: 1 }), 'It failed 1 time. No invoice is created until you retry.')
})

test('no-card notice: no "manual follow-up" promise', () => {
  assert.equal(NO_CARD_TITLE, 'No payment method')
  assert.equal(NO_CARD_SENTENCE, "Renewals can't be charged until the customer adds a card.")
  assert.doesNotMatch(NO_CARD_SENTENCE, /manual/)
})

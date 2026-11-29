// The invoice page shows at most one notice above the invoice, and the
// written-off notice says what the subscription is really doing (it used to
// say "The subscription remains active" even when dunning had paused it).
import { test } from 'vitest'
import assert from 'node:assert/strict'
import {
  collectionPausedNow,
  dueByShown,
  finalizeConfirmLines,
  genericActions,
  messageLines,
  pickInvoiceNotice,
  stripePaymentUrl,
  writtenOffCardLine,
  writtenOffSubscriptionLine,
} from '../src/lib/invoiceNotice.ts'

const att = { severity: 'warning' }

test('a healthy invoice shows no notice', () => {
  assert.equal(pickInvoiceNotice({ status: 'finalized', attention: null }), null)
  assert.equal(pickInvoiceNotice({ status: 'paid' }), null)
})

test('an open invoice with attention shows the attention notice', () => {
  assert.equal(pickInvoiceNotice({ status: 'finalized', attention: att }), 'attention')
})

test('a written-off invoice without attention shows the written-off notice', () => {
  assert.equal(pickInvoiceNotice({ status: 'uncollectible', attention: null }), 'written_off')
  assert.equal(pickInvoiceNotice({ status: 'uncollectible' }), 'written_off')
})

test('on a written-off invoice, attention outranks the written-off notice (one notice, never two)', () => {
  // Anomaly, prepaid credit at risk, or a payment still being confirmed.
  for (const severity of ['critical', 'warning', 'info']) {
    assert.equal(pickInvoiceNotice({ status: 'uncollectible', attention: { severity } }), 'attention')
  }
})

test('written-off line: a subscription still billing offers Open subscription', () => {
  const line = writtenOffSubscriptionLine({ status: 'active', pause_collection: null })
  assert.deepEqual(line, { state: 'billing', text: 'The subscription is still billing.', openSubscription: true })
})

test('written-off line: paused collection says so, with no button', () => {
  const line = writtenOffSubscriptionLine({ status: 'active', pause_collection: { behavior: 'keep_as_draft' } })
  assert.deepEqual(line, { state: 'paused', text: 'Collection on the subscription is paused.', openSubscription: false })
})

test('written-off line: a canceled subscription says canceled, even if a pause is still recorded', () => {
  const line = writtenOffSubscriptionLine({ status: 'canceled', pause_collection: { behavior: 'keep_as_draft' } })
  assert.equal(line?.state, 'ended')
  assert.equal(line?.text, 'The subscription is canceled.')
  assert.equal(line?.openSubscription, false)
})

test('written-off line: a one-off invoice (no subscription) has no line', () => {
  assert.equal(writtenOffSubscriptionLine(undefined), null)
  assert.equal(writtenOffSubscriptionLine(null), null)
})

test('the never-true "remains active" wording is gone', () => {
  for (const sub of [
    { status: 'active' as const },
    { status: 'active' as const, pause_collection: { behavior: 'keep_as_draft' } },
    { status: 'canceled' as const },
  ]) {
    assert.doesNotMatch(writtenOffSubscriptionLine(sub)?.text ?? '', /remains active/)
  }
})

test('message lines: one sentence, or a sentence and a second line', () => {
  assert.deepEqual(messageLines('One sentence.'), ['One sentence.'])
  assert.deepEqual(messageLines('First.\nSecond.'), ['First.', 'Second.'])
  assert.deepEqual(messageLines('First.\n\n'), ['First.'])
  assert.deepEqual(messageLines(undefined), [])
})

test('Open in Stripe goes to the payment, under /test/ in test mode', () => {
  assert.equal(stripePaymentUrl('pi_123', true), 'https://dashboard.stripe.com/payments/pi_123')
  assert.equal(stripePaymentUrl('pi_123', false), 'https://dashboard.stripe.com/test/payments/pi_123')
})

test('written off, no card: the email button needs an address AND a server that can send setup links', () => {
  assert.deepEqual(writtenOffCardLine('ap@acme.test', true), { action: 'email_link', note: null })
  // SMTP or PAYMENT_UPDATE_URL missing: the resend would fail, so no button.
  const off = writtenOffCardLine('ap@acme.test', false)
  assert.equal(off.action, 'open_customer')
  assert.match(off.note ?? '', /can't email setup links/)
  // Unknown (whoami still loading or failed) is not "yes".
  assert.equal(writtenOffCardLine('ap@acme.test', undefined).action, 'open_customer')
  // No address: the address is the first thing to fix, whatever the server can do.
  const noEmail = writtenOffCardLine('', true)
  assert.equal(noEmail.action, 'open_customer')
  assert.match(noEmail.note ?? '', /no email address/)
  assert.equal(writtenOffCardLine(null, false).note, noEmail.note)
})

// #1109: Finalize asks first, and says what it will do for this customer.
test('the finalize confirmation says what finalizing does', () => {
  const card = finalizeConfirmLines({ collectionPaused: false, stripeConnected: true, hasCard: true, hasEmail: true, canEmailSetupLinks: true, taxAtFinalize: false })
  assert.match(card[0], /can't edit it afterwards/)
  assert.match(card[0], /void/)
  assert.equal(card.length, 2)
  assert.match(card[1], /credit balance first/)
  assert.match(card[1], /charges their card on file/)
  assert.doesNotMatch(card[1], /emails/)

  const noCard = finalizeConfirmLines({ collectionPaused: false, stripeConnected: true, hasCard: false, hasEmail: true, canEmailSetupLinks: true, taxAtFinalize: false })
  assert.match(noCard[1], /no card on file/)
  assert.match(noCard[1], /emails them a link/)
  assert.doesNotMatch(noCard[1], /charges/)

  const nowhere = finalizeConfirmLines({ collectionPaused: false, stripeConnected: true, hasCard: false, hasEmail: false, canEmailSetupLinks: true, taxAtFinalize: false })
  assert.match(nowhere[1], /nothing is charged/)
  assert.doesNotMatch(nowhere[1], /emails/)

  const unknown = finalizeConfirmLines({ collectionPaused: false, stripeConnected: true, hasCard: undefined, hasEmail: true, canEmailSetupLinks: true, taxAtFinalize: false })
  assert.match(unknown[1], /charges their card on file, or emails them a link/)

  // A manual invoice gets its tax at finalize.
  const manual = finalizeConfirmLines({ collectionPaused: false, stripeConnected: true, hasCard: true, hasEmail: true, canEmailSetupLinks: true, taxAtFinalize: true })
  assert.equal(manual.length, 3)
  assert.match(manual[1], /Tax is worked out now/)
})

// A server without SMTP or PAYMENT_UPDATE_URL sends no setup-link email, so
// the confirmation must not promise one (whoami.can_email_setup_links).
test('the finalize confirmation does not promise an email the server cannot send', () => {
  for (const canEmailSetupLinks of [false, undefined]) {
    const noCard = finalizeConfirmLines({ collectionPaused: false, stripeConnected: true, hasCard: false, hasEmail: true, canEmailSetupLinks, taxAtFinalize: false })
    assert.doesNotMatch(noCard[1], /emails/)
    assert.match(noCard[1], /can't email setup links/)
    assert.match(noCard[1], /customer page/)

    const unknown = finalizeConfirmLines({ collectionPaused: false, stripeConnected: true, hasCard: undefined, hasEmail: true, canEmailSetupLinks, taxAtFinalize: false })
    assert.doesNotMatch(unknown[1], /emails/)
    assert.match(unknown[1], /charges their card on file if they have one/)
  }
})

// With Stripe not connected in this mode, no card can be charged and the
// customer can't add one online (the setup-link request answers 409
// stripe_not_connected, and the update-payment page says adding a card isn't
// available). The confirmation promises neither, whatever else is true.
test('the finalize confirmation promises no charge and no link while Stripe is not connected', () => {
  for (const hasCard of [true, false, undefined]) {
    for (const canEmailSetupLinks of [true, false, undefined]) {
      for (const hasEmail of [true, false]) {
        const lines = finalizeConfirmLines({ collectionPaused: false, stripeConnected: false, hasCard, hasEmail, canEmailSetupLinks, taxAtFinalize: false })
        assert.equal(lines.length, 2)
        assert.match(lines[1], /credit balance first/)
        assert.match(lines[1], /Stripe isn't connected in this mode, so no card can be charged or added online/)
        assert.match(lines[1], /Connect Stripe under Settings/)
        assert.doesNotMatch(lines[1], /charges their card|emails|copy a setup link/)
      }
    }
  }
})

// While the Stripe connection is not known (not loaded, or the read failed),
// the confirmation says what happens only if Stripe is connected.
test('the finalize confirmation hedges a charge while the Stripe connection is unknown', () => {
  for (const hasCard of [true, false, undefined]) {
    const lines = finalizeConfirmLines({ collectionPaused: false, stripeConnected: undefined, hasCard, hasEmail: true, canEmailSetupLinks: true, taxAtFinalize: false })
    assert.match(lines[1], /if Stripe is connected/)
    assert.doesNotMatch(lines[1], /emails|copy a setup link/)
  }
})

// A paused subscription's invoice is queued at finalize but not collected:
// the auto-charge claim skips it until collection resumes, so the
// confirmation promises no charge, email or credit use.
test('the finalize confirmation says nothing is charged while collection is paused', () => {
  const paused = finalizeConfirmLines({ collectionPaused: true, stripeConnected: true, hasCard: true, hasEmail: true, canEmailSetupLinks: true, taxAtFinalize: false })
  assert.match(paused[1], /Collection is paused/)
  assert.match(paused[1], /nothing is charged now/)
  assert.doesNotMatch(paused[1], /charges their card|emails|credit balance/)

  const now = Date.parse('2026-10-28T00:00:00Z')
  assert.equal(collectionPausedNow(undefined, now), false)
  assert.equal(collectionPausedNow({}, now), true)
  assert.equal(collectionPausedNow({ resumes_at: '2026-10-29T00:00:00Z' }, now), true)
  assert.equal(collectionPausedNow({ resumes_at: '2026-10-28T00:00:00Z' }, now), false)
  // While now is not known, a pause with no end still holds, and a timed
  // one may have ended already, so the answer names its stored end.
  assert.equal(collectionPausedNow({}, undefined), true)
  assert.deepEqual(collectionPausedNow({ resumes_at: '2026-10-28T00:00:00Z' }, undefined), { until: '2026-10-28T00:00:00Z' })
  assert.equal(collectionPausedNow(undefined, undefined), false)
})

// On a clock whose time is not known, a timed pause may already have ended
// by that clock, and the server would then charge at once. The confirmation
// names the stored end and does not say nothing is charged.
test('the finalize confirmation names the pause end when it cannot tell whether the pause holds', () => {
  const until = finalizeConfirmLines({ collectionPaused: { until: '2026-10-28T12:00:00Z' }, stripeConnected: true, hasCard: true, hasEmail: true, canEmailSetupLinks: true, taxAtFinalize: false })
  assert.match(until[1], /Collection is paused on this subscription until Oct 28, 2026/)
  assert.match(until[1], /once it resumes, Hardcount collects payment/i)
  assert.doesNotMatch(until[1], /nothing is charged now/)
})

// The record actions name a refund or a dispute the notice's own buttons act
// on; the generic row leaves them out, so no button shows twice or disabled.
test('the generic action row leaves out the record actions', () => {
  const actions = [{ code: 'record_stripe_refund', target_id: 're_1' }, { code: 'retry_payment' }, { code: 'record_dispute_loss', target_id: 'hc_dsp_1' }]
  assert.deepEqual(genericActions(actions), [{ code: 'retry_payment' }])
  assert.deepEqual(genericActions(undefined), [])
})

// An open chargeback's message names the date to respond by, so the notice
// draws no second "Due by" line.
test('the due-by line is left out where the message names the date', () => {
  assert.equal(dueByShown({ reason: 'dispute_open', due_by: '2026-12-01T00:00:00Z' }), false)
  assert.equal(dueByShown({ reason: 'awaiting_payment', due_by: '2026-12-01T00:00:00Z' }), true)
  assert.equal(dueByShown({ reason: 'awaiting_payment' }), false)
})

// Each Home line counts the rows of the list it opens (C-04).
import { test } from 'vitest'
import assert from 'node:assert/strict'
import { ATTENTION_LISTS, homeAttentionLines } from '../src/lib/homeAttention.ts'

test('no counts, or zero counts: no lines', () => {
  assert.deepEqual(homeAttentionLines({}), [])
  assert.deepEqual(homeAttentionLines({ failed: 0, open: 0, refunds: 0 }), [])
})

test('failed payments count open invoices and open that list, with no period', () => {
  const [line] = homeAttentionLines({ failed: 3 })
  assert.equal(line.text, '3 open invoices with a failed payment')
  assert.equal(line.to, '/invoices?status=finalized&payment_status=failed')
  assert.equal(homeAttentionLines({ failed: 1 })[0].text, '1 open invoice with a failed payment')
})

test('open invoices show the amount owed, and the count alone when nothing is', () => {
  const usd = [{ currency: 'USD', amount_cents: 12500 }]
  assert.equal(homeAttentionLines({ open: 4, outstanding: usd })[0].text, '4 open invoices · $125.00 outstanding')
  // While the overview is loading, or with nothing owed: the count alone.
  assert.equal(homeAttentionLines({ open: 2 })[0].text, '2 open invoices')
  assert.equal(homeAttentionLines({ open: 2, outstanding: [] })[0].text, '2 open invoices')
})

// A row of the Credit list is one customer's balance in one currency, so the
// lines count balances: a customer out of credit in two currencies is two rows.
test('balances that ran out open the Credit list filtered to them, singular and plural', () => {
  const [line] = homeAttentionLines({ outOfCredit: 3 })
  assert.equal(line.text, '3 credit balances have run out')
  assert.equal(line.severity, 'warning')
  assert.equal(line.to, '/credits?balance=out')
  assert.equal(homeAttentionLines({ outOfCredit: 1 })[0].text, '1 credit balance has run out')
})

test('low balances, singular and plural', () => {
  const lines = homeAttentionLines({ outOfCredit: 2, lowOnCredit: 1 })
  assert.deepEqual(lines.map(l => l.text), ['2 credit balances have run out', '1 credit balance is low'])
  assert.equal(lines[1].severity, 'info')
  assert.equal(lines[1].to, '/credits?balance=low')
  assert.equal(homeAttentionLines({ lowOnCredit: 4 })[0].text, '4 credit balances are low')
})

test('no credit line at zero, while loading, or with no low-balance setting (the list is empty)', () => {
  assert.deepEqual(homeAttentionLines({ outOfCredit: 0, lowOnCredit: 0 }), [])
  assert.deepEqual(homeAttentionLines({ outOfCredit: undefined, lowOnCredit: undefined }), [])
})

// A disputed top-up and money returned outside Hardcount that is not recorded
// yet each open the invoice list filtered the same way.
test('the top-up lines open the invoice list filtered to them, singular and plural', () => {
  const lines = homeAttentionLines({ disputedTopups: 1, unrecordedReturns: 3 })
  assert.deepEqual(lines.map(l => [l.text, l.severity, l.to]), [
    ['1 top-up payment is disputed', 'danger', '/invoices?attention=dispute_open'],
    ['3 top-ups have a refund made in Stripe not recorded yet', 'danger', '/invoices?attention=outside_return_unrecorded'],
  ])
  assert.deepEqual(homeAttentionLines({ disputedTopups: 2, unrecordedReturns: 1 }).map(l => l.text), [
    '2 top-up payments are disputed',
    '1 top-up has a refund made in Stripe not recorded yet',
  ])
  assert.equal(ATTENTION_LISTS.disputedTopups.query, 'attention=dispute_open')
  assert.equal(ATTENTION_LISTS.unrecordedReturns.query, 'attention=outside_return_unrecorded')
})

test('payments to refund open the invoice list filtered to them, singular and plural', () => {
  const [line] = homeAttentionLines({ paymentsToRefund: 1 })
  assert.deepEqual([line.text, line.severity, line.to], ['1 invoice has a payment to refund in Stripe', 'danger', '/invoices?attention=payment_to_refund'])
  assert.equal(homeAttentionLines({ paymentsToRefund: 2 })[0].text, '2 invoices have a payment to refund in Stripe')
  assert.equal(ATTENTION_LISTS.paymentsToRefund.query, 'attention=payment_to_refund')
})

// Critical lines come first, then warnings, then information, each group in
// the order below.
test('the lines are ordered critical, then warning, then information', () => {
  const lines = homeAttentionLines({ outOfCredit: 1, lowOnCredit: 2, disputedTopups: 3, unrecordedReturns: 4, failed: 5, refunds: 7, open: 8 })
  assert.deepEqual(lines.map(l => [l.severity, l.text]), [
    ['danger', '3 top-up payments are disputed'],
    ['danger', '4 top-ups have a refund made in Stripe not recorded yet'],
    ['danger', '5 open invoices with a failed payment'],
    ['danger', '7 refunds need attention'],
    ['warning', '1 credit balance has run out'],
    ['info', '2 credit balances are low'],
    ['info', '8 open invoices'],
  ])
})

// A customer with no plan has usage that is recorded but not billed.
test('customers with no plan open the customer list filtered to them, singular and plural', () => {
  const [line] = homeAttentionLines({ noPlan: 2 })
  assert.deepEqual([line.text, line.severity, line.to], [
    '2 customers have no plan, so their usage is not billed', 'warning', '/customers?plan=none&status=active',
  ])
  assert.equal(homeAttentionLines({ noPlan: 1 })[0].text, '1 customer has no plan, so their usage is not billed')
  assert.equal(ATTENTION_LISTS.noPlan.query, 'plan=none&status=active')
})

// Failing billing leaves an ended period uninvoiced; the customer page
// shows the failure with Retry billing.
test('customers whose billing is failing open the customer list filtered to them', () => {
  const [line] = homeAttentionLines({ billingFailing: 2 })
  assert.deepEqual([line.text, line.severity, line.to], [
    'Billing is failing for 2 customers', 'danger', '/customers?billing=failing',
  ])
  assert.equal(homeAttentionLines({ billingFailing: 1 })[0].text, 'Billing is failing for 1 customer')
  assert.equal(ATTENTION_LISTS.billingFailing.query, 'billing=failing')
})

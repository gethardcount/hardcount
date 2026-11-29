// Each Home line counts the rows of the list it opens (C-04).
import { test } from 'vitest'
import assert from 'node:assert/strict'
import { ATTENTION_LISTS, homeAttentionLines } from '../src/lib/homeAttention.ts'

test('no counts, or zero counts: no lines', () => {
  assert.deepEqual(homeAttentionLines({}), [])
  assert.deepEqual(homeAttentionLines({ failed: 0, retrying: 0, open: 0, refunds: 0 }), [])
})

test('failed payments count open invoices and open that list, with no period', () => {
  const [line] = homeAttentionLines({ failed: 3 })
  assert.equal(line.text, '3 open invoices with a failed payment')
  assert.equal(line.to, '/invoices?status=finalized&payment_status=failed')
  assert.equal(homeAttentionLines({ failed: 1 })[0].text, '1 open invoice with a failed payment')
})

test('payment retry opens Dunning filtered to active runs', () => {
  const [line] = homeAttentionLines({ retrying: 2 })
  assert.equal(line.text, '2 invoices in payment retry')
  assert.equal(line.to, '/dunning?state=active')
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
test('balances that ran out come first, open the Credit list filtered to them, singular and plural', () => {
  const [line] = homeAttentionLines({ outOfCredit: 3, failed: 1 })
  assert.equal(line.text, '3 credit balances have run out')
  assert.equal(line.severity, 'warning')
  assert.equal(line.to, '/credits?balance=out')
  assert.equal(homeAttentionLines({ outOfCredit: 1 })[0].text, '1 credit balance has run out')
})

test('low balances come next, singular and plural', () => {
  const lines = homeAttentionLines({ outOfCredit: 2, lowOnCredit: 1, retrying: 1 })
  assert.deepEqual(lines.slice(0, 2).map(l => l.text), ['2 credit balances have run out', '1 credit balance is low'])
  assert.equal(lines[1].severity, 'info')
  assert.equal(lines[1].to, '/credits?balance=low')
  assert.equal(homeAttentionLines({ lowOnCredit: 4 })[0].text, '4 credit balances are low')
})

test('no credit line at zero, while loading, or with no low-balance setting (the list is empty)', () => {
  assert.deepEqual(homeAttentionLines({ outOfCredit: 0, lowOnCredit: 0 }), [])
  assert.deepEqual(homeAttentionLines({ outOfCredit: undefined, lowOnCredit: undefined }), [])
})

// A disputed top-up and money returned outside Hardcount that is not recorded
// yet: the customer can still spend credit, so they come before failed
// payments, and each opens the invoice list filtered the same way.
test('top-up lines come after the credit lines and before failed payments', () => {
  const lines = homeAttentionLines({ outOfCredit: 1, failed: 2, disputedTopups: 1, unrecordedReturns: 3 })
  assert.deepEqual(lines.map(l => l.text), [
    '1 credit balance has run out',
    '1 top-up payment is disputed',
    '3 refunds or lost disputes are not recorded yet',
    '2 open invoices with a failed payment',
  ])
  assert.deepEqual(lines.slice(1, 3).map(l => [l.severity, l.to]), [
    ['danger', '/invoices?attention=dispute_open'],
    ['danger', '/invoices?attention=outside_return_unrecorded'],
  ])
  assert.deepEqual(homeAttentionLines({ disputedTopups: 2, unrecordedReturns: 1 }).map(l => l.text), [
    '2 top-up payments are disputed',
    '1 refund or lost dispute is not recorded yet',
  ])
  assert.equal(ATTENTION_LISTS.disputedTopups.query, 'attention=dispute_open')
  assert.equal(ATTENTION_LISTS.unrecordedReturns.query, 'attention=outside_return_unrecorded')
})

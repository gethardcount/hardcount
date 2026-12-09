// The customer's credit page at their cost link: its figures, its amount box
// and what it says when the server refuses a purchase.

import { createElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import { test } from 'vitest'
import assert from 'node:assert/strict'
import { creditFigures, purchaseAmount, purchaseRefusal } from '../src/lib/hostedCredit.ts'

const offer = { currency: 'USD', min_amount_cents: 500 }
const credit = (currency: string, left: number, pastZero: number) => ({
  currency, balance_cents: 0, waiting_for_credit_cents: 0, unbilled_usage_cents: 0, commit_remaining_cents: 0,
  promotional_remaining_cents: 0, estimated_remaining_cents: left, past_zero_cents: pastZero,
})

test('the credit left in each currency, with how far past zero', () => {
  assert.deepEqual(creditFigures([credit('EUR', 0, 700), credit('USD', 2500, 0)], offer), [
    { currency: 'EUR', cents: 0, pastZero: '€7.00 past zero. Your next credit purchase pays it first.' },
    { currency: 'USD', cents: 2500, pastZero: null },
  ])
  // No credit yet: 0 in the currency they can buy in, or nothing to show.
  assert.deepEqual(creditFigures([], offer), [{ currency: 'USD', cents: 0, pastZero: null }])
  assert.deepEqual(creditFigures([], null), [])
})

test('the amount box refuses what the server would, before asking it', () => {
  assert.deepEqual(purchaseAmount('20', offer), { ok: true, cents: 2000 })
  assert.deepEqual(purchaseAmount('5.00', offer), { ok: true, cents: 500 })
  assert.deepEqual(purchaseAmount('4.99', offer), { ok: false, error: 'The smallest purchase is $5.00.' })
  assert.deepEqual(purchaseAmount('', offer), { ok: false, error: 'Enter an amount, for example 5.00.' })
  assert.deepEqual(purchaseAmount('9,50', offer), { ok: false, error: 'Use a point for decimals, not a comma: for example 5.00.' })
})

test('a refusal is shown as the server words it; anything else in the page’s words', () => {
  const said = (message: string) => ({ error: { message } })
  const tax = 'We can’t work out the tax on this purchase. Contact Acme to update your billing details.'
  assert.equal(purchaseRefusal(422, said(tax)), tax)
  assert.equal(purchaseRefusal(429, said('This link has started too many purchases. Try again in 6 minutes.')),
    'This link has started too many purchases. Try again in 6 minutes.')
  assert.equal(purchaseRefusal(503, said('We can’t start this purchase right now. Try again in a few minutes.')),
    'We can’t start this purchase right now. Try again in a few minutes.')
  const later = 'We couldn’t start this purchase. Try again in a few minutes.'
  assert.equal(purchaseRefusal(500, said('internal error')), later)
  assert.equal(purchaseRefusal(0, null), later)
  assert.equal(purchaseRefusal(401, said('invalid cost-dashboard token')), 'This link no longer works. Ask the sender for the current link.')
})

async function renderPage(purchase: typeof offer | null): Promise<string> {
  const { default: HostedCreditPage } = await import('../src/pages/HostedCredit.tsx')
  const client = new QueryClient()
  client.setQueryData(['public-credit', 'tok'], { credits: [credit('USD', 2500, 0)], purchase, livemode: true })
  return renderToStaticMarkup(createElement(QueryClientProvider, { client },
    createElement(MemoryRouter, { initialEntries: ['/credit/tok'] },
      createElement(Routes, null, createElement(Route, { path: '/credit/:token', element: createElement(HostedCreditPage) })))))
}

test('the page offers Buy credit from the smallest amount, and only the figures when purchases are off', async () => {
  const on = await renderPage(offer)
  assert.match(on, /\$25\.00/)
  assert.match(on, /value="5\.00"/)
  assert.match(on, />Buy credit</)
  const off = await renderPage(null)
  assert.match(off, /\$25\.00/)
  assert.doesNotMatch(off, /Buy credit|<input/)
})

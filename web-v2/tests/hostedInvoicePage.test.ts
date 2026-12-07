// The customer's invoice page, rendered once on the server from a cache that
// already holds the invoice: server rendering sends no request.

import { createElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import { test } from 'vitest'
import assert from 'node:assert/strict'

async function renderPage(status: string): Promise<string> {
  const { default: HostedInvoicePage } = await import('../src/pages/HostedInvoice.tsx')
  const client = new QueryClient()
  client.setQueryData(['public-invoice', 'tok', false], {
    invoice: {
      invoice_number: 'INV-1', status, payment_status: 'failed', currency: 'USD',
      subtotal_cents: 5000, discount_cents: 0, tax_amount_cents: 0, tax_rate: 0,
      total_amount_cents: 5000, amount_due_cents: 5000, amount_paid_cents: 0, credits_applied_cents: 0,
    },
    credit_notes: [], line_items: [], bill_to: {},
    branding: { company_name: 'Acme', company_email: 'billing@acme.test' },
    pay_enabled: false, livemode: true,
  })
  return renderToStaticMarkup(createElement(QueryClientProvider, { client },
    createElement(MemoryRouter, { initialEntries: ['/invoice/tok'] },
      createElement(Routes, null, createElement(Route, { path: '/invoice/:token', element: createElement(HostedInvoicePage) })))))
}

// Invoices written off on v0.12.0 or earlier keep their status: an old email's
// link still leads here, so the page says who to pay.
test('a written-off invoice tells the customer who to contact', async () => {
  const html = await renderPage('uncollectible')
  assert.match(html, /This invoice is closed/)
  assert.match(html, /Contact <a href="mailto:billing@acme.test"[^>]*>Acme<\/a> to pay it\./)
  assert.doesNotMatch(html, /contact support/i)
  assert.doesNotMatch(await renderPage('finalized'), /This invoice is closed/)
})

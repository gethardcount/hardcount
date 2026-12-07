// The warning in the Void and Record payment confirms of an invoice whose card
// charge Stripe has not answered.
import { createElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { readFileSync } from 'node:fs'
import { test } from 'vitest'
import assert from 'node:assert/strict'
import { UnclearChargeWarning } from '../src/components/UnclearChargeWarning.tsx'

function said(status: string, payment_status: string, billing_reason?: string): boolean {
  const invoice = { status, payment_status, billing_reason, amount_due_cents: 5000, currency: 'USD' }
  return renderToStaticMarkup(createElement(UnclearChargeWarning, { invoice })).includes('has no answer from Stripe yet')
}

test('said on an unclear charge, and on no other invoice', () => {
  assert.ok(said('finalized', 'unknown'))
  assert.ok(said('uncollectible', 'unknown'), 'an invoice written off on v0.12.0 or earlier')
  const others: [string, string, string?][] = [
    ['finalized', 'processing'], ['finalized', 'failed'], ['finalized', 'pending'],
    ['paid', 'succeeded'], ['draft', 'unknown', 'topup'],
  ]
  for (const [status, payment, reason] of others) {
    assert.ok(!said(status, payment, reason), `${status}/${payment} ${reason ?? ''}`)
  }
})

// The confirms open in a portal, which a server render does not draw, so the
// page's source is read: each confirm holds the warning, ungated, for the
// component decides.
test('the Void and the Record payment confirms both say it', () => {
  const page = readFileSync(new URL('../src/pages/InvoiceDetail.tsx', import.meta.url), 'utf8')
  const block = (start: string, end: string) => {
    const from = page.indexOf(start)
    assert.ok(from >= 0, `InvoiceDetail.tsx has no ${start}`)
    return page.slice(from, page.indexOf(end, from))
  }
  const warning = '<UnclearChargeWarning invoice={invoice} />'
  assert.ok(block('title="Void invoice"', '</TypedConfirmDialog>').includes(warning), 'Void confirm')
  assert.ok(block('<DialogTitle>{words.recordPayment}</DialogTitle>', '</DialogContent>').includes(warning), 'Record payment dialog')
})

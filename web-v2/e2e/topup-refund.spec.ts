import { test, expect, type Page } from '@playwright/test'
import { api, usdBalance } from './fixtures/api'
import { openedDialog } from './fixtures/dialog'
import { createCustomer, type Customer, type Invoice } from './fixtures/seed'

// Refunding a top-up's unused credit, and the buttons for money returned
// outside Stripe. The journey needs no Stripe: a top-up paid by recorded
// payment refunds as money returned another way. The mark and Record the loss
// need a failed card refund and a lost dispute, which only Stripe makes, so
// their server answers are stubbed in the browser; each test checks what the
// buttons send.

// A top-up of $100.00 of credit for $90.00, paid by a recorded payment.
async function paidTopup(): Promise<{ customer: Customer; invoice: Invoice }> {
  const customer = await createCustomer()
  const draft = await api<Invoice>('POST', '/invoices', {
    customer_id: customer.id,
    currency: 'USD',
    line_items: [{ description: 'Prepaid credit', line_type: 'add_on', quantity: 1, unit_amount_cents: 9000, commit_granted_cents: 10000 }],
  })
  const invoice = await api<Invoice>('POST', `/invoices/${draft.id}/record-payment`, { note: 'Wire E2E' })
  return { customer, invoice }
}

test('refund a top-up paid outside Stripe: all of its credit, returned another way', async ({ page }) => {
  const { customer, invoice } = await paidTopup()

  await page.goto(`/invoices/${invoice.id}`)
  await page.getByRole('button', { name: 'More invoice actions' }).click()
  const menu = page.getByRole('menu')
  await expect(menu.getByRole('menuitem', { name: 'Issue credit note' })).toHaveCount(0)
  await menu.getByRole('menuitem', { name: 'Refund unused credit' }).click()

  const dialog = page.getByRole('dialog', { name: 'Refund unused credit' })
  await expect(dialog).toContainText(`${customer.display_name} can still spend $100.00 of the credit this top-up bought.`)
  await expect(dialog).toContainText('Usage so far this period is kept back.')
  await expect(dialog.getByRole('radio', { name: 'All of it' })).toBeChecked()
  await expect(dialog).toContainText('Refund: $90.00 for $100.00 of credit.')
  await expect(dialog).toContainText('This top-up was paid outside Stripe, so pay the customer back yourself. Hardcount records $90.00 as returned another way.')
  await dialog.getByRole('button', { name: 'Refund $90.00' }).click()
  await expect(dialog).toBeHidden()

  const notes = await api<{ data: { credit_note_number: string; total_cents: number; out_of_band_amount_cents: number; refund_amount_cents: number; commit_retired_cents: number }[] }>(
    'GET', `/credit-notes?invoice_id=${invoice.id}`)
  expect(notes.data).toHaveLength(1)
  const note = notes.data[0]
  expect(note).toMatchObject({ total_cents: 9000, out_of_band_amount_cents: 9000, refund_amount_cents: 0, commit_retired_cents: 10000 })
  await expect(page.getByText('Refund recorded')).toBeVisible()
  await expect(page.getByText(`${note.credit_note_number} records $90.00 as returned another way and takes back $100.00 of credit.`)).toBeVisible()

  // The note is on the invoice, under Post-payment adjustments.
  await expect(page.getByText('$90.00 returned another way', { exact: true })).toBeVisible()

  // The balance drops to nothing, and the Bought row reads Taken back.
  const balance = usdBalance(await api<{ data: { currency: string; balance_cents: number }[] }>('GET', `/credits/balance/${customer.id}`))
  expect(balance.balance_cents).toBe(0)
  await page.goto(`/customers/${customer.id}`)
  const credits = page.locator('section').filter({ has: page.getByRole('heading', { name: 'Credit', exact: true }) })
  await expect(credits.getByText('Granted $100.00 · Used by invoices $0.00 · Taken back $100.00')).toBeVisible()
  await credits.getByRole('button', { name: 'Show 1 finished grant' }).click()
  const bought = credits.getByRole('row').filter({ hasText: 'Bought' })
  await expect(bought.getByText('Taken back', { exact: true })).toBeVisible()
  await expect(bought.getByText('Canceled')).toHaveCount(0)
})

// A credit note as the list API returns it, with a card refund that failed.
function failedRefundNote(invoiceId: string, customerId: string, over: Record<string, unknown> = {}) {
  const now = new Date().toISOString()
  return {
    id: 'cn_e2e_failed_refund', invoice_id: invoiceId, customer_id: customerId, credit_note_number: 'CN-E2E-FAIL', status: 'issued',
    reason: 'Goodwill', subtotal_cents: 5400, total_cents: 5400, refund_amount_cents: 5400, credit_amount_cents: 0,
    out_of_band_amount_cents: 0, refund_status: 'failed', currency: 'USD', issued_at: now, created_at: now,
    recorded_from_stripe: false, ...over,
  }
}

async function stubNoteList(page: Page, notes: unknown[]) {
  await page.route(url => url.pathname === '/v1/credit-notes', route => route.request().method() === 'GET'
    ? route.fulfill({ json: { data: notes, total: notes.length } })
    : route.fallback())
}

test('a failed card refund can be marked as returned another way, asking first', async ({ page }) => {
  const { customer, invoice } = await paidTopup()
  const failed = failedRefundNote(invoice.id, customer.id)
  await stubNoteList(page, [failed])
  const sent: string[] = []
  await page.route(url => url.pathname === `/v1/credit-notes/${failed.id}/mark-returned-another-way`, async route => {
    sent.push(route.request().method())
    await route.fulfill({ json: {
      ...failed, refund_amount_cents: 0, out_of_band_amount_cents: 5400, refund_status: 'none', returned_another_way_at: new Date().toISOString(),
    } })
  })

  // The invoice page lists the note whose card refund failed, with its buttons.
  await page.goto(`/invoices/${invoice.id}`)
  await expect(page.getByText('$54.00 → card (refund failed)')).toBeVisible()
  await expect(page.getByRole('button', { name: 'Retry refund' })).toBeVisible()
  await expect(page.getByRole('button', { name: 'Mark as returned another way' })).toBeVisible()

  await page.goto('/credit-notes')
  const row = page.getByRole('row').filter({ hasText: 'CN-E2E-FAIL' })
  // The failed state shows on the row; its actions are in the row's menu.
  await expect(row.getByText('refund failed', { exact: true })).toBeVisible()
  await row.getByRole('button', { name: 'Actions for CN-E2E-FAIL' }).click()
  await page.getByRole('menuitem', { name: 'Mark as returned another way' }).click()
  const confirm = page.getByRole('alertdialog', { name: 'Mark $54.00 as returned another way?' })
  await expect(confirm).toContainText("Use this once you have paid the customer back outside Stripe, or once the customer's bank returned the money in a dispute you lost.")
  await expect(confirm).toContainText('Hardcount stops trying the card and records $54.00 as returned another way on CN-E2E-FAIL.')
  await expect(confirm).toContainText("This can't be undone.")
  await confirm.getByRole('button', { name: 'Cancel' }).click()
  expect(sent).toHaveLength(0)
  await row.getByRole('button', { name: 'Actions for CN-E2E-FAIL' }).click()
  await page.getByRole('menuitem', { name: 'Mark as returned another way' }).click()
  await confirm.getByRole('button', { name: 'Mark as returned another way' }).click()
  await expect(confirm).toBeHidden()
  await expect(page.getByText('Marked as returned another way')).toBeVisible()
  await expect(page.getByText('CN-E2E-FAIL records $54.00 as returned another way.')).toBeVisible()
  expect(sent).toEqual(['POST'])
  await page.unrouteAll({ behavior: 'ignoreErrors' })
})

test('a lost dispute whose credit note is not written: Record the loss asks first and sends a key', async ({ page }) => {
  const { invoice } = await paidTopup()
  const disputeId = 'hc_dsp_e2e_loss'
  await page.route(url => url.pathname === `/v1/invoices/${invoice.id}`, async route => {
    if (route.request().method() !== 'GET') return route.fallback()
    const answer = await route.fetch()
    const body = await answer.json()
    body.invoice.attention = {
      severity: 'critical',
      reason: 'dispute_lost',
      code: 'payment.dispute_lost',
      message: "The customer's bank took back $90.00 after a lost dispute, and Hardcount has not recorded it yet.\nThe customer can still spend the credit it paid for.",
      actions: [{ code: 'record_dispute_loss', target_id: disputeId }],
    }
    await route.fulfill({ response: answer, json: body })
  })
  const now = new Date().toISOString()
  const dispute = {
    id: disputeId, invoice_id: invoice.id, stripe_dispute_id: 'du_e2e_loss', stripe_payment_intent_id: 'pi_e2e_loss',
    status: 'lost', amount_cents: 9000, currency: 'USD', opened_at: now, closed_at: now, livemode: false, created_at: now, updated_at: now,
  }
  const keys: (string | undefined)[] = []
  await page.route(url => url.pathname === `/v1/invoices/${invoice.id}/disputes/${disputeId}/record-loss`, async route => {
    keys.push(route.request().headers()['idempotency-key'])
    await route.fulfill({ json: { ...dispute, credit_note_id: 'cn_e2e_loss' } })
  })
  await page.route(url => url.pathname === '/v1/credit-notes/cn_e2e_loss', route => route.fulfill({
    json: { ...failedRefundNote(invoice.id, 'cus_e2e'), id: 'cn_e2e_loss', credit_note_number: 'CN-E2E-LOSS', total_cents: 9000, refund_amount_cents: 0, out_of_band_amount_cents: 9000, refund_status: 'none' },
  }))

  await page.goto(`/invoices/${invoice.id}`)
  await page.getByRole('button', { name: 'Record the loss' }).click()
  const confirm = page.getByRole('alertdialog', { name: 'Record the lost dispute?' })
  await expect(confirm).toContainText("Hardcount writes a credit note for the money the customer's bank took back that no credit note holds yet, and takes back the unused credit that money paid for. Nothing is sent to the card.")
  await confirm.getByRole('button', { name: 'Record the loss' }).click()
  await expect(confirm).toBeHidden()
  await expect(page.getByText('Loss recorded')).toBeVisible()
  await expect(page.getByText("CN-E2E-LOSS records $90.00 as returned by the customer's bank.")).toBeVisible()
  expect(keys).toHaveLength(1)
  expect(keys[0]).toBeTruthy()
  await page.unrouteAll({ behavior: 'ignoreErrors' })
})

// The preview's figures, as GET /v1/invoices/{id}/unused-credit answers them.
const preview = (over: Record<string, unknown> = {}) => ({
  currency: 'USD', unused_credit_cents: 10000, refund_cents: 9000, takes_all: false, room_cents: 9000, card_cents: 0,
  paid_by_card: false, refund_amount_cents: 0, out_of_band_amount_cents: 9000, already_returned_cents: 0, ...over,
})

async function openRefund(page: Page, invoiceId: string) {
  await page.goto(`/invoices/${invoiceId}`)
  await page.getByRole('button', { name: 'More invoice actions' }).click()
  await page.getByRole('menuitem', { name: 'Refund unused credit' }).click()
  return openedDialog(page, 'Refund unused credit')
}

// The page keeps the refund's key, as it does Issue credit note's: after an
// answer is lost, a try from the dialog opened again sends the same key, so
// the server answers it with the first try's note instead of a second refund.
test('a refund whose answer was lost sends the same key from the dialog opened again', async ({ page }) => {
  const { customer, invoice } = await paidTopup()
  const keys: (string | undefined)[] = []
  await page.route(url => url.pathname === '/v1/credit-notes', async route => {
    if (route.request().method() !== 'POST') return route.fallback()
    keys.push(route.request().headers()['idempotency-key'])
    if (keys.length === 1) return route.abort('failed')
    await route.fulfill({ status: 201, json: failedRefundNote(invoice.id, customer.id, {
      credit_note_number: 'CN-E2E-REFUND', total_cents: 9000, refund_amount_cents: 0, out_of_band_amount_cents: 9000, refund_status: 'none', commit_retired_cents: 10000,
    }) })
  })
  let dialog = await openRefund(page, invoice.id)
  await dialog.getByRole('button', { name: /^Refund \$/ }).click()
  await expect(dialog.getByText('Result unknown')).toBeVisible()
  await dialog.getByRole('button', { name: 'Cancel' }).click()
  await expect(dialog).toBeHidden()
  // Opened again on the same page, which keeps the key.
  await page.getByRole('button', { name: 'More invoice actions' }).click()
  await page.getByRole('menuitem', { name: 'Refund unused credit' }).click()
  dialog = page.getByRole('dialog', { name: 'Refund unused credit' })
  await dialog.getByRole('button', { name: /^Refund \$/ }).click()
  await expect(page.getByText('Refund recorded')).toBeVisible()
  expect(keys).toHaveLength(2)
  expect(keys[0]).toBeTruthy()
  expect(keys[1]).toBe(keys[0])
  await page.unrouteAll({ behavior: 'ignoreErrors' })
})

test('a failed read of the part’s figures says so, with Retry', async ({ page }) => {
  const { invoice } = await paidTopup()
  let failPart = true
  await page.route(url => url.pathname === `/v1/invoices/${invoice.id}/unused-credit`, route => {
    const part = new URL(route.request().url()).searchParams.has('credit_cents')
    if (part && failPart) return route.fulfill({ status: 500, json: { error: { type: 'api_error', code: 'internal_error', message: 'an internal error occurred' } } })
    return route.fulfill({ json: part ? preview({ refund_cents: 2700, out_of_band_amount_cents: 2700 }) : preview() })
  })
  const dialog = await openRefund(page, invoice.id)
  await dialog.getByRole('radio', { name: 'Part of it' }).check()
  await dialog.getByLabel(/Credit to take back/).fill('30')
  await expect(dialog.getByRole('button', { name: 'Retry' })).toBeVisible()
  failPart = false
  await dialog.getByRole('button', { name: 'Retry' }).click()
  await expect(dialog.getByRole('button', { name: 'Refund $27.00' })).toBeEnabled()
  await page.unrouteAll({ behavior: 'ignoreErrors' })
})

// A part that takes the last of the payment moves the dialog to All of it,
// which is read again, and Refund waits for that read.
test('moving to All of it reads its figures again, and Refund waits for them', async ({ page }) => {
  const { invoice } = await paidTopup()
  let allReads = 0
  let release: () => void = () => {}
  await page.route(url => url.pathname === `/v1/invoices/${invoice.id}/unused-credit`, async route => {
    if (new URL(route.request().url()).searchParams.has('credit_cents')) {
      return route.fulfill({ json: preview({ takes_all: true, refused: { code: 'validation_error', message: 'send retire_all.' } }) })
    }
    allReads++
    if (allReads === 2) await new Promise<void>(r => { release = r })
    return route.fulfill({ json: preview() })
  })
  const dialog = await openRefund(page, invoice.id)
  await expect(dialog.getByRole('button', { name: 'Refund $90.00' })).toBeEnabled()
  await dialog.getByRole('radio', { name: 'Part of it' }).check()
  await dialog.getByLabel(/Credit to take back/).fill('100')
  await expect(dialog.getByRole('radio', { name: 'All of it' })).toBeChecked()
  await expect.poll(() => allReads).toBe(2)
  await expect(dialog.getByRole('button', { name: 'Refund $90.00' })).toBeDisabled()
  release()
  await expect(dialog.getByRole('button', { name: 'Refund $90.00' })).toBeEnabled()
  await page.unrouteAll({ behavior: 'ignoreErrors' })
})

// Home's line opens the list filtered; once nothing matches, the list says so
// and offers to clear the filter.
test('the invoice list filtered by attention with nothing left says no invoice matches', async ({ page }) => {
  await page.route(url => url.pathname === '/v1/invoices' && url.searchParams.get('attention') === 'outside_return_unrecorded', route =>
    route.fulfill({ json: { data: [], total: 0 } }))
  await page.goto('/invoices?attention=outside_return_unrecorded')
  await expect(page.getByText('No invoices match “Refund or lost dispute not recorded”')).toBeVisible()
  await page.getByRole('button', { name: 'Clear filters' }).click()
  await expect(page).toHaveURL(/\/invoices$/)
  await page.unrouteAll({ behavior: 'ignoreErrors' })
})

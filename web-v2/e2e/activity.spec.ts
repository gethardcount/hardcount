import path from 'node:path'
import { test, expect, type Locator, type Page } from '@playwright/test'
import { api, apiListAll, uniq } from './fixtures/api'
import { billedCustomer, createCustomer, createPlan, type Customer, type Subscription } from './fixtures/seed'

// Screenshots of the activity cards, for a person to compare before and after
// a change to activity lines (ADR-128). They are not a pass/fail check: the
// spec checks only that each card renders.
//
// Shots go to activity-shots/<surface>-<width>.png. CI uploads them as the
// activity-shots artifact (README.md says how to fetch them).

const WIDTHS = [1440, 390]
const SHOTS_DIR = path.join(import.meta.dirname, '..', 'activity-shots')

interface Person extends Customer { email: string }

// A story makes its data, then opens its pages and takes two shots on each.
test.describe.configure({ timeout: 120_000 })

// The call the dashboard makes, on the signed-in person's session, so the
// activity row names that person. api() uses the secret key, so its rows name
// the API key.
async function asPerson<T>(page: Page, method: string, apiPath: string, body?: unknown): Promise<T> {
  const res = await page.request.fetch(`/v1${apiPath}`, { method, data: body })
  const text = await res.text()
  if (!res.ok()) throw new Error(`${method} /v1${apiPath} as the signed-in person returned ${res.status()}: ${text}`)
  return (text ? JSON.parse(text) : undefined) as T
}

function subscribe(customerId: string, planId: string): Promise<Subscription> {
  const id = uniq()
  return api<Subscription>('POST', '/subscriptions', {
    code: `e2e-act-${id}`,
    display_name: `E2E Activity ${id}`,
    customer_id: customerId,
    plan_id: planId,
  })
}

// Emails are sent by a background worker. Waits until none is still queued,
// so the shots show what happened to each one.
async function waitForEmailsSent(customerId: string) {
  await expect.poll(async () => {
    const emails = await apiListAll<{ status: string }>(`/customers/${customerId}/sent-emails`)
    return emails.filter(e => e.status === 'pending').length
  }, { message: 'no email is still queued', timeout: 60_000 }).toBe(0)
}

function card(page: Page, title: string | RegExp): Locator {
  return page.getByRole('main').locator('[data-slot="card"]').filter({ has: page.getByText(title, { exact: true }) })
}

// Takes one shot at each width. The dashboard scrolls inside <main>, so a
// card below the fold would be cut off; the viewport grows to the page's
// height first.
async function atEachWidth(page: Page, name: string, shoot: (file: string) => Promise<unknown>) {
  for (const width of WIDTHS) {
    let height = 900
    for (let i = 0; i < 3; i++) {
      await page.setViewportSize({ width, height })
      const needed = await page.getByRole('main').evaluate(el => el.scrollHeight)
      if (needed <= height) break
      height = needed
    }
    await shoot(path.join(SHOTS_DIR, `${name}-${width}.png`))
  }
}

async function shootCard(page: Page, target: Locator, name: string) {
  await expect(target).toBeVisible()
  await atEachWidth(page, name, file => target.screenshot({ path: file, animations: 'disabled' }))
}

test('activity shots: an unpaid final invoice through emails, a credit note and an offline payment (invoice, Sent emails)', async ({ page }) => {
  // A cancel invoices the usage so far, with no card on file.
  const billed = await billedCustomer()
  const customer = billed.customer as Person
  const invoice = billed.invoice

  await asPerson(page, 'POST', `/invoices/${invoice.id}/send`, { email: customer.email })
  const note = await api<{ id: string }>('POST', '/credit-notes', {
    invoice_id: invoice.id,
    reason: 'Billing error',
    auto_issue: true,
    lines: [{ description: 'Billing error', quantity: 1, unit_amount_cents: 1000 }],
  })
  await asPerson(page, 'POST', `/credit-notes/${note.id}/send`, { email: customer.email })
  // Before the payment: an email still queued when the invoice is paid is
  // not sent, and whether that happens would depend on timing.
  await waitForEmailsSent(customer.id)
  await asPerson(page, 'POST', `/invoices/${invoice.id}/record-payment`, { note: 'Wire 1042' })
  await waitForEmailsSent(customer.id)

  await page.goto(`/invoices/${invoice.id}`)
  await shootCard(page, card(page, 'Activity'), 'invoice')
  await page.goto(`/customers/${customer.id}`)
  const sent = card(page, /^Sent emails/)
  await expect(sent).toContainText(/Sent emails \(\d+\)/)
  await shootCard(page, sent, 'sent-emails')
})

test('activity shots: a cancellation (subscription)', async ({ page }) => {
  const plan = await createPlan()
  const customer = (await createCustomer()) as Person
  const sub = await subscribe(customer.id, plan.id)

  await asPerson(page, 'POST', `/subscriptions/${sub.id}/cancel`)

  await page.goto(`/subscriptions/${sub.id}`)
  await shootCard(page, card(page, 'Activity'), 'subscription')
})

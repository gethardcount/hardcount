import { test, expect, type Page, type Response } from '@playwright/test'
import { api, uniq } from './fixtures/api'
import {
  createCustomer, createSubscription, subscribedCustomer,
  type Invoice, type Plan, type Subscription,
} from './fixtures/seed'

// Changing a subscription through the screen: its plan and its end. Each
// journey does what an operator does, then reads the API and checks that the
// page and the toast show what the API holds. One test per kind of change.

// The subscription fields these journeys read, beyond the shared fixture's.
interface Sub extends Subscription {
  plan_id: string
  pending_plan_id?: string
  pending_plan_effective_at?: string
  current_billing_period_end?: string
  next_billing_at?: string
  cancel_at_period_end?: boolean
  cancel_effective_at?: string
  canceled_at?: string
}
function getSub(id: string) {
  return api<Sub>('GET', `/subscriptions/${id}`)
}

async function subscriptionInvoices(id: string): Promise<Invoice[]> {
  return (await api<{ data: Invoice[] }>('GET', `/invoices?subscription_id=${id}`)).data
}

// A monthly USD plan whose base fee is billed at the start of each period.
function planBilledInAdvance(baseCents: number): Promise<Plan> {
  const id = uniq()
  return api<Plan>('POST', '/plans', {
    code: `e2e-adv-${id}`,
    name: `E2E Advance ${id}`,
    currency: 'USD',
    billing_interval: 'monthly',
    base_amount_cents: baseCents,
    base_bill_timing: 'in_advance',
  })
}

// The workspace time zone: the dashboard prints every date in it.
async function workspaceZone(): Promise<string> {
  return (await api<{ timezone?: string }>('GET', '/settings')).timezone || 'UTC'
}

// A calendar date as the dashboard prints it: "Nov 18, 2026".
function day(iso: string, timeZone: string): string {
  return new Date(iso).toLocaleDateString('en-US', { year: 'numeric', month: 'short', day: 'numeric', timeZone })
}

// The next API call the page makes with this method to a path ending in `path`.
function apiCall(page: Page, method: string, path: RegExp): Promise<Response> {
  return page.waitForResponse(r => r.request().method() === method && path.test(new URL(r.url()).pathname))
}

// Toasts render outside the page's main region.
function toasts(page: Page) {
  return page.getByRole('region', { name: /^Notifications/ })
}

function planCard(page: Page) {
  return page.getByRole('main').locator('[data-slot="card"]').filter({ has: page.locator('[data-slot="card-title"]', { hasText: /^Plan$/ }) })
}

// The "Billing cycle" cell of the summary card and its value.
function summaryCell(page: Page, label: string) {
  return page.getByRole('main').getByText(label, { exact: true }).locator('..')
}

// The date the summary card gives for the next renewal: the API's next
// billing date.
function renewsOn(sub: Sub, zone: string): string {
  return day(sub.next_billing_at ?? sub.current_billing_period_end!, zone)
}

test('a change of plan at renewal charges nothing and shows as pending until canceled', async ({ page }) => {
  const small = await planBilledInAdvance(4900)
  const bigger = await planBilledInAdvance(9900)
  const customer = await createCustomer()
  const subscription = await createSubscription(customer.id, bigger.id)
  const zone = await workspaceZone()
  const periodEnd = day((await getSub(subscription.id)).current_billing_period_end!, zone)

  await page.goto(`/subscriptions/${subscription.id}`)
  const card = planCard(page)
  const dialog = page.getByRole('dialog', { name: 'Change plan' })

  // A plan change applies at the end of the current period, which the dialog
  // names: nothing is charged; the plan card shows the pending plan and its
  // date until the change is canceled.
  await card.getByRole('button', { name: 'Change plan', exact: true }).click()
  await expect(dialog.getByText(`The new plan starts at the end of the current period, ${periodEnd}.`, { exact: false })).toBeVisible()
  await expect(dialog.getByRole('checkbox')).toHaveCount(0)
  await dialog.getByRole('button', { name: 'Select a plan...' }).click()
  await page.getByRole('option', { name: new RegExp(small.code) }).click()
  const scheduling = apiCall(page, 'POST', /\/schedule-plan-change$/)
  await dialog.getByRole('button', { name: 'Schedule change', exact: true }).click()
  const laterRes = await scheduling
  expect(laterRes.ok()).toBe(true)
  const later = (await laterRes.json()) as Sub
  expect(later.id).toBe(subscription.id)
  expect(later.plan_id).toBe(bigger.id)
  expect(later.pending_plan_id).toBe(small.id)
  const effectiveOn = day(later.pending_plan_effective_at!, zone)
  await expect(toasts(page).getByText(`The new plan starts ${effectiveOn}.`, { exact: true })).toBeVisible()

  const pending = await getSub(subscription.id)
  expect([pending.plan_id, pending.pending_plan_id]).toEqual([bigger.id, small.id])
  expect(day(pending.pending_plan_effective_at!, zone)).toBe(effectiveOn)
  expect(await subscriptionInvoices(subscription.id)).toHaveLength(1)
  const row = card
  await expect(row).toContainText(bigger.name)
  await expect(row.getByText(`→ ${small.name}`, { exact: true })).toBeVisible()
  await expect(row).toContainText(effectiveOn)

  await row.getByRole('button', { name: 'Cancel change', exact: true }).click()
  await expect(toasts(page).getByText('Pending plan change canceled', { exact: true })).toBeVisible()
  const cleared = await getSub(subscription.id)
  expect([cleared.plan_id, cleared.pending_plan_id ?? null, cleared.pending_plan_effective_at ?? null]).toEqual([bigger.id, null, null])
  await expect(row).not.toContainText(small.name)
  await expect(row.getByRole('button', { name: 'Cancel change', exact: true })).toHaveCount(0)
})

test('cancel at period end shows its date and can be undone; cancel now needs CANCEL typed and reads "Ended"', async ({ page }) => {
  const { subscription } = await subscribedCustomer()
  const zone = await workspaceZone()
  const before = await getSub(subscription.id)

  await page.goto(`/subscriptions/${subscription.id}`)
  const main = page.getByRole('main')
  const billingCycle = summaryCell(page, 'Billing cycle')
  await expect(billingCycle).toContainText(`Renews ${renewsOn(before, zone)}`)
  const choice = page.getByRole('alertdialog', { name: 'Cancel subscription' })

  // At period end: the API keeps it active with a cancel date, and the page
  // names that date until Undo clears it.
  await main.getByRole('button', { name: 'Cancel', exact: true }).click()
  await expect(choice.getByRole('radio', { name: /^At period end/ })).toBeChecked()
  const scheduling = apiCall(page, 'POST', /\/schedule-cancel$/)
  await choice.getByRole('button', { name: 'Schedule cancellation' }).click()
  expect((await scheduling).ok()).toBe(true)
  const scheduled = await getSub(subscription.id)
  expect([scheduled.status, scheduled.cancel_at_period_end]).toEqual(['active', true])
  const cancelsOn = day(scheduled.cancel_effective_at!, zone)
  await expect(toasts(page).getByText(`Cancels at the end of the current period, ${cancelsOn}.`, { exact: true })).toBeVisible()
  await expect(main.getByText(`it doesn't renew on ${cancelsOn}.`, { exact: false })).toBeVisible()
  await expect(billingCycle).toContainText(`Cancels ${cancelsOn}`)

  const undoing = apiCall(page, 'DELETE', /\/scheduled-cancel$/)
  await main.getByRole('button', { name: 'Undo', exact: true }).click()
  expect((await undoing).ok()).toBe(true)
  await expect(toasts(page).getByText('Cancellation undone', { exact: true })).toBeVisible()
  const undone = await getSub(subscription.id)
  expect([undone.status, undone.cancel_at_period_end ?? false, undone.cancel_effective_at ?? null]).toEqual(['active', false, null])
  // The notice is gone (the Activity list keeps its "Cancellation scheduled"
  // entry, so look for the notice's own words and button).
  await expect(main.getByText(`it doesn't renew on ${cancelsOn}.`, { exact: false })).toHaveCount(0)
  await expect(main.getByRole('button', { name: 'Undo', exact: true })).toHaveCount(0)
  await expect(billingCycle).toContainText(`Renews ${renewsOn(undone, zone)}`)

  // Immediately: the typed confirm stays disabled until CANCEL is typed.
  await main.getByRole('button', { name: 'Cancel', exact: true }).click()
  await choice.getByRole('radio', { name: /^Immediately/ }).click()
  await choice.getByRole('button', { name: 'Cancel immediately…' }).click()
  const confirm = page.getByRole('alertdialog', { name: 'Cancel subscription now' })
  const cancelNow = confirm.getByRole('button', { name: 'Cancel subscription now' })
  await expect(cancelNow).toBeDisabled()
  await confirm.getByLabel('Type CANCEL to confirm').fill('CANCE')
  await expect(cancelNow).toBeDisabled()
  await confirm.getByLabel('Type CANCEL to confirm').fill('CANCEL')
  const canceling = apiCall(page, 'POST', /\/cancel$/)
  await cancelNow.click()
  expect((await canceling).ok()).toBe(true)
  await expect(toasts(page).getByText('Subscription canceled', { exact: true })).toBeVisible()

  const canceled = await getSub(subscription.id)
  expect(canceled.status).toBe('canceled')
  const endedOn = day(canceled.canceled_at!, zone)
  await expect(billingCycle).toContainText(`Canceled ${endedOn}`)
  await expect(main.getByText(/Renews/)).toHaveCount(0)

  await page.goto(`/subscriptions?search=${encodeURIComponent(subscription.code)}`)
  await expect(page.getByRole('row').filter({ hasText: subscription.display_name })).toContainText(`Ended ${endedOn}`)
})

// The server sends at most 100 subscriptions of a status, with the real count.
// A failed read is an error with Retry: shown as an empty list, it told
// operators a paying customer had no subscription.
test('the customer page counts the subscriptions it did not load, and says when a read failed', async ({ page }) => {
  const customer = await createCustomer()
  const active = await createSubscription(customer.id, (await planBilledInAdvance(500)).id)
  const canceled = await createSubscription(customer.id, (await planBilledInAdvance(500)).id)
  await api('POST', `/subscriptions/${canceled.id}/cancel`)
  let failing = false
  await page.route(url => url.pathname === '/v1/subscriptions' && url.searchParams.get('customer_id') === customer.id, async route => {
    const status = new URL(route.request().url()).searchParams.get('status')
    if (failing && status === 'active') return route.fulfill({ status: 500, body: '{}' })
    if (status !== 'canceled') return route.fallback()
    const response = await route.fetch()
    return route.fulfill({ response, json: { ...(await response.json()), total: 150 } })
  })
  await page.goto(`/customers/${customer.id}`)
  const main = page.getByRole('main')
  await expect(main.getByText('Subscriptions (151)', { exact: true })).toBeVisible()
  await expect(main.getByRole('button', { name: '150 past subscriptions' })).toBeVisible()
  await expect(main.getByText('Showing 2 of 151.', { exact: true })).toBeVisible()

  failing = true
  await page.reload()
  // The Subscriptions card and Upcoming invoices each say so.
  const failed = main.getByRole('alert').filter({ hasText: "Couldn't load this customer's subscriptions" })
  await expect(failed).toHaveCount(2)
  await expect(main.getByText('Loading…')).toHaveCount(0)
  await expect(main.getByText(/^No active subscriptions/)).toHaveCount(0)
  failing = false
  await failed.first().getByRole('button', { name: 'Retry' }).click()
  await expect(failed).toHaveCount(0)
  await expect(main.getByRole('link', { name: active.display_name })).toBeVisible()
})

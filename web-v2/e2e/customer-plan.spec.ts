import { test, expect } from '@playwright/test'
import { api } from './fixtures/api'
import { createCustomer, createPlan, putOnPlan } from './fixtures/seed'

// The customer page's Plan card: the plan the customer is on, and the plans
// they had before.

// The server sends at most 100 ended records, with the real count. A failed
// read is an error with Retry: shown as an empty card, it told operators a
// paying customer had no plan.
test('the customer page counts the past plans it did not load, and says when a read failed', async ({ page }) => {
  const customer = await createCustomer()
  await putOnPlan(customer.id, (await createPlan()).id)
  await api('DELETE', `/customers/${customer.id}/plan`)
  const plan = await createPlan()
  await putOnPlan(customer.id, plan.id)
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
  await expect(main.getByRole('button', { name: '150 past plans' })).toBeVisible()
  await expect(main.getByText('Showing 2 of 151.', { exact: true })).toBeVisible()

  failing = true
  await page.reload()
  // The Plan card and Upcoming invoices each say so.
  const failed = main.getByRole('alert').filter({ hasText: "Couldn't load this customer's plan" })
  await expect(failed).toHaveCount(2)
  await expect(main.getByText('Loading…')).toHaveCount(0)
  await expect(main.getByText('Not on a plan yet.')).toHaveCount(0)
  await expect(main.getByText(/^Not on a plan\. Put the customer on one/)).toHaveCount(0)
  failing = false
  await failed.first().getByRole('button', { name: 'Retry' }).click()
  await expect(failed).toHaveCount(0)
  await expect(main.getByRole('link', { name: plan.name })).toBeVisible()
})

// A billing failure shows on the customer page with its retry, where the
// subscription page used to show it.
test('a failing plan shows its billing failure and Retry billing on the customer page', async ({ page }) => {
  const customer = await createCustomer()
  const sub = await putOnPlan(customer.id, (await createPlan()).id)
  await page.route(url => url.pathname === '/v1/subscriptions' && url.searchParams.get('customer_id') === customer.id && url.searchParams.get('status') === 'active', async route => {
    const response = await route.fetch()
    const body = await response.json() as { data: Record<string, unknown>[] }
    body.data[0].billing_failure = {
      attempts: 2, max_attempts: 8, parked: false, last_error: 'The tax provider did not answer.',
      failed_at: new Date().toISOString(),
    }
    return route.fulfill({ response, json: body })
  })
  let retried = ''
  await page.route(url => url.pathname.endsWith('/retry-billing'), async route => {
    retried = new URL(route.request().url()).pathname
    return route.fulfill({ status: 409, json: { error: { type: 'invalid_request_error', code: 'billing_not_failing', message: 'nothing to retry' } } })
  })
  await page.goto(`/customers/${customer.id}`)
  const failure = page.getByRole('main').getByText('Billing failed (attempt 2 of 8)')
  await expect(failure).toBeVisible()
  await expect(page.getByRole('main').getByText('The tax provider did not answer.')).toBeVisible()
  await page.getByRole('main').getByRole('button', { name: 'Retry billing' }).click()
  await expect.poll(() => retried).toBe(`/v1/subscriptions/${sub.id}/retry-billing`)
})

// The plan page lists the customers on it, and the customer page ends the
// plan after END is typed: the customer keeps their record, has no plan,
// and the ended plan shows under past plans.
test('the customer page ends a plan after END is typed, and the plan page lists who is on it', async ({ page }) => {
  const customer = await createCustomer()
  const plan = await createPlan()
  await putOnPlan(customer.id, plan.id)

  await page.goto(`/plans/${plan.id}`)
  const onIt = page.getByRole('main').locator('[data-slot="card"]').filter({ has: page.getByText('Customers on this plan (1)', { exact: true }) })
  await expect(onIt.getByRole('row').filter({ hasText: customer.display_name })).toBeVisible()

  await page.goto(`/customers/${customer.id}`)
  const main = page.getByRole('main')
  await main.getByRole('button', { name: 'End plan' }).click()
  const dialog = page.getByRole('alertdialog', { name: 'End plan now' })
  const confirm = dialog.getByRole('button', { name: 'End plan now' })
  await expect(confirm).toBeDisabled()
  await dialog.getByLabel(/^Type END to confirm/).fill('END')
  await confirm.click()
  await expect(dialog).toBeHidden()
  await expect(page.getByText('Plan ended', { exact: true })).toBeVisible()

  const after = await api<{ plan_id: string | null }>('GET', `/customers/${customer.id}`)
  expect(after.plan_id).toBeNull()
  await expect(main.getByRole('button', { name: '1 past plan' })).toBeVisible()
  await expect(main.getByRole('button', { name: 'End plan' })).toHaveCount(0)
})

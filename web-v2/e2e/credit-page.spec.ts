import { test, expect } from '@playwright/test'
import { api, usd } from './fixtures/api'
import { createCustomer, type Invoice } from './fixtures/seed'

// The customer's credit page at their cost link, and where the seller finds
// its address. The suite's server has no Stripe, so its answer offers no
// purchase: the test that buys adds the offer, as a server with Stripe gives
// it. The purchase and its refusals are tested in Go.

async function creditToken(customerId: string): Promise<string> {
  return (await api<{ token: string }>('POST', `/customers/${customerId}/rotate-cost-dashboard-token`)).token
}

test('Generate URL shows the credit page’s address', async ({ page }) => {
  const customer = await createCustomer()
  await page.goto(`/customers/${customer.id}`)
  await page.getByRole('button', { name: 'Generate URL' }).click()
  await page.getByRole('alertdialog').getByRole('button', { name: 'Generate URL' }).click()
  await expect(page.getByText(/\/credit\/hc_pcd_[0-9a-f]{64}$/)).toBeVisible()
})

test.describe('the customer, with no sign-in', () => {
  test.use({ storageState: { cookies: [], origins: [] } })

  test('the page shows the credit left, and no Buy credit when a purchase would be refused', async ({ page }) => {
    const customer = await createCustomer()
    await api('POST', '/credits/grant', { customer_id: customer.id, currency: 'USD', amount_cents: 2500, description: 'E2E credit on the credit page' })
    await page.goto(`/credit/${await creditToken(customer.id)}`)
    await expect(page.getByRole('heading', { level: 1, name: 'Your credit' })).toBeVisible()
    // The suite runs in test mode, which the page says.
    await expect(page.getByRole('status')).toHaveText('Test mode — this page is a test, and no real payment will be collected.')
    await expect(page.getByRole('definition').filter({ hasText: usd(2500) })).toBeVisible()
    await expect(page.getByRole('button', { name: 'Buy credit' })).toHaveCount(0)
  })

  test('Buy credit shows a refusal as the server words it, and opens the top-up’s page', async ({ page }) => {
    const customer = await createCustomer()
    const token = await creditToken(customer.id)
    await page.route(`**/v1/public/cost-dashboard/${token}`, async route => {
      const answer = await route.fetch()
      await route.fulfill({ response: answer, json: { ...(await answer.json()), purchase: { currency: 'USD', min_amount_cents: 500 } } })
    })
    await page.goto(`/credit/${token}`)
    await expect(page.getByRole('definition').filter({ hasText: usd(0) })).toBeVisible()
    const amount = page.getByLabel('Amount (USD)')
    await expect(amount).toHaveValue('5.00')
    const buy = page.getByRole('button', { name: 'Buy credit' })

    await amount.fill('4.99')
    await buy.click()
    await expect(page.getByRole('alert')).toHaveText('The smallest purchase is $5.00.')

    // The server refuses: purchases are off, or Stripe is missing.
    await amount.fill('20')
    const asked = page.waitForResponse(r => r.request().method() === 'POST' && new URL(r.url()).pathname.endsWith('/topups'))
    await buy.click()
    const refusal = await asked
    expect(refusal.status()).toBe(409)
    await expect(page.getByRole('alert')).toHaveText((await refusal.json()).error.message)

    // A purchase the server starts opens the top-up's page.
    const topup = await api<Invoice>('POST', '/invoices', {
      customer_id: customer.id,
      currency: 'USD',
      line_items: [{ description: 'Prepaid credit', line_type: 'add_on', quantity: 1, unit_amount_cents: 2000, commit_granted_cents: 2000 }],
    })
    let sent: unknown
    await page.route(`**/v1/public/cost-dashboard/${token}/topups`, async route => {
      sent = route.request().postDataJSON()
      await route.fulfill({ status: 201, json: { url: `/invoice/${topup.public_token}` } })
    })
    await buy.click()
    await expect(page.getByRole('heading', { level: 1, name: 'Buy prepaid credit' })).toBeVisible()
    expect(sent).toEqual({ amount_cents: 2000 })
  })

  test('a bad link reads as an invalid link', async ({ page }) => {
    await page.goto('/credit/hc_pcd_does_not_exist')
    await expect(page.getByRole('heading', { level: 1, name: 'This link isn’t valid' })).toBeVisible()
  })
})

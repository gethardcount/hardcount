import { test, expect } from '@playwright/test'

// The events list is answered by the browser: 60 events, so there are two
// pages, with every delivery status.
test('webhook events: each status, a failed refresh keeps the list, and a later page stays still', async ({ page }) => {
  const STATUSES = ['delivered', 'failed', 'pending', 'no_endpoints']
  const event = (n: number) => ({
    id: `hc_whevt_e2e${n}`, livemode: false, event_type: 'invoice.paid', payload: {},
    created_at: '2026-12-01T10:00:00Z', delivery_status: STATUSES[n % 4],
  })
  let fail = false
  const asked: number[] = []
  await page.route(url => url.pathname === '/v1/webhook-endpoints/events', r => {
    const offset = Number(new URL(r.request().url()).searchParams.get('offset'))
    asked.push(offset)
    if (fail) return r.fulfill({ status: 503, json: { error: { type: 'api_error', message: 'unavailable' } } })
    return r.fulfill({ json: { data: Array.from({ length: Math.min(50, 60 - offset) }, (_, i) => event(offset + i)), total: 60 } })
  })

  await page.goto('/webhooks/events')
  await expect(page.getByText('Showing 1–50 of 60 events, newest first.', { exact: true })).toBeVisible()
  for (const [n, label] of ['Delivered', 'Failed', 'In progress', 'Not sent'].entries()) {
    await expect(page.getByRole('row').filter({ hasText: event(n).id }).first()).toContainText(label)
  }

  // Page 1 reads again every 10 seconds. A read that fails says so and keeps
  // the list.
  fail = true
  const notice = page.getByRole('status').filter({ hasText: "Couldn't refresh the events." })
  await expect(notice).toBeVisible({ timeout: 25_000 })
  await expect(page.getByText(event(0).id, { exact: true })).toBeVisible()
  fail = false
  await notice.getByRole('button', { name: 'Retry', exact: true }).click()
  await expect(notice).toHaveCount(0)

  await page.getByLabel('Go to next page').click()
  await expect(page.getByText('Showing 51–60 of 60 events, newest first.', { exact: true })).toBeVisible()
  await expect(page.getByText(event(59).id, { exact: true })).toBeVisible()
  const reads = asked.length
  await page.waitForTimeout(11_000)
  expect(asked.length, 'a later page is not read again by itself').toBe(reads)

  // The pager leads back.
  await page.getByLabel('Go to previous page').click()
  await expect(page.getByText(event(0).id, { exact: true })).toBeVisible()
})

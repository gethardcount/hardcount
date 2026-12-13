import { test, expect } from '@playwright/test'
import { api, uniq } from './fixtures/api'
import { createCustomer, putOnPlan, type Meter, type Plan } from './fixtures/seed'

// A row you cannot click shows no hand. On a customer's page, a meter's row
// in the usage card opens only when more than one price took the meter's
// usage; with one, it is a disabled button. Neither row sets a cursor of its
// own: the hand comes from index.css, which skips disabled controls.
test('a meter row you cannot open shows no hand; one you can does', async ({ page }) => {
  const id = uniq()
  const one = await api<Meter>('POST', '/meters', { event_name: `e2e_cursor_one_${id}`, name: `E2E Cursor one price ${id}`, unit: 'call' })
  const two = await api<Meter>('POST', '/meters', { event_name: `e2e_cursor_two_${id}`, name: `E2E Cursor two prices ${id}`, unit: 'call' })
  const plan = await api<Plan>('POST', '/plans', {
    code: `e2e-cursor-${id}`, name: `E2E Cursor plan ${id}`, currency: 'USD',
    prices: [
      { meter_id: one.id, unit_amount_cents: '1' },
      { meter_id: two.id, dimension_match: { model: 'a' }, unit_amount_cents: '1' },
      { meter_id: two.id, dimension_match: { model: 'b' }, unit_amount_cents: '2' },
    ],
  })
  const customer = await createCustomer()
  await putOnPlan(customer.id, plan.id)
  const send = (meter: Meter, dimensions?: Record<string, string>) => api('POST', '/usage-events', {
    external_customer_id: customer.external_id, event_name: meter.event_name, quantity: '1', dimensions, idempotency_key: `e2e_${uniq()}`,
  })
  // Sends until the period counts each event: one sent before the plan's
  // start on the database's clock is stored and not counted.
  await expect.poll(async () => {
    await Promise.all([send(one), send(two, { model: 'a' }), send(two, { model: 'b' })])
    const usage = await api<{ meters: { meter_id: string; prices: unknown[] }[] }>('GET', `/customers/${customer.id}/usage`)
    return usage.meters.map(m => `${m.meter_id}:${m.prices.length}`).sort()
  }).toEqual([`${one.id}:1`, `${two.id}:2`].sort())

  await page.goto(`/customers/${customer.id}`)
  const row = (meter: Meter) => page.getByRole('button', { name: new RegExp(meter.name) })
  await expect(row(one)).toBeDisabled()
  await expect(row(two)).toBeEnabled()
  expect(await row(one).evaluate(e => getComputedStyle(e).cursor)).toBe('default')
  expect(await row(two).evaluate(e => getComputedStyle(e).cursor)).toBe('pointer')
})

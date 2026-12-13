import { test, expect, type Page } from '@playwright/test'
import { api, uniq } from './fixtures/api'
import { openedDialog } from './fixtures/dialog'
import { createCustomer, putOnPlan, type Meter, type Plan } from './fixtures/seed'

// Home lists usage no price bills. Its "Add price" opens the plan's Add price
// dialog filled in with the line's meter and labels and "From now" chosen;
// once a price takes the usage, the line leaves the list. What a line holds
// and when it leaves are tested in Go (internal/api/usage_unpriced_e2e_test.go).

// Home's list, all of it: other specs add lines to the same account.
async function homeList(page: Page) {
  await page.goto('/')
  const card = page.getByRole('region', { name: 'Usage no price bills' })
  await expect(card).toBeVisible()
  const showAll = card.getByRole('button', { name: /^Show all \d+$/ })
  if (await showAll.isVisible()) await showAll.click()
  return (plan: Plan, meter: Meter) =>
    card.getByTestId('unpriced-line').filter({ hasText: plan.name }).filter({ hasText: meter.name })
}

test('Add price on a Home line opens the dialog filled in; saved from now, the line leaves the list', async ({ page }) => {
  const id = uniq()
  const priced = await api<Meter>('POST', '/meters', { event_name: `e2e_unpriced_${id}`, name: `E2E Unpriced tokens ${id}`, unit: 'token' })
  const other = await api<Meter>('POST', '/meters', { event_name: `e2e_unpriced_other_${id}`, name: `E2E Unpriced calls ${id}`, unit: 'call' })
  const plan = await api<Plan>('POST', '/plans', {
    code: `e2e-unpriced-${id}`, name: `E2E Unpriced plan ${id}`, currency: 'USD',
    prices: [{ meter_id: priced.id, dimension_match: { model: 'a' }, unit_amount_cents: '2' }],
  })
  const customer = await createCustomer()
  await putOnPlan(customer.id, plan.id)
  // Sends the event again until its answer carries the status. Ingest flags
  // nothing while the plan's start is still ahead of the database's clock
  // (usage.PriceSet.Ahead), and a container's clock can lag the host's by
  // more than the moment since putOnPlan. An event with no status is stored
  // and not listed, so the line counts only the flagged one.
  const send = (meter: Meter, quantity: string, status: string, dimensions?: Record<string, string>) =>
    expect.poll(async () => (await api<{ billing_status?: string }>('POST', '/usage-events', {
      external_customer_id: customer.external_id, event_name: meter.event_name, quantity, dimensions, idempotency_key: `e2e_${uniq()}`,
    })).billing_status).toBe(status)
  await send(priced, '500', 'no_price', { model: 'b' })
  await send(other, '7', 'not_on_plan')

  // No price of the plan takes model b.
  let line = (await homeList(page))(plan, priced)
  await expect(line).toContainText('The plan prices this meter, but no price of it takes these events')
  await expect(line).toContainText('500 token · 1 customer')
  await expect(line).toContainText('No provider cost recorded')
  await line.getByRole('button', { name: 'Add price' }).click()

  let dialog = await openedDialog(page, 'Add price')
  await expect(dialog.getByText(`${priced.name} (${priced.event_name})`, { exact: true })).toBeVisible()
  await expect(dialog.getByLabel('Label 1 key')).toHaveValue('model')
  await expect(dialog.getByLabel('Label 1 value')).toHaveValue('b')
  await expect(dialog.getByLabel('Label 2 key')).toHaveCount(0)
  await expect(dialog.getByRole('radio', { name: 'From now' })).toBeChecked()
  // A tokens meter's rate is typed per 1M tokens, as the rate card shows it.
  // A rate typed for one unit does not carry to a meter of another unit.
  const pickMeter = async (from: Meter, to: Meter) => {
    await dialog.getByRole('button', { name: `${from.name} (${from.event_name})` }).click()
    await page.getByPlaceholder('Search...', { exact: true }).fill(to.event_name)
    await page.getByRole('option', { name: `${to.name} (${to.event_name})` }).click()
  }
  await dialog.getByLabel('Price per 1M tokens ($)').fill('3')
  await pickMeter(priced, other)
  await expect(dialog.getByLabel('Price per call ($)')).toHaveValue('')
  await pickMeter(other, priced)
  await expect(dialog.getByLabel('Price per 1M tokens ($)')).toHaveValue('')
  await dialog.getByLabel('Price per 1M tokens ($)').fill('3')
  const adding = page.waitForResponse(r => r.request().method() === 'POST' && /\/plans\/[^/]+\/prices$/.test(new URL(r.url()).pathname))
  await dialog.getByRole('button', { name: 'Add price' }).click()
  const added = await adding
  expect(added.status()).toBe(201)
  expect(added.request().postDataJSON()).toMatchObject({ meter_id: priced.id, dimension_match: { model: 'b' }, unit_amount_cents: '0.0003', effective: 'from_now' })
  await expect(dialog).toBeHidden()
  // Closing the dialog drops the link's query, so a reload opens no dialog.
  await expect(page).toHaveURL(new RegExp(`/plans/${plan.id}$`))

  // The new price takes model b from now, so its line has left. The plan has
  // no price on the other meter: the dialog opens with the meter and no
  // labels.
  const lineOf = await homeList(page)
  await expect(lineOf(plan, priced)).toHaveCount(0)
  line = lineOf(plan, other)
  await expect(line).toContainText('The plan has no price for this meter')
  await expect(line).toContainText('No labels')
  await line.getByRole('button', { name: 'Add price' }).click()
  dialog = await openedDialog(page, 'Add price')
  await expect(dialog.getByText(`${other.name} (${other.event_name})`, { exact: true })).toBeVisible()
  await expect(dialog.getByLabel('Label 1 key')).toHaveCount(0)
  await expect(dialog.getByRole('radio', { name: 'From now' })).toBeChecked()
  await dialog.getByRole('button', { name: 'Cancel' }).click()
  await expect(dialog).toBeHidden()
  await expect(page).toHaveURL(new RegExp(`/plans/${plan.id}$`))
})

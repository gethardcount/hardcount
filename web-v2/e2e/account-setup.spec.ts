import { test, expect, type Locator, type Page, type Response } from '@playwright/test'
import { api, apiListAll, usd, uniq } from './fixtures/api'
import { openedDialog } from './fixtures/dialog'
import { createCustomer, createPlan, putOnPlan, tokensMeter, type Plan } from './fixtures/seed'

// Setting up what you sell and how you collect, through the screen: a meter,
// a plan and the plan's price; and a ready-made recipe, updating its plan
// from the list, and another plan from the list.
// Each journey makes its own data, does the job on screen, then reads the API
// and checks that the page shows what the API holds. One test per kind of
// setup. The arithmetic behind the amounts is tested in Go.

// This file's tests run in order, in one worker: a recipe installs once per
// account, and the update test works on the plan the install test made.
test.describe.configure({ mode: 'default' })

// The API fields these journeys read, beyond the shared fixture's.
interface PlanPrice {
  id: string
  meter_id: string
  dimension_match: Record<string, string>
  unit_amount_cents: string
}
interface PriceWrite extends PlanPrice {
  effective: 'now' | 'next_period' | 'from_now'
}
interface Meter {
  id: string
  event_name: string
  name: string
  unit: string
}
interface PlanDetail extends Plan {
  currency: string
  prices: PlanPrice[]
  used: boolean
  price_list?: { key: string; version: string; markup_percent: string; providers: string[] }
}
interface UpdateLine { kind: string; price_id?: string; dimension_match: Record<string, string>; list_unit_amount_cents?: string }
interface UpdateCostLine { kind: string; model: string; token_type: string; list_unit_cost_cents: string }
interface UpdatePreview {
  to: { version: string }
  effective: 'now' | 'next_period'
  prices: { changes: UpdateLine[]; left_alone: UpdateLine[]; follows_list: UpdateLine[] }
  costs: { left_alone: UpdateCostLine[]; follows_list: UpdateCostLine[] }
  up_to_date: boolean
  fingerprint: string
}
interface Preview {
  lines: { line_type: string; description: string; unit_amount_cents: number; amount_cents: number }[]
  totals: { currency: string; amount_cents: number }[]
}
interface RecipeInstance {
  id: string
  recipe_key: string
  overrides: Record<string, unknown>
  created_objects: { meter_ids?: string[]; price_ids?: string[]; plan_ids?: string[] }
}
interface RecipePrice { meter: string; provider: string; dimension_match: Record<string, string>; unit_amount_cents: string }
interface RecipeListItem {
  key: string
  name: string
  overridable: { key: string; default?: unknown }[]
  plans: { prices: RecipePrice[] }[]
  instantiated?: RecipeInstance
}
interface RecipePreview {
  objects: {
    meters: { name: string; unit: string }[]
    plans: {
      code: string; name: string; currency: string
      prices: RecipePrice[]
    }[]
  }
}
function escapeRegExp(s: string): string {
  return s.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
}

// The next API call the page makes with this method to a path matching `path`.
function apiCall(page: Page, method: string, path: RegExp): Promise<Response> {
  return page.waitForResponse(r => r.request().method() === method && path.test(new URL(r.url()).pathname))
}

// Toasts render outside the page's main region.
function toasts(page: Page) {
  return page.getByRole('region', { name: /^Notifications/ })
}

function card(page: Page, title: string) {
  return page.getByRole('main').locator('[data-slot="card"]').filter({ has: page.getByText(title, { exact: true }) })
}

// A form field whose label is not tied to its input: the block holding the
// label text and the control.
function field(scope: Locator, label: string | RegExp) {
  return scope.getByText(label, { exact: true }).locator('..')
}

// Picks an option in a searchable picker that is already open.
async function pick(page: Page, search: string, option: string | RegExp) {
  await page.getByPlaceholder('Search...', { exact: true }).fill(search)
  await page.getByRole('option', { name: option }).click()
}

// Adds a price to the plan whose page is open, through its dialog, and
// returns the API's answer.
async function addPriceOnPage(page: Page, meterName: string, labels: [string, string][], fill: (dialog: Locator) => Promise<void>): Promise<PriceWrite> {
  const prices = page.getByRole('main').locator('[data-slot="card"]').filter({ has: page.getByText(/^Usage prices \(\d+\)$/) })
  await prices.getByRole('button', { name: 'Add price' }).click()
  const dialog = await openedDialog(page, 'Add price')
  await dialog.getByRole('button', { name: 'Select a meter…' }).click()
  await pick(page, meterName, new RegExp(`^${escapeRegExp(meterName)} \\(`))
  for (const [i, [k, v]] of labels.entries()) {
    await dialog.getByRole('button', { name: 'Add label' }).click()
    await dialog.getByLabel(`Label ${i + 1} key`).fill(k)
    await dialog.getByLabel(`Label ${i + 1} value`).fill(v)
  }
  await fill(dialog)
  const adding = apiCall(page, 'POST', /\/plans\/[^/]+\/prices$/)
  await dialog.getByRole('button', { name: 'Add price' }).click()
  const res = await adding
  expect(res.status()).toBe(201)
  await expect(dialog).toBeHidden()
  return (await res.json()) as PriceWrite
}

test('create a meter and a plan, then price the meter on the plan; the change applies at once while no one has subscribed', async ({ page }) => {
  const id = uniq()
  const meterName = `E2E UI calls ${id}`
  const meterKey = `e2e_ui_calls_${id}`
  const planName = `E2E UI plan ${id}`
  const planCode = `e2e-ui-plan-${id}`

  // Saving opens the meter's page, which says no plan
  // prices it yet.
  await page.goto('/pricing?tab=meters')
  await page.getByRole('button', { name: 'Add Meter' }).click()
  const meterDialog = await openedDialog(page, 'Create meter')
  await field(meterDialog, 'Name').getByRole('textbox').fill(meterName)
  await field(meterDialog, 'Event name').getByRole('textbox').fill(meterKey)
  await field(meterDialog, 'Unit Label').getByRole('textbox').fill('call')
  const creatingMeter = apiCall(page, 'POST', /\/meters$/)
  await meterDialog.getByRole('button', { name: 'Create meter' }).click()
  const meterRes = await creatingMeter
  expect(meterRes.status()).toBe(201)
  const meter = (await meterRes.json()) as Meter
  expect([meter.event_name, meter.name, meter.unit]).toEqual([meterKey, meterName, 'call'])
  await expect(toasts(page).getByText('Meter created', { exact: true })).toBeVisible()
  await expect(page).toHaveURL(new RegExp(`/meters/${meter.id}$`))
  await expect(card(page, 'Plans that price this meter (0)')).toContainText("No plan prices this meter, so its usage isn't billed.")

  // A plan in the account's currency; saving opens the plan's page.
  await page.goto('/pricing')
  await page.getByRole('button', { name: 'Add Plan' }).click()
  const planDialog = await openedDialog(page, 'Create plan')
  await expect(planDialog.getByText(/Its prices are in USD, the account's currency\./)).toBeVisible()
  await field(planDialog, 'Plan Name').getByRole('textbox').fill(planName)
  await planDialog.getByLabel('Code', { exact: true }).fill(planCode)
  const creatingPlan = apiCall(page, 'POST', /\/plans$/)
  await planDialog.getByRole('button', { name: 'Create plan' }).click()
  const planRes = await creatingPlan
  expect(planRes.status()).toBe(201)
  const created = (await planRes.json()) as PlanDetail
  await expect(toasts(page).getByText('Plan created', { exact: true })).toBeVisible()
  await expect(page).toHaveURL(new RegExp(`/plans/${created.id}$`))
  expect([created.name, created.code, created.currency, created.prices, created.used])
    .toEqual([planName, planCode, 'USD', [], false])

  // A price of $0.002 a call. No one has subscribed, so it applies at once,
  // and the card says so before the save.
  const prices = card(page, 'Usage prices (0)')
  await expect(prices.getByTestId('plan-prices-notice')).toHaveText('No one has subscribed to this plan yet, so price changes apply at once.')
  const written = await addPriceOnPage(page, meterName, [], async dialog => {
    await dialog.getByLabel(/^Price per call/).fill('0.002')
  })
  // The dialog sends the rate in cents, exactly: $0.002 is 0.2 cents.
  expect([written.meter_id, written.dimension_match, written.unit_amount_cents, written.effective]).toEqual([meter.id, {}, '0.2', 'now'])
  await expect(toasts(page).getByText('Price saved.', { exact: true })).toBeVisible()
  const row = card(page, 'Usage prices (1)').getByTestId('plan-price-row')
  await expect(row).toHaveText(`${meterName}${meterKey}All events$0.002 / call`)

  // The plans list counts the price; the meter's page lists the plan.
  await page.goto('/pricing')
  const planRow = page.getByRole('row').filter({ hasText: planCode })
  await expect(planRow.getByRole('cell')).toHaveText([planName, planCode, 'Active', '1'])
  await page.goto(`/meters/${meter.id}`)
  const pricedBy = card(page, 'Plans that price this meter (1)')
  await expect(pricedBy).toContainText(planName)
  await expect(pricedBy).toContainText('All events')
  await expect(pricedBy).toContainText('$0.002 / call')
})

// The customer page's upcoming invoice shows the total the API previews, and
// the sum of its usage lines.
async function expectUpcomingInvoiceMatchesAPI(page: Page, customerId: string): Promise<Preview> {
  const preview = await api<Preview>('POST', '/invoices/create_preview', { customer_id: customerId })
  expect(preview.totals).toHaveLength(1)
  await page.goto(`/customers/${customerId}`)
  const upcoming = page.getByRole('main').locator('section').filter({ has: page.getByRole('heading', { name: 'Upcoming invoices' }) })
  const usage = preview.lines.filter(l => l.line_type === 'usage')
  await expect(upcoming.getByText('Projected total', { exact: true }).locator('..')).toContainText(usd(preview.totals[0].amount_cents))
  await expect(upcoming.getByText(`└ Usage (${usage.length} meter${usage.length === 1 ? '' : 's'})`).locator('..')).toContainText(usd(usage.reduce((sum, l) => sum + l.amount_cents, 0)))
  return preview
}

function usageRate(preview: Preview): number[] {
  return preview.lines.filter(l => l.line_type === 'usage').map(l => l.unit_amount_cents)
}

// The forms used to change what was typed and save it with a success toast:
// a number box read "9,50" its own way, and two labels with one name saved
// as one. Each is now refused under its box, and nothing is sent.
test('the price and plan forms refuse an amount they cannot read, under its box, and send nothing', async ({ page }) => {
  const id = uniq()
  const meter = await api<Meter>('POST', '/meters', { event_name: `e2e_strict_${id}`, name: `E2E Strict ${id}`, unit: 'unit' })
  const plan = await api<PlanDetail>('POST', '/plans', { code: `e2e-strict-${id}`, name: `E2E Strict plan ${id}`, currency: 'USD' })
  const writes: string[] = []
  page.on('request', r => {
    if (['POST', 'PATCH'].includes(r.method()) && /\/v1\/plans(\/|$)/.test(new URL(r.url()).pathname)) writes.push(`${r.method()} ${new URL(r.url()).pathname}`)
  })

  await page.goto(`/plans/${plan.id}`)
  const prices = page.getByRole('main').locator('[data-slot="card"]').filter({ has: page.getByText(/^Usage prices \(\d+\)$/) })
  await prices.getByRole('button', { name: 'Add price' }).click()
  const dialog = await openedDialog(page, 'Add price')
  await dialog.getByRole('button', { name: 'Select a meter…' }).click()
  await pick(page, meter.name, new RegExp(`^${escapeRegExp(meter.name)} \\(`))

  // "9,50" is not read as 9.50, 950 or nothing: the box says why.
  await dialog.getByLabel(/^Price per unit/).fill('9,50')
  // Two labels with one name: the second is refused, not merged into one.
  for (const [i, v] of ['gpt-4o', 'gpt-4o-mini'].entries()) {
    await dialog.getByRole('button', { name: 'Add label' }).click()
    await dialog.getByLabel(`Label ${i + 1} key`).fill('model')
    await dialog.getByLabel(`Label ${i + 1} value`).fill(v)
  }
  await dialog.getByRole('button', { name: 'Add price' }).click()
  await expect(dialog.getByText('Use a point for decimals, not a comma: for example 0.01.', { exact: true })).toBeVisible()
  await expect(dialog.getByLabel(/^Price per unit/)).toHaveAttribute('aria-invalid', 'true')
  await expect(dialog.getByText('"model" is already label 1. A price matches each label name once.', { exact: true })).toBeVisible()
  await expect(dialog.getByLabel('Label 2 key')).toHaveAttribute('aria-invalid', 'true')
  await dialog.getByRole('button', { name: 'Remove label 2' }).click()

  await dialog.getByRole('button', { name: 'Cancel' }).click()
  await expect(dialog).toBeHidden()

  // A new plan with no name is refused on its box.
  await page.goto('/pricing')
  await page.getByRole('button', { name: 'Add Plan' }).click()
  const create = await openedDialog(page, 'Create plan')
  await create.getByLabel('Code', { exact: true }).fill(`e2e-strict-new-${id}`)
  await create.getByRole('button', { name: 'Create plan' }).click()
  await expect(create.getByText('Enter a plan name.', { exact: true })).toBeVisible()
  await create.getByRole('button', { name: 'Cancel' }).click()

  // Nothing reached the server, and the plan is as it was.
  expect(writes).toEqual([])
  const stored = await api<PlanDetail>('GET', `/plans/${plan.id}`)
  expect(stored.prices).toEqual([])
})

test('a plan with a subscriber says a price change asks when it counts, and the upcoming invoice shows what the API previews', async ({ page }) => {
  const id = uniq()
  const meter = await api<Meter>('POST', '/meters', {
    event_name: `e2e_notice_${id}`, name: `E2E Notice calls ${id}`, unit: 'call',
  })
  const plan = await api<PlanDetail>('POST', '/plans', {
    code: `e2e-notice-${id}`, name: `E2E Notice plan ${id}`, currency: 'USD',
    prices: [{ meter_id: meter.id, unit_amount_cents: '2' }],
  })
  const customer = await createCustomer()
  await putOnPlan(customer.id, plan.id)
  await api('POST', '/usage-events', { external_customer_id: customer.external_id, event_name: meter.event_name, quantity: '500', idempotency_key: `e2e_${uniq()}` })

  await page.goto(`/plans/${plan.id}`)
  await expect(card(page, 'Usage prices (1)').getByTestId('plan-prices-notice')).toHaveText(
    "When you change a price, you choose when it counts: from each customer's next billing period, or from now. A subscriber who joins this plan after a change, by subscribing or moving to it, pays the new prices from then, unless the same subscription was on this plan earlier in that billing period.")

  // The plan's rate, 2 cents a call.
  expect(usageRate(await expectUpcomingInvoiceMatchesAPI(page, customer.id))).toEqual([2])
})

test('on a used plan a price counts from the next period unless from now is picked; a from-now clash with a price being removed names it and how to remove it', async ({ page }) => {
  const id = uniq()
  const meter = await api<Meter>('POST', '/meters', {
    event_name: `e2e_from_now_${id}`, name: `E2E From-now calls ${id}`, unit: 'call',
  })
  const plan = await api<PlanDetail>('POST', '/plans', {
    code: `e2e-from-now-${id}`, name: `E2E From-now plan ${id}`, currency: 'USD',
    prices: [{ meter_id: meter.id, unit_amount_cents: '2' }, { meter_id: meter.id, dimension_match: { model: 'b' }, unit_amount_cents: '3' }],
  })
  await putOnPlan((await createCustomer()).id, plan.id)
  // Removed from the next period: this period still bills it, and the page
  // no longer lists it.
  const waiting = plan.prices.find(p => p.dimension_match.model === 'b')!
  await api('DELETE', `/plans/${plan.id}/prices/${waiting.id}`)

  await page.goto(`/plans/${plan.id}`)
  const prices = card(page, 'Usage prices (1)')
  await prices.getByRole('button', { name: 'Edit price' }).click()
  const change = await openedDialog(page, 'Change price')
  await expect(change.getByRole('radio', { name: "From each customer's next billing period" })).toBeChecked()
  await change.getByRole('radio', { name: 'From now' }).check()
  await change.getByLabel(/^Price per call/).fill('4')
  const changing = apiCall(page, 'PATCH', /\/plans\/[^/]+\/prices\/[^/]+$/)
  await change.getByRole('button', { name: 'Save' }).click()
  const changed = await changing
  expect(changed.request().postDataJSON()).toMatchObject({ unit_amount_cents: '400', effective: 'from_now' })
  expect(((await changed.json()) as PriceWrite).effective).toBe('from_now')
  await expect(toasts(page).getByText('Price saved. It counts from now.', { exact: true })).toBeVisible()

  // A one-label price ties with the waiting one from now: refused, and the
  // notice says what clashed and how to remove that price from now.
  await prices.getByRole('button', { name: 'Add price' }).click()
  const add = await openedDialog(page, 'Add price')
  await add.getByRole('button', { name: 'Select a meter…' }).click()
  await pick(page, meter.name, new RegExp(`^${escapeRegExp(meter.name)} \\(`))
  await add.getByRole('button', { name: 'Add label' }).click()
  await add.getByLabel('Label 1 key').fill('token_type')
  await add.getByLabel('Label 1 value').fill('input')
  await add.getByLabel(/^Price per call/).fill('5')
  await add.getByRole('radio', { name: 'From now' }).check()
  const refused = apiCall(page, 'POST', /\/plans\/[^/]+\/prices$/)
  await add.getByRole('button', { name: 'Add price' }).click()
  expect((await refused).status()).toBe(409)
  const clash = add.getByRole('alert').filter({ hasText: 'Clashes with a price being removed' })
  await expect(clash).toContainText(`Price ${waiting.id} is still billed this period and could take the same events as this price.`)
  await clash.getByText('How to remove it from now', { exact: true }).click()
  await expect(clash.getByText(`DELETE /v1/plans/${plan.id}/prices/${waiting.id}?effective=from_now`, { exact: true })).toBeVisible()

  // From the next period the waiting price is gone, so the same price saves.
  await add.getByRole('radio', { name: "From each customer's next billing period" }).check()
  await expect(clash).toBeHidden()
  const adding = apiCall(page, 'POST', /\/plans\/[^/]+\/prices$/)
  await add.getByRole('button', { name: 'Add price' }).click()
  const added = await adding
  expect(added.status()).toBe(201)
  expect(added.request().postDataJSON().effective).toBeUndefined()
  await expect(add).toBeHidden()

  // A removal from now sends it in the query.
  await card(page, 'Usage prices (2)').getByTestId('plan-price-row').filter({ hasNotText: 'token_type' }).getByRole('button', { name: 'Remove price' }).click()
  const remove = await openedDialog(page, 'Remove price?')
  await remove.getByRole('radio', { name: 'From now' }).check()
  await expect(remove.getByText("From now, its events go to another price of the plan that matches them, or aren't billed if none does. Events before now keep this price.", { exact: true })).toBeVisible()
  const removing = apiCall(page, 'DELETE', /\/plans\/[^/]+\/prices\/[^/]+$/)
  await remove.getByRole('button', { name: 'Remove price' }).click()
  expect(new URL((await removing).url()).searchParams.get('effective')).toBe('from_now')
  await expect(toasts(page).getByText('Price removed. It stops counting from now.', { exact: true })).toBeVisible()
  await expect(card(page, 'Usage prices (1)').getByTestId('plan-price-row')).toContainText('token_type')
})

test('install a recipe: the preview lists what it will create for the providers ticked at the markup typed, the install creates it once, and installing again changes nothing', async ({ page }) => {
  const KEY = 'ai_models'
  const listed = (await api<{ data: RecipeListItem[] }>('GET', '/recipes')).data.find(r => r.key === KEY)
  expect(listed, `${KEY} is a bundled recipe`).toBeDefined()
  const recipe = listed!
  const dialog = page.getByRole('dialog', { name: recipe.name })
  let instance: RecipeInstance

  // A recipe installs once per workspace. On a re-run against the same
  // database it is already installed, and only the checks after this
  // block apply.
  if (!recipe.instantiated) {
    // The install reuses the meter, so no other spec can make it meanwhile.
    await tokensMeter()
    const id = uniq()
    const planName = `E2E AI ${id}`
    const planCode = `e2e_ai_${id}`
    await page.goto('/pricing?tab=recipes')
    // The card shows the recipe's name, never its internal key.
    await expect(card(page, recipe.name).getByText(KEY)).toHaveCount(0)
    await card(page, recipe.name).getByRole('button', { name: 'Configure' }).click()
    await dialog.getByLabel('Plan name', { exact: true }).fill(planName)
    await dialog.getByLabel('Plan ID', { exact: true }).fill(planCode)
    await dialog.getByLabel('Markup (%)', { exact: true }).fill('25')
    // Both providers start ticked. With none ticked nothing can be sent.
    const providers = dialog.getByRole('group', { name: 'Providers' })
    const anthropic = providers.getByRole('checkbox', { name: 'Anthropic' })
    const openai = providers.getByRole('checkbox', { name: 'OpenAI' })
    await expect(anthropic).toBeChecked()
    await expect(openai).toBeChecked()
    await anthropic.uncheck()
    await openai.uncheck()
    await expect(dialog.getByText('Tick at least one provider.', { exact: true })).toBeVisible()
    await expect(dialog.getByRole('button', { name: 'Preview', exact: true })).toBeDisabled()
    await anthropic.check()

    // The preview lists what the API says the install will create, with
    // the plan name and code just typed.
    const previewing = apiCall(page, 'POST', new RegExp(`/recipes/${KEY}/preview$`))
    await dialog.getByRole('button', { name: 'Preview', exact: true }).click()
    const previewRes = await previewing
    expect(previewRes.ok()).toBe(true)
    expect(previewRes.request().postDataJSON()).toMatchObject({ providers: ['anthropic'] })
    const { objects } = (await previewRes.json()) as RecipePreview
    expect(objects.plans.map(p => [p.name, p.code])).toEqual([[planName, planCode]])
    const section = (label: string | RegExp) => field(dialog, label).getByRole('listitem')
    await expect(section('Meters')).toHaveText(objects.meters.map(m => `· ${m.name} (${m.unit})`))
    const labels = (m: Record<string, string>) => Object.entries(m ?? {}).map(([k, v]) => `${k}=${v}`).join(', ')
    // Each price is its list price plus the 25% typed, for Anthropic's
    // prices only. The server's own tests check the exact decimals; this
    // checks the fields reach it.
    const list = new Map(recipe.plans[0].prices.filter(p => p.provider === 'anthropic')
      .map(p => [labels(p.dimension_match), Number(p.unit_amount_cents)]))
    await expect(anthropic.locator('..')).toContainText(`${list.size} prices`)
    expect(objects.plans[0].prices.length).toBe(list.size)
    for (const p of objects.plans[0].prices) {
      expect(Number(p.unit_amount_cents), labels(p.dimension_match)).toBeCloseTo(list.get(labels(p.dimension_match))! * 1.25, 14)
    }
    // A long list's label ends with how many it holds.
    await expect(section(/^Prices\s*\(\d+\)$/)).toHaveText(objects.plans.flatMap(plan => plan.prices).map(p =>
      new RegExp(`^· ${escapeRegExp(p.meter + (labels(p.dimension_match) ? ` (${labels(p.dimension_match)})` : ''))} — `)))
    await expect(section('Plan')).toHaveText(objects.plans.map(p =>
      `· ${p.name} — ${p.currency}`))
    // A recipe creates only the catalog: no webhook endpoint (ADR-130 §15).
    expect(Object.keys(objects).sort()).toEqual(['meters', 'plans'])

    // No spec makes a plan the default for new customers, so the install
    // offers it ticked. Unticked here: a default would put every customer
    // the other specs create on this plan.
    const newCustomers = dialog.getByRole('checkbox', { name: 'New customers get this plan' })
    await expect(newCustomers).toBeChecked()
    await newCustomers.uncheck()

    // Install: the page lands on the new plan.
    const installing = apiCall(page, 'POST', new RegExp(`/recipes/${KEY}/instantiate$`))
    await dialog.getByRole('button', { name: 'Install recipe' }).click()
    const installRes = await installing
    expect(installRes.status()).toBe(201)
    expect(installRes.request().postDataJSON()).toMatchObject({ default_for_new_customers: false, providers: ['anthropic'] })
    instance = (await installRes.json()) as RecipeInstance
    await expect(toasts(page).getByText(`Installed ${recipe.name}`, { exact: true })).toBeVisible()
    const planId = instance.created_objects.plan_ids?.[0]
    await expect(page).toHaveURL(new RegExp(`/plans/${planId}$`))
    const plan = await api<PlanDetail>('GET', `/plans/${planId}`)
    expect([plan.name, plan.code, [...new Set(plan.prices.map(p => p.meter_id))], plan.prices.map(p => p.id)])
      .toEqual([planName, planCode, instance.created_objects.meter_ids, instance.created_objects.price_ids])
    // The install wrote the prices the preview showed, and kept the markup.
    const rate = (ps: { dimension_match: Record<string, string>; unit_amount_cents: string }[]) =>
      Object.fromEntries(ps.map(p => [labels(p.dimension_match), p.unit_amount_cents]))
    expect(rate(plan.prices)).toEqual(rate(objects.plans[0].prices))
    expect(instance.overrides.markup_percent).toBe('25')
    await expect(page.getByRole('heading', { level: 1, name: planName, exact: true })).toBeVisible()
    const prices = card(page, `Usage prices (${plan.prices.length})`)
    await expect(prices).toContainText(objects.meters[0].name)
    // The install made only catalog objects.
    expect(Object.keys(instance.created_objects).sort()).toEqual(['meter_ids', 'plan_ids', 'price_ids'])
    // It also saved Anthropic's provider costs at the list's rates: the
    // markup is on what customers pay, not on what you pay.
    type Cost = { provider: string; model: string; token_type: string; unit_cost_cents: string }
    const costs = await apiListAll<Cost>('/provider-costs')
    const opusInput = recipe.plans[0].prices.find(p => p.provider === 'anthropic'
      && p.dimension_match.model === 'claude-opus-4.5' && p.dimension_match.token_type === 'input')!
    expect(costs.find(c => c.provider === 'anthropic' && c.model === 'claude-opus-4.5' && c.token_type === 'input')?.unit_cost_cents)
      .toBe(opusInput.unit_amount_cents)
    expect(costs.filter(c => c.provider === 'openai'), 'OpenAI was not taken').toEqual([])
  } else {
    instance = recipe.instantiated
  }
  // An install records only the settings it was given; the rest kept
  // their defaults.
  const planName = String(instance.overrides.plan_name ?? recipe.overridable.find(o => o.key === 'plan_name')?.default)

  // The recipe reads as installed, with the settings it was installed
  // with, and cannot be installed again from the page.
  await page.goto('/pricing?tab=recipes')
  const installed = card(page, recipe.name)
  await expect(installed.getByText('Installed', { exact: true })).toBeVisible()
  // The settings are fixed once installed, so the card no longer offers them.
  const n = recipe.overridable.length
  await expect(installed.getByText(`${n} setting${n !== 1 ? 's' : ''} set at install`, { exact: true })).toBeVisible()
  await installed.getByRole('button', { name: 'View' }).click()
  await expect(dialog.getByText('Installed with these settings', { exact: true })).toBeVisible()
  await expect(dialog.getByText("Set at install and fixed here. On the plan's page you can rename the plan and edit its prices. Its currency and plan ID cannot change.", { exact: true })).toBeVisible()
  await expect(dialog.getByLabel('Plan name', { exact: true })).toHaveValue(planName)
  await expect(dialog.getByLabel('Plan name', { exact: true })).toBeDisabled()
  await expect(dialog.getByLabel('Markup (%)', { exact: true })).toHaveValue(String(instance.overrides.markup_percent ?? '0'))
  // The providers were chosen at install; they are not offered again, and
  // no preview is offered, since one could list prices the plan lacks.
  await expect(dialog.getByRole('group', { name: 'Providers' })).toHaveCount(0)
  await expect(dialog.getByRole('button', { name: 'Preview', exact: true })).toHaveCount(0)
  await expect(dialog.getByRole('button', { name: 'Already installed' })).toBeDisabled()
  await dialog.getByRole('button', { name: 'Cancel' }).click()

  // Installing again through the API returns the same install and makes
  // nothing new, also with another markup (ADR-085).
  const again = await api<RecipeInstance>('POST', `/recipes/${KEY}/instantiate`, { overrides: { markup_percent: 50 } })
  expect([again.id, again.overrides.markup_percent]).toEqual([instance.id, instance.overrides.markup_percent])
  const instances = (await api<{ data: RecipeInstance[] }>('GET', '/recipes/instances')).data
  expect(instances.filter(i => i.recipe_key === KEY).map(i => i.id)).toEqual([instance.id])
  // The list shows the newest plans first, so a plan the second install
  // made would be on its first page; the install's own plan, made on an
  // earlier run, may be older than that page and is read by its id.
  const planIDs = instance.created_objects.plan_ids ?? []
  const plans = (await api<{ data: PlanDetail[] }>('GET', '/plans')).data
  expect(plans.filter(p => p.name === planName && !planIDs.includes(p.id))).toEqual([])
  const own = await Promise.all(planIDs.map(id => api<PlanDetail>('GET', `/plans/${id}`)))
  expect(own.map(p => p.name)).toEqual([planName])
  const meters = (await api<{ data: Meter[] }>('GET', '/meters')).data
  expect(meters.filter(m => m.event_name === 'tokens').map(m => m.id)).toEqual(instance.created_objects.meter_ids)
})

// The plan the install above made is updated from the list on its page. Each
// run moves the markup (30, then 35, then 30), so the update has rates to
// change. A person's edited price and changed cost are left alone, with the
// reason; a price typed to the list's rate follows the list again.
test('update the installed plan from its price list: the dialog lists what changes and what stays and why, previews again when the plan moved, and the update writes what it showed', async ({ page }) => {
  const recipe = (await api<{ data: RecipeListItem[] }>('GET', '/recipes')).data.find(r => r.key === 'ai_models')!
  const planId = recipe.instantiated?.created_objects.plan_ids?.[0]
  expect(planId, 'the install test above installed ai_models').toBeDefined()
  // A subscriber makes the plan used, so the dialog asks when the update counts.
  await putOnPlan((await createCustomer()).id, planId!)
  const before = await api<PlanDetail>('GET', `/plans/${planId}`)
  const list = before.price_list!
  const markup = list.markup_percent === '30' ? '35' : '30'
  const edited = before.prices.find(p =>
    Object.keys(p.dimension_match).length === 2 && p.dimension_match.model === 'claude-opus-4.5' && p.dimension_match.token_type === 'output')!
  const haikuIn = { provider: 'anthropic', model: 'claude-haiku-4.5', token_type: 'input' }
  await api('PATCH', `/plans/${planId}/prices/${edited.id}`, { unit_amount_cents: '0.0042' })
  await api('PUT', '/provider-costs', { ...haikuIn, unit_cost_cents: '0.00009' })
  const previewAt = (m: string) => page.waitForResponse(r => r.request().method() === 'POST' &&
    /\/update-prices\/preview$/.test(new URL(r.url()).pathname) && r.request().postDataJSON()?.markup_percent === m)
  const updates: Response[] = []
  page.on('response', r => { if (r.request().method() === 'POST' && /\/update-prices$/.test(new URL(r.url()).pathname)) updates.push(r) })
  const followsSentence = (p: UpdatePreview) => {
    const [n, m] = [p.prices.follows_list.length, p.costs.follows_list.length]
    const what = [n && `${n} price${n === 1 ? '' : 's'}`, m && `${m} cost${m === 1 ? '' : 's'}`].filter(Boolean).join(' and ')
    return `${what} already ${n + m === 1 ? 'matches' : 'match'} the list and will follow it again.`
  }

  // The plan's page names the list, version, markup and providers.
  await page.goto(`/plans/${planId}`)
  const listCard = page.getByRole('main').locator('[data-slot="card"]').filter({ hasText: 'Made from the price list' })
  await expect(listCard).toContainText(`Made from the price list “${recipe.name}”, version ${list.version}, at a ${list.markup_percent}% markup, for Anthropic.`)
  await listCard.getByRole('button', { name: 'Update prices' }).click()
  const dialog = await openedDialog(page, 'Update prices from the price list')

  // At another markup every price the list wrote changes. The person's
  // price and cost are left alone, under the reason in plain words.
  const shown = previewAt(markup)
  await dialog.getByLabel('Markup (%)', { exact: true }).fill(markup)
  const first = (await (await shown).json()) as UpdatePreview
  await expect(dialog.getByText(`Prices to change (${first.prices.changes.length})`, { exact: true })).toBeVisible()
  await expect(dialog.getByText(/^Edited by you \(\d+\)$/)).toBeVisible()
  await expect(dialog.getByRole('listitem').filter({ hasText: 'claude-opus-4.5 · output' })).toContainText("yours $42.00 / 1M tokens, the list's $")
  await expect(dialog.getByRole('listitem').filter({ hasText: 'Cost: Anthropic · claude-haiku-4.5 · input' })).toContainText('yours $0.90 / 1M tokens')
  // A used plan asks when the update counts, next period first.
  await expect(dialog.getByRole('radio', { name: "From each customer's next billing period" })).toBeChecked()
  await dialog.getByRole('radio', { name: 'From now' }).check()

  // A price typed to the list's rate meanwhile moves the preview. The
  // update writes nothing and the dialog previews again, saying so; it does
  // not send the update again by itself.
  const typed = first.prices.changes.find(l => l.kind === 'rate')!
  await api('PATCH', `/plans/${planId}/prices/${typed.price_id}`, { unit_amount_cents: typed.list_unit_amount_cents })
  const again = previewAt(markup)
  await dialog.getByRole('button', { name: 'Update prices' }).click()
  const second = (await (await again).json()) as UpdatePreview
  expect(updates.map(r => r.status())).toEqual([409])
  await expect(dialog.getByText('The preview changed', { exact: true })).toBeVisible()
  await expect(dialog.getByText(followsSentence(second), { exact: true })).toBeVisible()
  await expect(dialog.getByText(`Prices to change (${second.prices.changes.length})`, { exact: true })).toBeVisible()

  // The update sends the preview on screen and writes it.
  await dialog.getByRole('button', { name: 'Update prices' }).click()
  await expect(toasts(page).getByText(`${before.name} now follows version ${second.to.version} of the list. The new prices count from now.`, { exact: true })).toBeVisible()
  expect(updates.map(r => r.status())).toEqual([409, 200])
  expect(updates[1].request().postDataJSON()).toEqual({ markup_percent: markup, providers: ['anthropic'], fingerprint: second.fingerprint, effective: 'from_now' })
  await expect(listCard).toContainText(`at a ${markup}% markup`)
  const after = await api<PlanDetail>('GET', `/plans/${planId}`)
  const rate = (m: Record<string, string>) => after.prices.find(p => JSON.stringify(p.dimension_match) === JSON.stringify(m))?.unit_amount_cents
  expect([after.price_list?.markup_percent, rate(edited.dimension_match)]).toEqual([markup, '0.0042'])
  for (const l of second.prices.changes) expect(rate(l.dimension_match), JSON.stringify(l.dimension_match)).toBe(l.list_unit_amount_cents)

  // With the edited price typed to the list's rate and the cost put back,
  // the price that follows the list again is the plan's only difference:
  // the dialog says that one sentence and still offers the update.
  const editedLine = second.prices.left_alone.find(l => l.price_id === edited.id)!
  const costLine = second.costs.left_alone.find(l => l.model === haikuIn.model && l.token_type === haikuIn.token_type)!
  await api('PATCH', `/plans/${planId}/prices/${edited.id}`, { unit_amount_cents: editedLine.list_unit_amount_cents })
  await api('PUT', '/provider-costs', { ...haikuIn, unit_cost_cents: costLine.list_unit_cost_cents })
  const last = previewAt(markup)
  await listCard.getByRole('button', { name: 'Update prices' }).click()
  await last
  await expect(dialog.getByText('1 price already matches the list and will follow it again.', { exact: true })).toBeVisible()
  await expect(dialog.getByRole('listitem')).toHaveCount(0)
  await dialog.getByRole('button', { name: 'Update prices' }).click()
  await expect(dialog).toBeHidden()
  expect(updates.map(r => r.status())).toEqual([409, 200, 200])
})

// Another plan from the installed list, for one customer at another markup.
// The form is the install's, with no name or ID and "New customers get this
// plan" unticked, and the new plan's page names the list at its markup. Its
// prices at that markup are checked in Go.
test('make another plan from the installed list at another markup: the new plan names the list and is up to date with it', async ({ page }) => {
  const recipe = (await api<{ data: RecipeListItem[] }>('GET', '/recipes')).data.find(r => r.key === 'ai_models')!
  expect(recipe.instantiated, 'the install test above installed ai_models').toBeTruthy()
  const [name, code] = [`E2E Bob ${uniq()}`, `e2e_bob_${uniq()}`]
  await page.goto('/pricing?tab=recipes')
  await card(page, recipe.name).getByRole('button', { name: 'New plan' }).click()
  const dialog = await openedDialog(page, `New plan from ${recipe.name}`)
  const create = dialog.getByRole('button', { name: 'Create plan' })
  await expect(dialog.getByLabel('Plan name', { exact: true })).toHaveValue('')
  await expect(dialog.getByLabel('Plan ID', { exact: true })).toHaveValue('')
  await expect(dialog.getByRole('checkbox', { name: 'New customers get this plan' })).not.toBeChecked()
  await expect(create).toBeDisabled()
  await dialog.getByLabel('Plan name', { exact: true }).fill(name)
  // An ID in the wrong form is named under its box, before anything is sent.
  await dialog.getByLabel('Plan ID', { exact: true }).fill('bob-20')
  await expect(dialog.getByText('Use lowercase letters, numbers and underscores, starting with a letter.', { exact: true })).toBeVisible()
  await expect(create).toBeDisabled()
  await dialog.getByLabel('Plan ID', { exact: true }).fill(code)
  await dialog.getByLabel('Markup (%)', { exact: true }).fill('20')
  await dialog.getByRole('group', { name: 'Providers' }).getByRole('checkbox', { name: 'OpenAI' }).uncheck()

  const creating = apiCall(page, 'POST', /\/recipes\/ai_models\/plans$/)
  await create.click()
  const res = await creating
  expect(res.status()).toBe(201)
  expect(res.request().postDataJSON()).toEqual({
    overrides: { plan_name: name, plan_code: code, markup_percent: '20' },
    providers: ['anthropic'],
    default_for_new_customers: false,
  })
  const plan = (await res.json()) as PlanDetail
  await expect(page).toHaveURL(new RegExp(`/plans/${plan.id}$`))
  await expect(page.getByRole('main').locator('[data-slot="card"]').filter({ hasText: 'Made from the price list' }))
    .toContainText(`Made from the price list “${recipe.name}”, version ${plan.price_list!.version}, at a 20% markup, for Anthropic.`)
  expect((await api<UpdatePreview>('POST', `/plans/${plan.id}/update-prices/preview`, {})).up_to_date).toBe(true)
})

// An account that installed anthropic_style or openai_style, the two lists
// ai_models replaced, has its install record under the old key. The API
// lists ai_models with that record in `instantiated` (the server's tests
// check that with real rows; this spec cannot write them), so the page
// shows the list installed, with the settings the old install was given;
// one it was not given shows empty, since it took the old list's default.
// It offers no install and no preview.
test('a recipe installed under the key of one it replaced reads as installed', async ({ page }) => {
  const old = {
    id: 'hc_rec_e2e_retired', recipe_key: 'anthropic_style', recipe_version: '11.0.0',
    overrides: { plan_name: 'Claude API', markup_percent: '30' },
    created_objects: { meter_ids: [], plan_ids: [], price_ids: [] }, created_at: '2026-10-05T10:00:00Z',
  }
  await page.route(url => url.pathname === '/v1/recipes', async route => {
    const res = await route.fetch()
    const body = (await res.json()) as { data: RecipeListItem[] }
    for (const r of body.data) if (r.key === 'ai_models') r.instantiated = old
    await route.fulfill({ response: res, json: body })
  })
  await page.goto('/pricing?tab=recipes')
  const listed = (await api<{ data: RecipeListItem[] }>('GET', '/recipes')).data.find(r => r.key === 'ai_models')!
  const installed = card(page, listed.name)
  await expect(installed.getByText('Installed', { exact: true })).toBeVisible()
  await installed.getByRole('button', { name: 'View' }).click()
  const dialog = page.getByRole('dialog', { name: listed.name })
  await expect(dialog.getByLabel('Plan name', { exact: true })).toHaveValue('Claude API')
  await expect(dialog.getByLabel('Markup (%)', { exact: true })).toHaveValue('30')
  await expect(dialog.getByLabel('Plan ID', { exact: true })).toHaveValue('')
  await expect(dialog.getByText("Installed from an earlier release's recipe, which this one replaced.", { exact: false })).toBeVisible()
  await expect(dialog.getByRole('group', { name: 'Providers' })).toHaveCount(0)
  await expect(dialog.getByRole('button', { name: 'Preview', exact: true })).toHaveCount(0)
  await expect(dialog.getByRole('button', { name: 'Already installed' })).toBeDisabled()
})

// A plan priced per model and token type reads as a rate card: one row per
// model, a column per token type, prices per 1M tokens. A label only some
// prices carry is a tag on the row, search narrows the rows, and a price opens
// to change or remove it. An AI plan's 125 prices were 125 stacked blocks.
test('a plan priced per model and token type reads as a rate card, with search', async ({ page }) => {
  const id = uniq()
  const plan = await createPlan()
  const meter = await api<{ id: string; name: string }>('POST', '/meters', { event_name: `e2e_tokens_${id}`, name: `E2E Tokens ${id}`, unit: 'tokens' })
  const rates: [Record<string, string>, string][] = [
    [{ model: 'alpha', token_type: 'input' }, '0.0003'], [{ model: 'alpha', token_type: 'output' }, '0.0015'],
    [{ model: 'beta', token_type: 'input' }, '0.0001'], [{ model: 'beta', token_type: 'output' }, '0.0005'],
    [{ model: 'gamma', context_tier: 'long', token_type: 'input' }, '0.0006'], [{ model: 'gamma', context_tier: 'long', token_type: 'output' }, '0.003'],
  ]
  for (const [match, cents] of rates) {
    await api('POST', `/plans/${plan.id}/prices`, { meter_id: meter.id, dimension_match: match, unit_amount_cents: cents })
  }

  await page.goto(`/plans/${plan.id}`)
  const prices = card(page, 'Usage prices (6)')
  const rateCard = prices.getByTestId('plan-rate-card')
  await expect(rateCard.getByRole('columnheader')).toHaveText(['model', 'input', 'output'])
  // 0.0003 cents a token is $3.00 per 1M tokens.
  await expect(rateCard.getByRole('row')).toHaveText([
    /^model\s*input\s*output$/,
    /^alpha\s*\$3\.00\s*\$15\.00$/,
    /^beta\s*\$1\.00\s*\$5\.00$/,
    /^gamma\s*context_tier=long\s*\$6\.00\s*\$30\.00$/,
  ])
  await expect(prices.getByTestId('plan-price-row')).toHaveCount(0)

  // Six prices fit at a glance, so there is no search box; the cell opens the
  // price, which can be changed or removed from there.
  await expect(prices.getByLabel('Search prices')).toHaveCount(0)
  await rateCard.getByRole('button', { name: 'Change price: model=beta, token_type=output' }).click()
  const dialog = page.getByRole('dialog', { name: 'Change price' })
  // The box reads the rate as the card does: $5.00 per 1M tokens.
  await expect(dialog.getByLabel('Price per 1M tokens ($)')).toHaveValue('5')
  await expect(dialog.getByRole('button', { name: 'Remove price' })).toBeVisible()
  await dialog.getByRole('button', { name: 'Cancel' }).click()

  // More prices than a glance takes in: search narrows the rows.
  for (const model of ['delta', 'epsilon']) {
    for (const t of ['input', 'output']) {
      await api('POST', `/plans/${plan.id}/prices`, { meter_id: meter.id, dimension_match: { model, token_type: t }, unit_amount_cents: '0.0002' })
    }
  }
  await page.reload()
  const more = card(page, 'Usage prices (10)')
  await more.getByLabel('Search prices').fill('gam')
  await expect(more.getByTestId('plan-rate-card').getByRole('row')).toHaveCount(2)
  await more.getByLabel('Search prices').fill('zeta')
  await expect(more.getByText('No price matches "zeta".')).toBeVisible()
})

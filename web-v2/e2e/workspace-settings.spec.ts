import { test, expect, type Page, type Route } from '@playwright/test'
import { api, uniq } from './fixtures/api'
import { openedDialog } from './fixtures/dialog'
import { createCustomer } from './fixtures/seed'

// Signed-in pages wait for the account settings (GET /v1/settings), and a
// Settings save reaches every page at once, in both modes. Create plan and
// Grant credit uses the account's default currency, so a page drawn before
// the settings load would have to guess it.
//
// CI's account is in USD, the likeliest guess, so the browser answers the
// settings read with another currency. A real Settings save would change the
// account under the tests running beside these, so the browser answers the
// save too.

interface Settings { default_currency: string; timezone: string }

// The real settings with `change` applied, sent only once release() is called.
async function holdSettings(page: Page, change: Partial<Settings>): Promise<() => void> {
  let release!: () => void
  const released = new Promise<void>(resolve => { release = resolve })
  await page.route(url => url.pathname === '/v1/settings', async route => {
    if (route.request().method() !== 'GET') return route.fallback()
    await released
    const answer = await fetchFromPage(route)
    await route.fulfill({ response: answer, json: { ...(await answer.json()), ...change } })
  })
  return release
}

// route.fetch sends the request from outside the page, without the
// Sec-Fetch-Site header Chrome adds, and the server's CSRF check would refuse
// it. Send the header as Chrome does.
function fetchFromPage(route: Route) {
  return route.fetch({ headers: { ...route.request().headers(), 'sec-fetch-site': 'same-origin' } })
}

// A zone and a default currency that differ from the account's.
function otherSettings(real: Settings) {
  return {
    zone: real.timezone === 'Asia/Kolkata' ? 'America/Denver' : 'Asia/Kolkata',
    currency: real.default_currency === 'EUR'
      ? { code: 'GBP', option: /British Pound \(GBP\)/ }
      : { code: 'EUR', option: /Euro \(EUR\)/ },
  }
}

// Answers the Settings save in the browser. A settings read after it waits
// until endOfTest() is called, so the pages can only use what the save itself
// returned. Reads before the save reach the server.
async function answerSave(page: Page, real: Settings): Promise<() => void> {
  let saved: Settings | undefined
  let endOfTest!: () => void
  const ended = new Promise<void>(resolve => { endOfTest = resolve })
  await page.route(url => url.pathname === '/v1/settings', async route => {
    if (route.request().method() === 'PUT') {
      saved = { ...real, ...(route.request().postDataJSON() as Partial<Settings>) }
      return route.fulfill({ json: saved })
    }
    if (!saved) return route.fallback()
    await ended
    return route.fulfill({ json: saved })
  })
  return endOfTest
}

// Picks an option in a searchable picker on the Settings page.
async function pick(page: Page, label: string, search: string, option: RegExp) {
  await page.getByText(label, { exact: true }).locator('..').getByRole('button').first().click()
  await page.getByPlaceholder('Search...', { exact: true }).fill(search)
  await page.getByRole('option', { name: option }).click()
}

// On the Settings page: saves a new time zone and default currency.
async function saveZoneAndCurrency(page: Page, zone: string, currency: ReturnType<typeof otherSettings>['currency']) {
  await pick(page, 'Timezone', zone.split('/')[1], new RegExp(`^${zone}`))
  await page.getByRole('tab', { name: 'Invoicing' }).click()
  await pick(page, 'Default currency', currency.code, currency.option)
  const saving = page.waitForRequest(r => r.method() === 'PUT' && new URL(r.url()).pathname === '/v1/settings')
  await page.getByRole('button', { name: 'Save changes' }).click()
  expect((await saving).postDataJSON()).toMatchObject({ timezone: zone, default_currency: currency.code })
  await expect(page.getByRole('region', { name: /^Notifications/ }).getByText('Settings saved', { exact: true })).toBeVisible()
}

// Opens a page from the sidebar, without a reload, so the query cache stays.
async function openFromSidebar(page: Page, name: string) {
  const link = name === 'Settings'
    ? page.getByRole('link', { name: 'Settings', exact: true })
    : page.getByRole('navigation').getByRole('link', { name, exact: true })
  await link.click()
}

// The Usage page's default window starts at a midnight in the zone.
async function expectUsageWindowIn(page: Page, zone: string) {
  const listing = page.waitForRequest(r => new URL(r.url()).pathname === '/v1/usage-events' && new URL(r.url()).searchParams.has('from'))
  await openFromSidebar(page, 'Usage')
  const from = new URL((await listing).url()).searchParams.get('from')
  expect(from && midnightIn(from, zone), `usage window starts ${from}, a midnight in ${zone}`).toBe(true)
}

// Create plan names the currency the plan is created in.
async function expectCreatePlanIn(page: Page, code: string) {
  await openFromSidebar(page, 'Pricing')
  await page.getByRole('button', { name: 'Add Plan' }).click()
  const dialog = page.getByRole('dialog', { name: 'Create plan' })
  await expect(dialog).toContainText(`Its prices are in ${code}, the account's currency.`)
  await expect(dialog.getByRole('button', { name: 'Create plan' })).toBeEnabled()
  await dialog.getByRole('button', { name: 'Cancel' }).click()
}

// True when the instant is a midnight in the zone.
function midnightIn(instant: string, timeZone: string): boolean {
  const time = new Intl.DateTimeFormat('en-GB', { hour: '2-digit', minute: '2-digit', second: '2-digit', hourCycle: 'h23', timeZone })
  return time.format(new Date(instant)) === '00:00:00'
}

// Opens Grant credit on the customer's page, which is open.
async function openGrantCredits(page: Page) {
  const credits = page.locator('section').filter({ has: page.getByRole('heading', { name: 'Credit', exact: true }) })
  await credits.getByRole('button', { name: 'Grant credit' }).click()
  return openedDialog(page, 'Grant credit')
}

// The wait a signed-in page shows until the account settings load.
function settingsWait(page: Page) {
  return page.getByRole('status', { name: 'Loading your account settings' })
}

test('the Pricing page waits for the account settings, then Create plan uses their currency', async ({ page }) => {
  const release = await holdSettings(page, { default_currency: 'EUR' })
  await page.goto('/pricing')
  // The settings have not answered: no currency, so no plan can be started.
  await expect(settingsWait(page)).toBeVisible()
  await expect(page.getByRole('button', { name: 'Add Plan' })).toHaveCount(0)

  release()
  await page.getByRole('button', { name: 'Add Plan' }).click()
  const dialog = await openedDialog(page, 'Create plan')
  const id = uniq()
  await dialog.getByText('Plan Name', { exact: true }).locator('..').getByRole('textbox').fill(`E2E EUR plan ${id}`)
  await dialog.getByLabel('Code', { exact: true }).fill(`e2e-eur-${id}`)
  await expect(dialog).toContainText("Its prices are in EUR, the account's currency.")
  const creating = page.waitForResponse(r => r.request().method() === 'POST' && new URL(r.url()).pathname === '/v1/plans')
  await dialog.getByRole('button', { name: 'Create plan' }).click()
  const res = await creating
  expect((res.request().postDataJSON() as { currency: string }).currency).toBe('EUR')
  expect(res.status()).toBe(201)
  const plan = (await res.json()) as { id: string; currency: string }
  expect(plan.currency).toBe('EUR')
  await expect(page).toHaveURL(new RegExp(`/plans/${plan.id}$`))
})

test('the customer page waits for the account settings, then Grant credit uses their currency', async ({ page }) => {
  // No billing profile, subscription or invoice: the grant defaults to the
  // account currency.
  const customer = await createCustomer()
  const release = await holdSettings(page, { default_currency: 'EUR' })
  await page.goto(`/customers/${customer.id}`)
  await expect(settingsWait(page)).toBeVisible()
  await expect(page.getByRole('heading', { level: 1, name: customer.display_name, exact: true })).toHaveCount(0)

  release()
  const dialog = await openGrantCredits(page)
  await dialog.getByLabel(/^Amount/).fill('25.00')
  await dialog.getByLabel('Description').fill('E2E account-currency credit')
  await expect(dialog.getByText('Amount (€)', { exact: true })).toBeVisible()
  await expect(dialog.getByText("Loading this customer's currency…", { exact: true })).toHaveCount(0)
  await dialog.getByRole('button', { name: 'Grant credit' }).click()
  const confirm = page.getByRole('alertdialog', { name: 'Confirm credit grant' })
  await expect(confirm).toContainText('Grant €25.00 EUR to')
  const granting = page.waitForResponse(r => r.request().method() === 'POST' && new URL(r.url()).pathname === '/v1/credits/grant')
  await confirm.getByRole('button', { name: 'Grant credit' }).click()
  const res = await granting
  expect((res.request().postDataJSON() as { currency: string }).currency).toBe('EUR')
  expect(res.status()).toBe(201)

  const balances = await api<{ data: { currency: string; balance_cents: number }[] }>('GET', `/credits/balance/${customer.id}`)
  expect(balances.data.map(b => [b.currency, b.balance_cents])).toEqual([['EUR', 2500]])
})

test("Grant credit says when the customer's currency did not load, and Retry loads it", async ({ page }) => {
  // No currency of their own, so the answer is the account's EUR once the
  // customer's billing profile read shows they have none. That read fails
  // until the test lets it through.
  const customer = await createCustomer()
  const release = await holdSettings(page, { default_currency: 'EUR' })
  release()
  let failing = true
  await page.route(url => url.pathname === `/v1/customers/${customer.id}/billing-profile`, async route => {
    if (route.request().method() !== 'GET') return route.fallback()
    if (failing) return route.fulfill({ status: 500, body: '{}' })
    return route.fallback()
  })
  await page.goto(`/customers/${customer.id}`)
  const dialog = await openGrantCredits(page)
  const failed = dialog.getByRole('alert').filter({ hasText: "Couldn't load this customer's currency" })
  await expect(failed).toBeVisible()
  await expect(failed).toContainText('You can also pick a currency above.')
  await expect(dialog.getByRole('button', { name: 'Grant credit' })).toBeDisabled()

  failing = false
  await failed.getByRole('button', { name: 'Retry' }).click()
  await expect(dialog.getByText('Amount (€)', { exact: true })).toBeVisible()
  await expect(failed).toHaveCount(0)
  await expect(dialog.getByRole('button', { name: 'Grant credit' })).toBeEnabled()
})

test('a Settings save reaches the other pages without a reload', async ({ page }) => {
  const real = await api<Settings>('GET', '/settings')
  const { zone, currency } = otherSettings(real)
  const endOfTest = await answerSave(page, real)

  await page.goto('/settings')
  await saveZoneAndCurrency(page, zone, currency)
  await expectUsageWindowIn(page, zone)
  await expectCreatePlanIn(page, currency.code)
  endOfTest()
})

test('a Settings save reaches the other mode too', async ({ page }) => {
  // Every test shares one session, and the server keeps its mode, so the
  // browser answers the switch. Only the dashboard switches: each mode has
  // its own query cache, and the cache of the mode left is kept. That cache
  // is what this test is about.
  await page.route(url => url.pathname === '/v1/auth/mode', route =>
    route.fulfill({ json: { livemode: (route.request().postDataJSON() as { livemode: boolean }).livemode } }))
  const switchTo = async (mode: 'Test' | 'Live') => {
    await page.getByRole('radio', { name: `${mode} mode` }).click()
    await expect(page.getByRole('radio', { name: `${mode} mode` })).toHaveAttribute('aria-checked', 'true')
  }
  const real = await api<Settings>('GET', '/settings')
  const { zone, currency } = otherSettings(real)
  const endOfTest = await answerSave(page, real)

  // Test mode's cache holds the account's settings.
  await page.goto('/pricing')
  await page.getByRole('button', { name: 'Add Plan' }).click()
  const dialog = page.getByRole('dialog', { name: 'Create plan' })
  await expect(dialog).toContainText(/Its prices are in [A-Z]{3}, the account's currency\./)
  await dialog.getByRole('button', { name: 'Cancel' }).click()

  // Saved in live mode, then back to test mode within the cache's 30 s.
  await switchTo('Live')
  await openFromSidebar(page, 'Settings')
  await saveZoneAndCurrency(page, zone, currency)
  await switchTo('Test')

  await expectCreatePlanIn(page, currency.code)
  await expectUsageWindowIn(page, zone)
  endOfTest()
})

test('a Settings save sends only what changed, then shows a tax rate saved after the page loaded', async ({ page }) => {
  // The page loads a tax rate of 8. Someone else then saves 10, and this page
  // changes only the business name. The server keeps every field a save
  // leaves out, so the browser answers the save with the rate of 10.
  type TaxSettings = Settings & { tax_provider: string; tax_rate: number }
  const real = await api<TaxSettings>('GET', '/settings')
  const loaded = { ...real, tax_provider: 'manual', tax_rate: 8 }
  let saved: TaxSettings | undefined
  await page.route(url => url.pathname === '/v1/settings', async route => {
    if (route.request().method() === 'PUT') {
      saved = { ...loaded, tax_rate: 10, ...(route.request().postDataJSON() as Partial<TaxSettings>) }
    }
    return route.fulfill({ json: saved ?? loaded })
  })

  await page.goto('/settings?tab=tax')
  const taxRate = page.getByLabel('Tax rate', { exact: true })
  await expect(taxRate).toHaveValue('8')
  await page.getByRole('tab', { name: 'General' }).click()
  const name = `E2E Seller ${uniq()}`
  await page.getByLabel('Business name', { exact: true }).fill(name)
  const saving = page.waitForRequest(r => r.method() === 'PUT' && new URL(r.url()).pathname === '/v1/settings')
  await page.getByRole('button', { name: 'Save changes' }).click()
  expect((await saving).postDataJSON()).toEqual({ company_name: name })
  await expect(page.getByRole('region', { name: /^Notifications/ }).getByText('Settings saved', { exact: true })).toBeVisible()

  await page.getByRole('tab', { name: 'Tax' }).click()
  await expect(taxRate).toHaveValue('10')
})

// The smallest purchase is typed in the currency's units and saved in minor
// units. Blank turns customers' purchases off. The browser answers the saves,
// as the test above does, so the account stays as it was.
test('the smallest purchase from the credit page saves in minor units, and blank turns it off', async ({ page }) => {
  type MinSettings = Settings & { customer_topup_min_cents?: number | null }
  let current = await api<MinSettings>('GET', '/settings')
  await page.route(url => url.pathname === '/v1/settings', async route => {
    if (route.request().method() === 'PUT') current = { ...current, ...(route.request().postDataJSON() as Partial<MinSettings>) }
    return route.fulfill({ json: current })
  })
  await page.goto('/settings?tab=invoicing')
  const smallest = page.getByLabel('Smallest purchase from the credit page', { exact: true })
  const save = async (typed: string, sent: number | null, shown: string) => {
    await smallest.fill(typed)
    const saving = page.waitForRequest(r => r.method() === 'PUT' && new URL(r.url()).pathname === '/v1/settings')
    await page.getByRole('button', { name: 'Save changes' }).click()
    expect((await saving).postDataJSON()).toEqual({ customer_topup_min_cents: sent })
    // The save bar ("Save changes", then "Saving...") goes once the answer
    // has reset the form.
    await expect(page.getByRole('button', { name: /^Sav/ })).toHaveCount(0)
    await expect(smallest).toHaveValue(shown)
  }
  await save('5', 500, '5.00')
  await save('', null, '')

  await smallest.fill('0.40')
  await page.getByRole('button', { name: 'Save changes' }).click()
  await expect(page.locator('p.text-destructive', { hasText: 'Enter from 0.50 to 1,000,000.00, or leave it blank to turn purchases off' })).toBeVisible()
})

test("a new default currency reloads Home's figures", async ({ page }) => {
  // Home's figures and revenue chart are in the default currency, so a new
  // one reads them again, within the cache's 30 s too.
  const real = await api<Settings>('GET', '/settings')
  const { zone, currency } = otherSettings(real)
  const endOfTest = await answerSave(page, real)
  const reads = { overview: 0, chart: 0 }
  page.on('request', r => {
    const url = new URL(r.url())
    if (url.pathname === '/v1/analytics/overview' && url.searchParams.has('period')) reads.overview++
    if (url.pathname === '/v1/analytics/revenue-chart') reads.chart++
  })

  await page.goto('/')
  await expect(page.getByRole('heading', { level: 1, name: 'Home' })).toBeVisible()
  await expect.poll(() => reads).toEqual({ overview: 1, chart: 1 })
  await openFromSidebar(page, 'Settings')
  await saveZoneAndCurrency(page, zone, currency)
  await openFromSidebar(page, 'Home')
  await expect(page.getByRole('heading', { level: 1, name: 'Home' })).toBeVisible()
  await expect.poll(() => reads).toEqual({ overview: 2, chart: 2 })
  endOfTest()
})

// The browser answers the Stripe connection read with `rows`, so these tests
// leave the account's real connection alone for the tests beside them.
function answerStripeCredentials(page: Page, rows: () => object[]) {
  return page.route(url => url.pathname === '/v1/settings/stripe', route =>
    route.request().method() === 'GET' ? route.fulfill({ json: { data: rows() } }) : route.fallback())
}

const savedTestKey = { id: 'sp_e2e', livemode: false, secret_key_prefix: 'sk_test', secret_key_last4: '4242' }

// #1523: Disconnect sat behind Manage, which opens only once the key is
// verified and the webhook secret saved, so a refused key could not be removed.
test('Disconnect is offered for a key Stripe refused and for one with no webhook secret', async ({ page }) => {
  const refused = { ...savedTestKey, has_webhook_secret: false, last_verified_error: 'Invalid API Key provided', last_verified_error_kind: 'rejected' }
  const noWebhookSecret = { ...savedTestKey, has_webhook_secret: false, verified_at: '2026-12-01T00:00:00Z', stripe_account_id: 'acct_e2e' }
  let row: object = refused
  await answerStripeCredentials(page, () => [row])

  await page.goto('/settings?tab=payments')
  await expect(page.getByText("Stripe didn't accept these keys")).toBeVisible()
  await expect(page.getByRole('button', { name: 'Disconnect test mode' })).toBeVisible()

  row = noWebhookSecret
  await page.reload()
  await expect(page.getByText('Webhook pending')).toBeVisible()
  await expect(page.getByRole('button', { name: 'Disconnect test mode' })).toBeVisible()
})

// #1523: Stripe Tax could be picked and saved with no Stripe connected.
test('Stripe Tax cannot be picked while no Stripe key works in this mode', async ({ page }) => {
  const real = await api<Settings>('GET', '/settings')
  await page.route(url => url.pathname === '/v1/settings', route =>
    route.request().method() === 'GET' ? route.fulfill({ json: { ...real, tax_provider: 'manual' } }) : route.fallback())
  await answerStripeCredentials(page, () => [])

  await page.goto('/settings?tab=tax')
  const stripeTax = page.getByRole('button', { name: /^Stripe Tax/ })
  await expect(stripeTax).toBeDisabled()
  await expect(stripeTax).toContainText('connect Stripe for test mode in the Payments tab first')
})

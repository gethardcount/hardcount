import { api, apiListAll, uniq } from './api'

// The few API shapes the suite reads. Only the fields used here are listed.
export interface Customer { id: string; display_name: string; external_id: string; email: string }
export interface Plan { id: string; name: string; code: string }
export interface Meter { id: string; name: string; event_name: string }
export interface Subscription { id: string; display_name: string; code: string; status: string }
export interface Invoice {
  id: string
  invoice_number: string
  status: string
  subtotal_cents: number
  total_amount_cents: number
  amount_due_cents: number
  public_token?: string
}

export function createPlan(currency = 'USD'): Promise<Plan> {
  const id = uniq()
  return api<Plan>('POST', '/plans', {
    code: `e2e-plan-${id}`,
    name: `E2E Plan ${id}`,
    currency,
  })
}

export function createMeter(): Promise<Meter> {
  const id = uniq()
  return api<Meter>('POST', '/meters', { event_name: `e2e_calls_${id}`, name: `E2E Calls ${id}`, unit: 'call' })
}

// The account's one `tokens` meter, made if there is none. A spec running at
// the same time may make it first.
export async function tokensMeter(): Promise<Meter> {
  const find = async () => (await apiListAll<Meter>('/meters')).find(m => m.event_name === 'tokens')
  const meter = await find()
  if (meter) return meter
  try {
    return await api<Meter>('POST', '/meters', { event_name: 'tokens', name: 'Tokens', unit: 'token' })
  } catch (e) {
    const again = await find()
    if (!again) throw e
    return again
  }
}

export function createCustomer(): Promise<Customer> {
  const id = uniq()
  return api<Customer>('POST', '/customers', {
    external_id: `e2e_${id}`,
    display_name: `E2E Customer ${id}`,
    email: `e2e-${id}@example.com`,
  })
}

// putOnPlan puts the customer on planId and returns their active record,
// named as the plan is.
export async function putOnPlan(customerId: string, planId: string): Promise<Subscription> {
  await api('POST', `/customers/${customerId}/plan`, { plan_id: planId })
  const subs = await api<{ data: Subscription[] }>('GET', `/subscriptions?customer_id=${customerId}&status=active`)
  if (subs.data.length !== 1) throw new Error(`expected one active record, got ${subs.data.length}`)
  return subs.data[0]
}

export async function invoicesFor(customerId: string): Promise<Invoice[]> {
  const res = await api<{ data: Invoice[] }>('GET', `/invoices?customer_id=${customerId}`)
  return res.data
}

// A customer on a monthly plan, not yet billed.
export async function subscribedCustomer() {
  const plan = await createPlan()
  const customer = await createCustomer()
  const subscription = await putOnPlan(customer.id, plan.id)
  return { plan, customer, subscription }
}

// A customer with one open invoice: 49 calls at $1.00, then their plan
// ended, which issues its final invoice at once. creditCents of credit,
// granted before the plan ends, pays part of it.
export async function billedCustomer(creditCents = 0) {
  const id = uniq()
  const plan = await api<Plan>('POST', '/plans', {
    code: `e2e-usage-plan-${id}`,
    name: `E2E Usage Plan ${id}`,
    currency: 'USD',
  })
  const meter = await createMeter()
  await api('POST', `/plans/${plan.id}/prices`, { meter_id: meter.id, unit_amount_cents: '100' })
  const customer = await createCustomer()
  const subscription = await putOnPlan(customer.id, plan.id)
  if (creditCents > 0) {
    await api('POST', '/credits/grant', { customer_id: customer.id, currency: 'USD', amount_cents: creditCents, description: 'E2E credit used by an invoice' })
  }
  await api('POST', '/usage-events', { external_customer_id: customer.external_id, event_name: meter.event_name, quantity: '49', idempotency_key: `e2e_${uniq()}` })
  const ended = await api<{ final_invoice_id?: string }>('DELETE', `/customers/${customer.id}/plan`)
  if (!ended.final_invoice_id) throw new Error("expected the plan's final invoice")
  const invoice = await api<{ invoice: Invoice }>('GET', `/invoices/${ended.final_invoice_id}`)
  return { plan, customer, subscription, invoice: invoice.invoice }
}

// A customer with one open invoice Acme made by hand: a $49.00 setup fee,
// finalized. It takes a recorded payment. A usage invoice still being
// collected does not: only credit pays it.
export async function openHandMadeInvoice() {
  const customer = await createCustomer()
  const draft = await api<Invoice>('POST', '/invoices', {
    customer_id: customer.id,
    currency: 'USD',
    line_items: [{ description: 'E2E setup fee', line_type: 'add_on', quantity: 1, unit_amount_cents: 4900 }],
  })
  await api('POST', `/invoices/${draft.id}/finalize`)
  const invoice = await api<{ invoice: Invoice }>('GET', `/invoices/${draft.id}`)
  return { customer, invoice: invoice.invoice }
}

// Everything the page smoke test needs so that no page renders empty: a billed
// customer on a plan again, a meter, a webhook endpoint, and a credit
// grant to another customer. The billed customer holds no credit, so its open
// invoice stays as billed: the auto-charge sweep draws credit onto an open
// invoice whenever it next runs.
export async function seedWorld() {
  const billed = await billedCustomer()
  const subscription = await putOnPlan(billed.customer.id, billed.plan.id)
  const creditCustomer = await createCustomer()
  const meter = await createMeter()
  const webhook = await api<{ endpoint: { id: string } }>('POST', '/webhook-endpoints/endpoints', {
    url: 'https://example.com/hardcount-e2e',
    description: 'E2E endpoint',
  })
  await api('POST', '/credits/grant', { customer_id: creditCustomer.id, currency: 'USD', amount_cents: 1000, description: 'E2E welcome credit' })
  return {
    customer: billed.customer,
    creditCustomer,
    plan: billed.plan,
    subscription,
    invoice: billed.invoice,
    meter,
    webhookEndpointId: webhook.endpoint.id,
  }
}

export type Seed = Awaited<ReturnType<typeof seedWorld>>

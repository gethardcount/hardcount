import { setLastRequestId } from './lastRequestId'
import type { AttentionAction } from './gen/schemas/attentionAction'
import type { AttentionReason } from './gen/schemas/attentionReason'
import type { WebhookEvent } from './gen/schemas/webhookEvent'
import { reportUnauthorized } from './sessionEnd'
import { getCurrencySymbol } from './money'
import { parseRetryAfter } from './rateLimitRetry'
import type { EmailSettingsStatus } from './emailSettings'
// Made from api/openapi.yaml, so they are always like the server. Import only
// types from gen/, because its code imports this file.
import type { PriceList } from './gen/schemas/priceList'
import type { APIKey } from './gen/schemas/aPIKey'
import type { APIKeyCreated } from './gen/schemas/aPIKeyCreated'
import type { APIKeyRotation } from './gen/schemas/aPIKeyRotation'
import type { PaymentMethod } from './gen/schemas/paymentMethod'
import type { ListCreditBalancesBalance } from './gen/schemas/listCreditBalancesBalance'
import type { CreatePlanFromPriceListBody } from './gen/schemas/createPlanFromPriceListBody'
import type { PlanPriceList } from './gen/schemas/planPriceList'
import type { UpdatePricesPreview } from './gen/schemas/updatePricesPreview'
import type { ActivityLine } from './gen/schemas/activityLine'
import type { CreditNoteStats } from './gen/schemas/creditNoteStats'
import type { ProviderCostRate } from './gen/schemas/providerCostRate'
import type { SubscriptionStatus } from './gen/schemas/subscriptionStatus'
import type { ListUnpricedUsage200 } from './gen/schemas/listUnpricedUsage200'

const API_BASE = '/v1'

// ApiError is an error that the server sent. field is the input that is wrong.
// code is the fixed name of the error, such as billing_setup_incomplete. Check
// the code and not the message.
export class ApiError extends Error {
  status: number
  field?: string
  code?: string
  requestId?: string
  // The HTTP method. A POST without a clear answer may still have worked. A GET
  // never changes anything (outcomeUnknown in lib/errorCopy).
  method?: string
  // How long to wait, from Retry-After, in milliseconds. A 429 has it
  // (lib/rateLimitRetry).
  retryAfterMs?: number
  // True if this is the stored answer to an earlier request with the same
  // Idempotency-Key. That request has ended, so what it did can be read now.
  replayed?: boolean
  constructor(message: string, status: number, opts?: { field?: string; code?: string; requestId?: string; method?: string; retryAfterMs?: number; replayed?: boolean }) {
    super(message)
    this.name = 'ApiError'
    this.status = status
    this.field = opts?.field
    this.code = opts?.code
    this.requestId = opts?.requestId
    this.method = opts?.method
    this.retryAfterMs = opts?.retryAfterMs
    this.replayed = opts?.replayed
  }
}

function humanizeError(msg: string): string {
  // already exists: plan code "acme-pro" → A plan with that identifier ("acme-pro") already exists. …
  const alreadyExists = msg.match(/already exists: (\w+) (?:code|with external_id|key) "(.+?)"/)
  if (alreadyExists) {
    const resource = alreadyExists[1].replace(/_/g, ' ')
    return `A ${resource} with that identifier ("${alreadyExists[2]}") already exists. Please use a different one.`
  }
  // "already exists: ..." generic
  if (msg.startsWith('already exists:')) {
    return 'This resource already exists. Please use a different identifier.'
  }
  // "not found" errors
  if (msg.includes('not found')) {
    return msg.replace(/not found/, 'could not be found')
  }
  return msg
}

// How long a request may take. Without a limit, a request that never gets an
// answer would show a spinner for ever. It is longer than the server's own
// limits (30s, and 35s for writing), so that a slow server can still send its
// own error.
const DEFAULT_REQUEST_TIMEOUT_MS = 40_000

// fetchWithTimeout is fetch with that limit. Use it for every request.
export async function fetchWithTimeout(url: string, init: RequestInit, timeoutMs = DEFAULT_REQUEST_TIMEOUT_MS): Promise<Response> {
  const controller = new AbortController()
  const timer = setTimeout(() => controller.abort(), timeoutMs)
  const method = (init.method || 'GET').toUpperCase()
  try {
    return await fetch(url, { ...init, signal: controller.signal })
  } catch (e) {
    if (e instanceof DOMException && e.name === 'AbortError') {
      throw new ApiError(
        `No response from the server within ${Math.round(timeoutMs / 1000)} seconds.`,
        0,
        { code: 'timeout', method },
      )
    }
    // fetch throws a TypeError if there is no answer. Keep the method, so that
    // the message can say whether something may have changed.
    if (e instanceof TypeError) {
      throw new ApiError(e.message, 0, { code: 'network', method })
    }
    throw e
  } finally {
    clearTimeout(timer)
  }
}

// apiRequest sends a request to the API. The browser adds the session cookie,
// which JavaScript cannot read. Other clients send an API key instead.
export async function apiRequest<T>(method: string, path: string, body?: unknown, opts?: { idempotencyKey?: string }): Promise<T> {
  const headers: Record<string, string> = {
    'Content-Type': 'application/json',
  }
  if (opts?.idempotencyKey) {
    headers['Idempotency-Key'] = opts.idempotencyKey
  }

  const res = await fetchWithTimeout(`${API_BASE}${path}`, {
    method,
    headers,
    credentials: 'include',
    body: body ? JSON.stringify(body) : undefined,
  })

  // Remember the ID of every request, for "Report an issue". The last one may
  // have worked.
  const headerRequestId = res.headers.get('Hardcount-Request-Id') || ''
  if (headerRequestId) setLastRequestId(headerRequestId)

  if (!res.ok) {
    const err = await res.json().catch(() => ({ error: { message: res.statusText } }))
    // The error is { error: { type, code, message, param, request_id } }, and
    // param names the wrong field. It can also be only a text ({ error: "..."
    // }).
    const detail = typeof err.error === 'object' ? err.error : null
    const raw = typeof err.error === 'string' ? err.error : (detail?.message || `HTTP ${res.status}`)
    const requestId = detail?.request_id || headerRequestId || undefined
    if (requestId) setLastRequestId(requestId)
    // The session may have ended. The auth provider checks that and goes to the
    // sign-in (lib/sessionEnd).
    if (res.status === 401) reportUnauthorized(path)
    throw new ApiError(humanizeError(raw), res.status, {
      field: detail?.param || undefined,
      code: detail?.code || undefined,
      // From the error, or from the header if it has none. An error that our
      // server did not write, such as a 502, then still has an ID.
      requestId,
      method: method.toUpperCase(),
      retryAfterMs: parseRetryAfter(res.headers.get('Retry-After')),
      replayed: res.headers.get('Idempotent-Replayed') === 'true',
    })
  }

  // These have no body, and reading one as JSON would throw.
  if (res.status === 204 || res.status === 205) {
    return undefined as T
  }
  return res.json()
}

// Every list route takes limit (1 to 100, default 50) and offset, and returns
// data and total (docs/api-surface.md, "Lists").
export type ListPage<T> = { data: T[]; total: number }

// The most rows that a list route sends.
const LIST_PAGE_MAX = 100

// listAll reads every page of a list. Use it where all rows are needed, such as
// in a picker. With one page, the rest would be missing and nobody would see
// it.
export async function listAll<T>(path: string, query?: Record<string, string>): Promise<ListPage<T>> {
  const data: T[] = []
  for (let offset = 0; ; offset += LIST_PAGE_MAX) {
    const qs = new URLSearchParams(query)
    qs.set('limit', String(LIST_PAGE_MAX))
    qs.set('offset', String(offset))
    const page = await apiRequest<ListPage<T>>('GET', `${path}?${qs}`)
    data.push(...page.data)
    if (page.data.length < LIST_PAGE_MAX || data.length >= page.total) return { data, total: page.total }
  }
}

// listByIds reads the rows with these IDs, 100 in each request.
async function listByIds<T>(path: string, ids: string[]): Promise<ListPage<T>> {
  const data: T[] = []
  for (let i = 0; i < ids.length; i += LIST_PAGE_MAX) {
    const chunk = ids.slice(i, i + LIST_PAGE_MAX)
    const page = await apiRequest<ListPage<T>>('GET', `${path}?ids=${chunk.join(',')}&limit=${chunk.length}`)
    data.push(...page.data)
  }
  return { data, total: data.length }
}

export const api = {
  // Customers
  listCustomers: (params?: string) =>
    apiRequest<{ data: Customer[]; total: number }>('GET', `/customers${params ? '?' + params : ''}`),
  // Any number of customers, 100 in each request.
  listCustomersByIds: (ids: string[]) => listByIds<Customer>('/customers', ids),
  getCustomer: (id: string) =>
    apiRequest<Customer>('GET', `/customers/${id}`),
  createCustomer: (data: { external_id: string; display_name: string; email?: string; additional_emails?: string[]; plan_id?: string }) =>
    apiRequest<Customer>('POST', '/customers', data),
  rotateCostDashboardToken: (customerId: string) =>
    apiRequest<{ token: string; public_url: string; page_url: string }>('POST', `/customers/${customerId}/rotate-cost-dashboard-token`),
  listCustomerSentEmails: (customerId: string) =>
    listAll<SentEmail>(`/customers/${customerId}/sent-emails`),

  // Subscriptions
  listSubscriptions: (params?: string) =>
    apiRequest<{ data: Subscription[]; total: number }>('GET', `/subscriptions${params ? '?' + params : ''}`),

  // Pricing
  listMeters: () => listAll<Meter>('/meters'),
  getMeter: (id: string) =>
    apiRequest<Meter>('GET', `/meters/${id}`),
  createMeter: (data: { event_name: string; name: string; unit?: string }) =>
    apiRequest<Meter>('POST', '/meters', data),
  updateMeter: (id: string, data: { name?: string; unit?: string }) =>
    apiRequest<Meter>('PATCH', `/meters/${id}`, data),
  customerUsage: (customerId: string, params?: { from?: string; to?: string }) => {
    const qs = new URLSearchParams()
    if (params?.from) qs.set('from', params.from)
    if (params?.to) qs.set('to', params.to)
    const q = qs.toString()
    return apiRequest<CustomerUsage>('GET', `/customers/${customerId}/usage${q ? '?' + q : ''}`)
  },
  listPlans: () => listAll<Plan>('/plans'),
  // Only this has used, and not the list.
  getPlan: (id: string) =>
    apiRequest<PlanDetail>('GET', `/plans/${id}`),
  createPlan: (data: { code: string; name: string; currency: string; prices?: PriceInput[] }) =>
    apiRequest<PlanDetail>('POST', '/plans', data),
  updatePlan: (id: string, data: Partial<{ name: string; status: string; default_for_new_customers: boolean }>) =>
    apiRequest<PlanDetail>('PATCH', `/plans/${id}`, data),

  // The prices of a plan (ADR-130). If no subscription has used the plan, a
  // change counts at once ("now"). Otherwise it counts from each customer's
  // next billing period ("next_period"), or at once with effective "from_now".
  // Removing a price sends that in the query.
  addPlanPrice: (planId: string, data: PriceInput & { effective?: 'from_now' }) =>
    apiRequest<PriceWrite>('POST', `/plans/${planId}/prices`, data),
  updatePlanPrice: (planId: string, priceId: string, data: PriceShape & { effective?: 'from_now' }) =>
    apiRequest<PriceWrite>('PATCH', `/plans/${planId}/prices/${priceId}`, data),
  removePlanPrice: (planId: string, priceId: string, effective?: 'from_now') =>
    apiRequest<PriceWrite>('DELETE', `/plans/${planId}/prices/${priceId}${effective ? `?effective=${effective}` : ''}`),

  // Invoices
  listInvoices: (params?: string) =>
    apiRequest<{ data: Invoice[]; total: number }>('GET', `/invoices${params ? '?' + params : ''}`),
  getInvoice: (id: string) =>
    apiRequest<{ invoice: Invoice; line_items: LineItem[] }>('GET', `/invoices/${id}`),
  // Makes a draft with its lines, which cannot be changed later. Without a
  // period it is now, and without terms they are the account's. The key is
  // required. A second try with it returns the first invoice and makes no
  // other.
  createInvoice: (data: {
    customer_id: string
    currency?: string
    billing_period_start?: string
    billing_period_end?: string
    net_payment_term_days?: number
    memo?: string
    line_items: { description: string; quantity: number; unit_amount_cents: number }[]
  }, idempotencyKey: string) => apiRequest<Invoice>('POST', '/invoices', data, { idempotencyKey }),
  finalizeInvoice: (id: string) =>
    apiRequest<Invoice>('POST', `/invoices/${id}/finalize`),
  voidInvoice: (id: string) =>
    apiRequest<Invoice>('POST', `/invoices/${id}/void`),
  // Records money that came another way, such as a cheque. It works for an
  // unpaid or a written-off invoice. note is for the operator.
  recordOfflineInvoicePayment: (id: string, data: { note?: string }) =>
    apiRequest<Invoice>('POST', `/invoices/${id}/record-payment`, data),
  rotateInvoicePublicToken: (id: string) =>
    apiRequest<Invoice>('POST', `/invoices/${id}/rotate-public-token`),
  collectPayment: (id: string) =>
    apiRequest<Invoice>('POST', `/invoices/${id}/collect`),
  // Without additionalEmails, the server uses the customer's saved ones. An
  // empty list means only the main address (ADR-082).
  sendInvoiceEmail: (invoiceId: string, email: string, additionalEmails?: string[]) =>
    apiRequest<{ status: string }>('POST', `/invoices/${invoiceId}/send`,
      additionalEmails === undefined ? { email } : { email, additional_emails: additionalEmails }),

  // Emails a credit note. additionalEmails works as above.
  sendCreditNoteEmail: (creditNoteId: string, email: string, additionalEmails?: string[]) =>
    apiRequest<{ status: string }>('POST', `/credit-notes/${creditNoteId}/send`,
      additionalEmails === undefined ? { email } : { email, additional_emails: additionalEmails }),
  getPaymentTimeline: (invoiceId: string) =>
    apiRequest<{ events: TimelineEvent[]; degraded: string[]; truncated: boolean }>('GET', `/invoices/${invoiceId}/payment-timeline`),

  // The customer's cards. A card is always entered on Stripe's page and never
  // here.
  listCustomerPaymentMethods: (customerId: string) =>
    listAll<CustomerPaymentMethod>(`/customers/${customerId}/payment-methods`),
  setDefaultCustomerPaymentMethod: (customerId: string, pmId: string) =>
    apiRequest<CustomerPaymentMethod>('POST', `/customers/${customerId}/payment-methods/${pmId}/default`),
  detachCustomerPaymentMethod: (customerId: string, pmId: string) =>
    apiRequest<CustomerPaymentMethod>('DELETE', `/customers/${customerId}/payment-methods/${pmId}`),
  createCustomerSetupSession: (customerId: string, returnUrl?: string) =>
    apiRequest<{ url: string; session_id: string }>('POST', `/customers/${customerId}/payment-methods/setup-session`, returnUrl ? { return_url: returnUrl } : {}),
  // Emails the customer a link to enter a card. The link is not returned. note
  // is put before the text.
  sendCustomerSetupEmail: (customerId: string, note?: string) =>
    apiRequest<{ to: string; subject: string }>('POST', `/customers/${customerId}/payment-methods/send-setup-email`, note ? { note } : {}),

  // Credits. balance chooses only those that are used up ("out") or under the
  // account's limit ("low").
  listBalances: (balance?: ListCreditBalancesBalance) =>
    listAll<CreditBalance>('/credits/balances', balance ? { balance } : undefined),
  // How many balances match, without the rows.
  listBalanceTotal: (query: string) =>
    apiRequest<{ data: CreditBalance[]; total: number }>('GET', `/credits/balances?${query}&limit=1`),
  // One balance for each currency in which the customer has credit (ADR-129).
  getBalance: (customerId: string) =>
    apiRequest<{ data: CreditBalance[] }>('GET', `/credits/balance/${customerId}`),
  // Each grant with what was given, used and left, and totals for each kind.
  listCreditGrants: (customerId: string, includeExhausted = false) =>
    apiRequest<CreditGrantsResponse>('GET', `/credits/grants/${customerId}${includeExhausted ? '?include_exhausted=true' : ''}`),
  grantCredits: (data: { customer_id: string; currency: string; amount_cents: number; description: string; expires_at?: string; grant_kind?: 'promotional' }, idempotencyKey?: string) =>
    apiRequest<CreditLedgerEntry>('POST', '/credits/grant', data, { idempotencyKey }),
  adjustCredits: (data: { customer_id: string; currency: string; amount_cents: number; description: string }, idempotencyKey?: string) =>
    apiRequest<CreditLedgerEntry>('POST', '/credits/adjust', data, { idempotencyKey }),
  listLedger: (customerId: string, params?: { entry_type?: string; limit?: number; offset?: number; sort?: string; dir?: string }) => {
    const qs = new URLSearchParams()
    if (params?.entry_type) qs.set('entry_type', params.entry_type)
    if (params?.limit) qs.set('limit', String(params.limit))
    if (params?.offset) qs.set('offset', String(params.offset))
    if (params?.sort) qs.set('sort', params.sort)
    if (params?.dir) qs.set('dir', params.dir)
    const q = qs.toString()
    return apiRequest<{ data: CreditLedgerEntry[]; total: number }>('GET', `/credits/ledger/${customerId}${q ? '?' + q : ''}`)
  },

  // Everything for the customer's page in one answer. Unknown customers give a
  // 404.
  customerOverview: (customerId: string) =>
    apiRequest<CustomerOverview>('GET', `/customers/${customerId}/overview`),

  // Usage
  listUsageEvents: (params?: string) =>
    apiRequest<{ data: UsageEvent[]; total: number }>('GET', `/usage-events${params ? '?' + params : ''}`),
  // The totals for the Usage page. It takes the filters of listUsageEvents but
  // no page, so it counts everything. Quantities are text, to keep every digit.
  // Make them numbers only to show them.
  aggregateUsageEvents: (params?: string) =>
    apiRequest<UsageEventsAggregate>(
      'GET',
      `/usage-events/aggregate${params ? '?' + params : ''}`,
    ),

  // Customer updates
  updateCustomer: (id: string, data: { display_name?: string; email?: string; additional_emails?: string[]; status?: 'active' | 'archived'; stop_when_credit_runs_out?: boolean }) =>
    apiRequest<Customer>('PATCH', `/customers/${id}`, data),

  // Subscription detail
  getSubscription: (id: string) =>
    apiRequest<Subscription>('GET', `/subscriptions/${id}`),
  // Estimates the customer's next invoice from the usage so far. For other
  // dates, use the customer's usage with from and to.
  createInvoicePreview: (data: { customer_id: string }) =>
    apiRequest<InvoicePreview>('POST', '/invoices/create_preview', data),

  // Billing profile
  getBillingProfile: (customerId: string) =>
    apiRequest<BillingProfile>('GET', `/customers/${customerId}/billing-profile`),
  upsertBillingProfile: (customerId: string, data: Partial<BillingProfile>) =>
    apiRequest<BillingProfile>('PUT', `/customers/${customerId}/billing-profile`, data),

  // The server's email setup, which cannot be changed here, and a test email to
  // the signed-in user. An API key cannot use them.
  getEmailSettings: () =>
    apiRequest<EmailSettingsStatus>('GET', '/settings/email'),
  sendTestEmail: () =>
    apiRequest<{ sent_to: string }>('POST', '/settings/email/test'),

  // Credit Notes
  listAllCreditNotes: (query: Record<string, string>) => listAll<CreditNote>('/credit-notes', query),
  listInvoicesByIds: (ids: string[]) => listByIds<Invoice>('/invoices', ids),
  listCreditNotes: (params?: string) => apiRequest<ListPage<CreditNote>>('GET', `/credit-notes${params ? '?' + params : ''}`),
  // Every credit note of an invoice.
  listInvoiceCreditNotes: (invoiceId: string) => listAll<CreditNote>('/credit-notes', { invoice_id: invoiceId }),
  // The number of all notes, and the money of the issued ones for each
  // currency. The list has at most 100 notes, so it cannot give these.
  getCreditNoteStats: () => apiRequest<CreditNoteStats>('GET', '/credit-notes/stats'),
  // Records a refund that someone made in Stripe (ADR-134). The amount and the
  // reason come from that refund. The key is required. A second try with it
  // returns the first answer and makes no other note.
  createCreditNote: (data: {
    invoice_id: string
    stripe_refund_id: string
  }, idempotencyKey: string) => apiRequest<CreditNote>('POST', '/credit-notes', data, { idempotencyKey }),
  retryCreditNoteRefund: (id: string) => apiRequest<CreditNote>('POST', `/credit-notes/${id}/retry-refund`),

  // Ready-made price lists, and plans made from them.
  listPriceLists: () => listAll<PriceList>('/price-lists'),
  createPlanFromPriceList: (key: string, body: CreatePlanFromPriceListBody) =>
    apiRequest<PlanDetail>('POST', `/price-lists/${key}/plans`, body),

  // The preview changes nothing. The update does exactly what the preview with
  // that fingerprint showed.
  previewPlanPriceUpdate: (id: string, body: { markup_percent: string; providers: string[] }) =>
    apiRequest<UpdatePricesPreview>('POST', `/plans/${id}/update-prices/preview`, body),
  updatePlanPrices: (id: string, body: { markup_percent: string; providers: string[]; fingerprint: string; effective?: 'from_now' }) =>
    apiRequest<UpdatePricesPreview>('POST', `/plans/${id}/update-prices`, body),

  // Audit log. total stops at 10,001, which means "more than 10,000".
  listAuditLog: (params?: string) => apiRequest<ListPage<AuditEntry>>('GET', `/audit-log${params ? '?' + params : ''}`),

  // Webhooks
  listWebhookEndpoints: () => listAll<WebhookEndpoint>('/webhook-endpoints/endpoints'),
  getWebhookEndpoint: (id: string) => apiRequest<WebhookEndpoint>('GET', `/webhook-endpoints/endpoints/${id}`),
  createWebhookEndpoint: (data: { url: string; description?: string; events?: string[] }) => apiRequest<{ endpoint: WebhookEndpoint; secret: string }>('POST', '/webhook-endpoints/endpoints', data),
  // Changes an endpoint and keeps its secret, so the receiver has nothing to
  // change.
  updateWebhookEndpoint: (id: string, data: { url?: string; description?: string; events?: string[]; active?: boolean }) =>
    apiRequest<WebhookEndpoint>('PATCH', `/webhook-endpoints/endpoints/${id}`, data),
  deleteWebhookEndpoint: (id: string) => apiRequest<{ status: string }>('DELETE', `/webhook-endpoints/endpoints/${id}`),
  rotateWebhookSecret: (id: string) => apiRequest<{ secret: string; secondary_valid_until?: string }>('POST', `/webhook-endpoints/endpoints/${id}/rotate-secret`),
  // A page of the deliveries to one endpoint, newest first, each with the type
  // of its event. An unknown ID gives a 404.
  listWebhookEndpointDeliveries: (id: string, page: { limit: number; offset: number }) =>
    apiRequest<ListPage<EndpointDelivery>>('GET', `/webhook-endpoints/endpoints/${id}/deliveries?limit=${page.limit}&offset=${page.offset}`),
  // Sends one delivery again, only to this endpoint. Sending the event again
  // would go to every endpoint, also to those that already have it.
  replayWebhookDelivery: (endpointId: string, deliveryId: string) =>
    apiRequest<{ event_id: string; replay_of: string; delivery_id: string; status: string }>(
      'POST',
      `/webhook-endpoints/endpoints/${endpointId}/deliveries/${deliveryId}/replay`,
    ),
  // A page of the events, newest first, each with its customer and the state of
  // its deliveries.
  listWebhookEvents: (page: { limit: number; offset: number }) =>
    apiRequest<ListPage<WebhookEvent>>('GET', `/webhook-endpoints/events?limit=${page.limit}&offset=${page.offset}`),

  // Sends an event again to every endpoint that wants it. The server makes a
  // copy and returns its ID, so that the page can mark it.
  replayWebhookEventV2: (id: string) =>
    apiRequest<{ event_id: string; replay_of: string; status: string }>(
      'POST',
      `/webhook_events/${id}/replay`,
    ),
  listWebhookDeliveries: (id: string) =>
    apiRequest<WebhookDeliveriesResponse>(
      'GET',
      `/webhook_events/${id}/deliveries`,
    ),

  // Analytics
  getAnalyticsOverview: (period?: string) =>
    apiRequest<AnalyticsOverview>('GET', `/analytics/overview${period ? `?period=${period}` : ''}`),
  // Every provider cost rate.
  listProviderCosts: () => listAll<ProviderCostRate>('/provider-costs'),

  // The usage of the last 30 days that no price bills, for Home.
  listUnpricedUsage: () => apiRequest<ListUnpricedUsage200>('GET', '/usage/unpriced'),

  // API Keys
  listApiKeys: () => listAll<APIKey>('/api-keys'),
  createApiKey: (data: { name: string; key_type: string; expires_at?: string }) => apiRequest<APIKeyCreated>('POST', '/api-keys', data),
  revokeApiKey: (id: string) => apiRequest<APIKey>('DELETE', `/api-keys/${id}`),
  rotateApiKey: (id: string, expires_in_seconds?: number) =>
    apiRequest<APIKeyRotation>(
      'POST',
      `/api-keys/${id}/rotate`,
      expires_in_seconds !== undefined ? { expires_in_seconds } : undefined,
    ),

  // The account's Stripe keys. The server encrypts them and never sends them
  // back, only how they begin and end and whether they work. Deleting them
  // disconnects Stripe for that mode.
  listStripeCredentials: () => apiRequest<{ data: StripeProviderCredentials[] }>('GET', '/settings/stripe'),
  connectStripe: (data: { livemode: boolean; secret_key: string; publishable_key: string; webhook_secret?: string }) =>
    apiRequest<StripeProviderCredentials>('POST', '/settings/stripe', data),
  deleteStripeCredentials: (mode: 'live' | 'test') =>
    apiRequest<void>('DELETE', `/settings/stripe/${mode}`),
  // Saves only the webhook secret. It comes later, because Stripe shows it only
  // after the webhook is entered there.
  setStripeWebhookSecret: (mode: 'live' | 'test', webhook_secret: string) =>
    apiRequest<StripeProviderCredentials>('PATCH', `/settings/stripe/${mode}/webhook`, { webhook_secret }),

}

// Types
//
// SentEmail is an email to a customer, for "Sent emails" on their page: about
// an invoice, in the last 30 days, newest first. payment_setup_request,
// dunning_warning and dunning_escalation are from older releases.
export interface SentEmail {
  id: string
  email_type: string
  recipient: string
  status: 'pending' | 'dispatched' | 'failed' | 'skipped' | string
  invoice_number?: string
  last_error?: string
  created_at: string
  dispatched_at?: string
}

export interface Customer {
  id: string
  external_id: string
  display_name: string
  email: string
  // Get a copy of every billing email (ADR-082).
  additional_emails?: string[]
  status: string
  // Whether GET /v1/gate refuses the customer when their credit is used up.
  stop_when_credit_runs_out: boolean
  // The plan of the active subscription, or null.
  plan_id: string | null
  created_at: string
}

// Is there only while the billing of the subscription fails. Every billing run
// tries again.
export interface BillingFailure {
  last_error: string
  failed_at: string
}

export interface Subscription {
  id: string
  billing_failure?: BillingFailure
  display_name: string
  customer_id: string
  // Missing only on a canceled subscription from an older release.
  plan_id?: string
  status: SubscriptionStatus
  current_billing_period_start?: string
  current_billing_period_end?: string
  // The period as text, with its last day ("Jun 1 – Jun 30"), in the account's
  // zone (ADR-077). Show this. Do not work it out from the start and end,
  // because the end is the start of the next period.
  current_billing_period_display?: string
  // When the customer started on the plan.
  started_at?: string
  canceled_at?: string
  created_at: string
}

// What an invoice needs someone to do. The server works it out (ADR-009). The
// fields are those of domain.Attention.
export type AttentionSeverity = 'info' | 'warning' | 'critical'

// These codes come from api/openapi.yaml.
export interface AttentionActionItem {
  code: AttentionAction
  label?: string
  target_id?: string
}


export interface InvoiceAttention {
  severity: AttentionSeverity
  reason: AttentionReason
  // At most two lines, with "\n" between them: the cause, and a fact that must
  // be seen at once, such as an email that was sent.
  message: string
  actions?: AttentionActionItem[]
  // The exact case, such as "payment.declined". New ones can be added at any
  // time.
  code?: string
  // More about it in our words, shown under "Detail". Empty if the rest is
  // enough.
  detail?: string
  // Exactly what the provider answered, such as Stripe's last_payment_error,
  // shown under "Provider response". Empty if it was not asked or did not
  // answer (ADR-025).
  provider_response?: string
  // When it began.
  since?: string
  // The invoice's due date. Nothing happens by itself on that day.
  due_by?: string
}

export interface Invoice {
  id: string
  invoice_number: string
  customer_id: string
  subscription_id: string
  status: string
  payment_status: string
  currency: string
  subtotal_cents: number
  discount_cents: number
  tax_amount_cents: number
  tax_rate: number
  tax_name: string
  tax_country?: string
  tax_id?: string
  tax_provider?: string
  tax_calculation_id?: string
  tax_transaction_id?: string
  tax_reverse_charge?: boolean
  tax_exempt_reason?: string
  // Is there only if someone has to act. The server works it out (ADR-009).
  attention?: InvoiceAttention
  total_amount_cents: number
  amount_due_cents: number
  amount_paid_cents: number
  credits_applied_cents: number
  billing_period_start: string
  billing_period_end: string
  // The period as text, with its last day ("Jun 1, 2028 – Jun 30, 2028"), in
  // the invoice's zone (ADR-058). Show this. Do not work it out from the start
  // and end, because the end is the start of the next period. Empty for an
  // invoice without a period.
  billing_period_display?: string
  // The zone of the invoice's dates. It is saved with the invoice, so the dates
  // stay when the account's zone changes (ADR-077). Pass it to
  // formatCivilPeriod for the period of a line. If it is empty, the account's
  // zone is used.
  billing_timezone?: string
  stripe_payment_intent_id?: string
  // The payment that needs a review (ADR-068). "Open in Stripe" in the notice
  // opens it.
  payment_anomaly_payment_intent_id?: string
  last_payment_error?: string
  issued_at?: string
  due_at?: string
  voided_at?: string
  paid_at?: string
  // When Hardcount sent the invoice by itself, because no card could pay it.
  // The answer to finalizing already has it. Email invoice does not set it.
  invoice_emailed_at?: string
  // Set when the invoice is finalized. Empty on a draft, and on some old
  // invoices.
  public_token?: string
  created_at: string
}

export interface LineItem {
  id: string
  line_type: string
  description: string
  // The exact quantity as text, such as "3" or "1.5". Show it with
  // formatLineQuantity.
  quantity: string
  // The exact price of one unit in cents, as text: "0.3" is $0.003. It is the
  // price from the plan, if the line has one, and otherwise the amount divided
  // by the quantity. So it may not be exactly amount ÷ quantity (ADR-054). Show
  // it with formatRate, because rounded to cents it would be $0.00.
  unit_amount_decimal: string
  // The meter of a usage line, for the link to its events. Other lines have
  // none.
  meter_id?: string
  // The unit of the meter, such as "tokens". With it, a price can be shown for
  // 1M (invoiceLineRate in priceDisplay).
  meter_unit?: string
  amount_cents: number
  total_amount_cents: number
  tax_amount_cents?: number
  tax_rate?: number
  tax_jurisdiction?: string
  tax_code?: string
  // Why the line has the tax it has. It is Stripe's word, such as
  // "standard_rated" or "reverse_charge", or one of ours:
  // "paid_from_prepaid_credit" on a usage line, and "prepaid_credit_purchase"
  // on a credit purchase from v0.12.0 or older. Otherwise it is empty.
  // taxReasonLabel in lib/taxReasons.ts makes the badge.
  tax_reason?: string
  currency: string
  // The period of the line. If it is null, it is the invoice's. An older
  // release billed the base fee in advance, so that line has the period after
  // the invoice's.
  billing_period_start?: string | null
  billing_period_end?: string | null
}

export interface TimelineEvent {
  // The key of the row. Do not use the time, because two rows can have the same
  // (ADR-104).
  id?: string
  timestamp: string
  // Where the row comes from, such as `lifecycle`, `payment` or `email`. It is
  // a string, so that an unknown one is still shown.
  source: string
  event_type: string
  status: string
  description: string
  error?: string
  amount_cents?: number
  currency?: string
  payment_intent_id?: string
  // A second line of text. invoice.paid has the card here ("via Visa ••••
  // 4242", ADR-020).
  detail?: string
  // The row in the words of the activity (ADR-128). ActivityList shows it, and
  // an invoice always has it.
  line?: ActivityLine
}

export interface CreditBalance {
  customer_id: string
  balance_cents: number
  total_granted: number
  total_used: number
  total_expired: number
  // Credit taken back with a refunded invoice, and credit that an operator
  // deducted. granted = used + expired + revoked + deducted + balance.
  total_revoked: number
  total_deducted: number
  // A customer with credit in two currencies has two balances (ADR-129).
  currency: string
}

// A grant: what was given and what became of it.
export interface CreditGrantSummary {
  id: string
  entry_type: string
  currency: string
  grant_kind?: 'commit' | 'promotional' | ''
  description: string
  amount_cents: number
  consumed_cents: number
  remaining_cents: number
  // The parts of consumed_cents that paid for nothing: credit that expired, was
  // taken back when a credit note refunded its invoice, or was deducted by an
  // operator. used = consumed - expired - revoked - deducted.
  expired_cents: number
  revoked_cents: number
  deducted_cents: number
  expires_at?: string
  source_invoice_id?: string
  created_at: string
}

// What is left in one currency, for each kind of credit.
export interface CreditRemaining {
  currency: string
  commit_remaining_cents: number
  promotional_remaining_cents: number
  other_remaining_cents: number
}

export interface CreditGrantsResponse {
  grants: CreditGrantSummary[]
  // Only currencies with credit left, sorted by currency.
  remaining_by_currency: CreditRemaining[]
}

// CustomerPaymentMethod is a card of a customer: its brand, last four digits
// and expiry. The whole number never comes here.
export type CustomerPaymentMethod = PaymentMethod

export interface CreditLedgerEntry {
  id: string
  customer_id: string
  entry_type: string
  // The currency of this entry, and of balance_after (ADR-129).
  currency: string
  amount_cents: number
  balance_after: number
  description: string
  invoice_id: string
  expires_at?: string
  created_at: string
  // 'commit' for credit that an invoice sold, and 'promotional' for free
  // credit, which is used first. Without it, the credit counts as paid
  // (ADR-078).
  grant_kind?: string
  // The invoice that sold this credit.
  source_invoice_id?: string
}

export interface CustomerOverview {
  customer_id: string
  active_subscriptions: Subscription[]
  recent_invoices: Invoice[]
  // What the customer owes on all finalized invoices that are not paid. Voided
  // and written-off ones do not count.
  outstanding_balance?: {
    // Adds different currencies together, so show by_currency instead.
    total_cents: number
    unpaid_count: number
    // An amount for each currency, the largest first.
    by_currency?: { currency: string; amount_cents: number }[]
    // Credit has paid a part of one of these invoices.
    credit_applied?: boolean
  }
}

export interface Meter {
  id: string
  // The event_name that usage events send for this meter.
  event_name: string
  name: string
  unit: string
  created_at: string
}

export interface Plan {
  id: string
  code: string
  name: string
  currency: string
  status: string
  // New customers without a plan_id start on this plan. At most one plan in
  // each mode has it.
  default_for_new_customers: boolean
  // The prices that count from now on. The meters of a plan are those with a
  // price.
  prices: PlanPrice[]
  created_at: string
}

// Also the answer to creating and updating a plan.
export interface PlanDetail extends Plan {
  // Whether a subscription has used the plan. Then a new price counts from each
  // customer's next period, and not at once.
  used: boolean
  // The price list from which the plan was made, if there was one.
  price_list?: PlanPriceList
}

// quantity × unit_amount_cents. The price is text, in cents, with any number of
// decimals.
export interface PriceShape {
  unit_amount_cents: string
}

export interface PriceInput extends PriceShape {
  meter_id: string
  dimension_match?: Record<string, string>
}

// PlanPrice is a price of a plan. Each has a different meter and
// dimension_match. Its currency is the plan's.
export interface PlanPrice {
  id: string
  plan_id: string
  meter_id: string
  dimension_match: Record<string, string>
  unit_amount_cents: string
  created_at: string
  updated_at: string
}

export interface PriceWrite extends PlanPrice {
  effective: 'now' | 'next_period' | 'from_now'
  removed?: boolean
}

export interface UsageEvent {
  id: string
  customer_id: string
  meter_id: string
  subscription_id: string
  // Text, to keep every digit. Make it a number only to show it.
  quantity: string
  // Labels, with any names. A price counts an event that has all labels of its
  // dimension_match (docs/dev/design/multi-dim-meters.md).
  dimensions?: Record<string, string | number | boolean>
  idempotency_key: string
  timestamp: string
}

// The answer of GET /v1/usage-events/aggregate. It takes the filters of
// listUsageEvents but no page, so it counts everything. Quantities are text, to
// keep every digit.
export interface UsageEventsAggregate {
  total_events: number
  // Adds all meters together, whatever their unit, so it is not shown.
  total_units: string
  active_meters: number
  active_customers: number
  by_meter: UsageMeterTotal[]
}

// One meter. total is the sum of its values, and daily has only days with
// events.
export interface UsageMeterTotal {
  meter_id: string
  total: string
  events: number
  customers: number
  peak: string
  daily: { date: string; value: string }[]
}

// The answer of GET /v1/customers/{id}/usage. totals has an entry for each
// currency. warnings are sentences that can be shown.
export interface CustomerUsage {
  customer_id: string
  period: {
    from: string
    to: string
    source: 'current_billing_cycle' | 'explicit'
  }
  subscriptions: CustomerUsageSubscription[]
  meters: CustomerUsageMeter[]
  totals: { currency: string; amount_cents: number }[]
  warnings: string[]
  // For the chart: an entry for each day in UTC, also for days without usage.
  // per_meter has the quantity of each meter, by its ID.
  buckets: CustomerUsageBucket[]
}

export interface CustomerUsageBucket {
  bucket_start: string
  per_meter: Record<string, string>
}

export interface CustomerUsageSubscription {
  id: string
  plan_id: string
  plan_name: string
  currency: string
  current_period_start: string
  current_period_end: string
}

export interface CustomerUsageMeter {
  meter_id: string
  event_name: string
  meter_name: string
  unit: string
  currency: string
  total_quantity: string
  total_amount_cents: number
  prices: CustomerUsagePrice[]
}

// A price of a plan with its usage. Usage that no price of the plan covers has
// a row with no_price.
export interface CustomerUsagePrice {
  price_id?: string
  plan_id: string
  dimension_match?: Record<string, string>
  quantity: string
  amount_cents: number
  // The price of one unit in cents, as text, as on the invoice line. If it
  // changed in this time, it is the amount divided by the quantity. Show it
  // with formatRate, because rounded to cents it would be $0.00. "__other__",
  // which the chart adds itself, has none.
  unit_amount_decimal?: string
  // No price of the plan covers this usage, so it is not billed. Often a label
  // has a value that no price names. It is shown as a warning.
  no_price?: boolean
}

export type CustomerTaxStatus = 'standard' | 'exempt' | 'reverse_charge'

export interface BillingProfile {
  customer_id: string
  legal_name: string
  // There is no email here. The address is customers.email.
  phone: string
  address_line1: string
  address_line2: string
  city: string
  state: string
  postal_code: string
  country: string
  currency: string
  tax_status: CustomerTaxStatus
  tax_exempt_reason: string
  tax_id: string
  tax_id_type: string
  profile_status: string
}

export interface StripeProviderCredentials {
  id: string
  tenant_id: string
  livemode: boolean
  stripe_account_id?: string
  stripe_account_name?: string
  secret_key_prefix?: string
  secret_key_last4: string
  publishable_key: string
  webhook_secret_last4?: string
  has_webhook_secret: boolean
  verified_at?: string | null
  last_verified_error?: string
  // 'rejected' if Stripe refused the key, and 'unavailable' if Stripe could not
  // be asked. Old rows have none and count as rejected.
  last_verified_error_kind?: 'rejected' | 'unavailable'
  created_at: string
  updated_at: string
}

// The answer of /v1/invoices/create_preview. A meter with several prices has a
// line for each, with its dimension_match. totals has an entry for each
// currency. quantity is text, to keep every digit.
export interface InvoicePreview {
  customer_id: string
  subscription_id: string
  plan_name: string
  billing_period_start: string
  billing_period_end: string
  lines: InvoicePreviewLine[]
  totals: InvoicePreviewTotal[]
  warnings: string[]
  generated_at: string
}

export interface InvoicePreviewLine {
  line_type: string
  description: string
  meter_id?: string
  price_id?: string
  dimension_match?: Record<string, string>
  currency: string
  quantity: string
  unit_amount_cents: number
  amount_cents: number
}

export interface InvoicePreviewTotal {
  currency: string
  amount_cents: number
}

export interface CreditNote {
  id: string
  invoice_id: string
  customer_id: string
  credit_note_number: string
  status: string
  reason: string
  subtotal_cents: number
  total_cents: number
  refund_amount_cents: number
  credit_amount_cents: number
  out_of_band_amount_cents: number
  tax_amount_cents?: number
  tax_transaction_id?: string
  // True until Stripe Tax has recorded the note's tax.
  tax_reversal_pending: boolean
  // How the tax is taken back at Stripe Tax: 'lines' for each line, 'flat' if
  // Stripe splits the total itself, or 'none'.
  tax_reversal_mode: 'lines' | 'flat' | 'none'
  // Why the last try failed, in Stripe's words.
  tax_reversal_error?: string
  refund_status: string
  // Stripe's ID of the card refund, if there is one.
  stripe_refund_id?: string
  // True if the refund was made in Stripe and not by Hardcount (ADR-134).
  recorded_from_stripe?: boolean
  // True if the customer's bank returned the money after a dispute that it won.
  returned_by_bank?: boolean
  // When the operator said that the failed refund was paid back another way.
  returned_another_way_at?: string
  currency: string
  issued_at?: string
  voided_at?: string
  created_at: string
}

export interface AuditEntry {
  id: string
  actor_type: string
  actor_id: string
  actor_name?: string
  action: string
  resource_type: string
  resource_id: string
  resource_label?: string
  metadata?: Record<string, unknown>
  ip_address?: string
  request_id?: string
  created_at: string
}

export interface WebhookEndpoint {
  id: string
  url: string
  description: string
  events: string[]
  active: boolean
  created_at: string
  secret_last4?: string
  // Only after a rotation, while the old secret still works, which is 72 hours.
  // Deliveries are then signed with both, so that the receiver can change in
  // its own time.
  secondary_secret_last4?: string
  secondary_secret_expires_at?: string
}

// EndpointDelivery is a delivery to one endpoint. attempt_count says how often
// it was tried. An event that is sent again has a row of its own, with
// is_replay.
export interface EndpointDelivery {
  id: string
  event_id: string
  event_type: string
  is_replay: boolean
  replay_of_event_id?: string
  status: 'pending' | 'succeeded' | 'failed'
  status_code: number
  attempt_count: number
  response_body: string
  error: string
  created_at: string
  completed_at: string | null
  next_retry_at: string | null
}

// A delivery in the list of GET /v1/webhook_events/{id}/deliveries.
// TestWireShape_WebhookEventDeliveries checks the names.
export interface WebhookDeliveryView {
  id: string
  event_id: string
  endpoint_id: string
  // The receiver, also after the endpoint was deleted.
  endpoint_url: string
  endpoint_description: string
  attempt_no: number
  status: string  // "pending" | "succeeded" | "failed"
  status_code: number
  response_body: string
  error: string
  attempted_at: string
  completed_at: string | null
  next_retry_at: string | null
  is_replay: boolean
  replay_event_id: string
}

export interface WebhookDeliveriesResponse {
  root_event_id: string
  deliveries: WebhookDeliveryView[]
}

// AnalyticsOverview is OverviewResponse in internal/analytics/overview.go. All
// money is in cents.
export interface AnalyticsOverview {
  period: string
  // The account's default currency. revenue and paid_invoices count only that
  // one.
  currency: string
  revenue: number
  revenue_prev: number
  // What is due on open invoices, for each currency, with the default first.
  outstanding_by_currency: { currency: string; amount_cents: number }[]
  // The credit that customers have, for each currency, with the default first.
  credit_balance_by_currency: { currency: string; amount_cents: number }[]
  // The credit from top-ups that were paid in this time, for each currency.
  credit_sold_by_currency: { currency: string; amount_cents: number }[]
  // The usage on invoices that were issued in this time, for each currency.
  usage_billed_by_currency: { currency: string; amount_cents: number }[]
  paid_invoices: number
  open_invoices: number
  refunds_needing_attention: number
  usage_events: number
}

export async function downloadPDF(invoiceId: string, invoiceNumber: string) {
  const res = await fetchWithTimeout(`${API_BASE}/invoices/${invoiceId}/pdf`, {
    credentials: 'include',
  })
  // Without this, the error would be saved as if it were the PDF.
  if (!res.ok) {
    throw new Error(`Failed to download invoice PDF (${res.status})`)
  }
  const blob = await res.blob()
  const url = URL.createObjectURL(blob)
  const a = document.createElement('a')
  a.href = url
  a.download = `${invoiceNumber}.pdf`
  a.click()
  URL.revokeObjectURL(url)
}

export async function downloadCreditNotePDF(creditNoteId: string, creditNoteNumber: string) {
  const res = await fetchWithTimeout(`${API_BASE}/credit-notes/${creditNoteId}/pdf`, {
    credentials: 'include',
  })
  if (!res.ok) {
    throw new Error(`Failed to download credit note PDF (${res.status})`)
  }
  const blob = await res.blob()
  const url = URL.createObjectURL(blob)
  const a = document.createElement('a')
  a.href = url
  a.download = `${creditNoteNumber || creditNoteId}.pdf`
  a.click()
  URL.revokeObjectURL(url)
}

// These are in lib/money, which imports nothing. Import them from either.
export { getCurrencySymbol, formatCents, formatCentsBare, amountsByCurrencyText } from './money'

// formatTaxRate returns the rate without the %, with up to 4 decimals: 8.875
// gives "8.875", and 18 gives "18". Two decimals would show a wrong rate on an
// invoice (ADR-042).
export function formatTaxRate(rate: number): string {
  return rate.toFixed(4).replace(/\.?0+$/, '')
}

// formatRate shows the price of one unit, which comes in cents as text:
// "0.0003" is $0.000003. It shows every digit, and at least two decimals. Do
// not use formatCents, which would round it to $0.00. It moves the point in the
// text and never uses a number, because that could lose digits.
export function formatRate(cents: string | number, currency: string): string {
  return rateWithSymbol(cents, getCurrencySymbol(currency))
}

// formatLineQuantity shows the quantity of an invoice line, in the dashboard
// and on the customer's page.
export function formatLineQuantity(quantity: string): string {
  return Number(quantity).toLocaleString(undefined, { maximumFractionDigits: 12 })
}

// formatRateBare is formatRate without a currency, for an old row that does not
// say which it was.
export function formatRateBare(cents: string | number): string {
  return rateWithSymbol(cents, '')
}

function rateWithSymbol(cents: string | number, symbol: string): string {
  let s = (typeof cents === 'number' ? String(cents) : cents).trim()
  const neg = s.startsWith('-')
  if (neg) s = s.slice(1)
  if (!/^\d*\.?\d*$/.test(s) || s === '' || s === '.') return `${symbol}0.00`
  const [intRaw = '', fracRaw = ''] = s.split('.')
  // The digits without a point, and where the point goes. From cents to the
  // currency it moves two places to the left.
  const digits = (intRaw || '') + fracRaw
  const pointPos = (intRaw.length || 0) - 2
  let whole: string
  let frac: string
  if (pointPos <= 0) {
    whole = '0'
    frac = '0'.repeat(-pointPos) + digits
  } else {
    whole = digits.slice(0, pointPos)
    frac = digits.slice(pointPos)
  }
  whole = whole.replace(/^0+(?=\d)/, '') || '0'
  frac = frac.replace(/0+$/, '')
  if (frac.length < 2) frac = frac.padEnd(2, '0')
  const sign = neg && !(whole === '0' && /^0*$/.test(frac)) ? '-' : ''
  // Add commas, as formatCents and the PDF do. Work on the text, because a
  // number could lose digits.
  const groupedWhole = whole.replace(/\B(?=(\d{3})+(?!\d))/g, ',')
  return `${sign}${symbol}${groupedWhole}.${frac}`
}

// The account's zone, in which formatDate and formatDateTime show times.
// dates.ts reads it too (tenantTZ). AccountSettingsGate sets it before a page
// is drawn and clears it after signing out. On the customer's pages it is null.
//
// Never use it for something that is sent to the server. Take the zone from
// useTenantTimezone there (ADR-010).
let _tenantTimezone: string | null = null
const tenantTimezoneListeners = new Set<() => void>()

export function setTenantTimezone(tz: string | null): void {
  const next = tz || null
  if (next === _tenantTimezone) return
  _tenantTimezone = next
  for (const listener of tenantTimezoneListeners) listener()
}

export function getTenantTimezone(): string | null {
  return _tenantTimezone
}

// subscribeTenantTimezone calls listener when that zone changes, for
// AccountSettingsGate (useSyncExternalStore).
export function subscribeTenantTimezone(listener: () => void): () => void {
  tenantTimezoneListeners.add(listener)
  return () => { tenantTimezoneListeners.delete(listener) }
}

// formatDate shows a day, and formatDateTime a day and time ("May 5, 2026, 2:14
// PM PDT"). Both use the timezone that is passed, otherwise the account's, and
// otherwise the browser's. formatDateTime names the zone, but not if it is the
// browser's.
export function formatDate(iso: string, timezone?: string): string {
  const tz = timezone || _tenantTimezone || undefined
  return new Date(iso).toLocaleDateString('en-US', {
    year: 'numeric', month: 'short', day: 'numeric',
    ...(tz ? { timeZone: tz } : {}),
  })
}

export function formatDateTime(iso: string, timezone?: string): string {
  const tz = timezone || _tenantTimezone || undefined
  return new Date(iso).toLocaleString('en-US', {
    year: 'numeric', month: 'short', day: 'numeric',
    hour: 'numeric', minute: '2-digit',
    ...(tz ? { timeZone: tz, timeZoneName: 'short' } : {}),
  })
}

// Ages such as "2h ago" are in lib/effectiveNow (timeAgo).

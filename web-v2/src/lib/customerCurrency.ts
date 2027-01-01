// The currency of a customer, for every figure that has none of its own, such
// as a 0. The first of these counts, in the order that the server uses for an
// invoice (engine.invoiceCurrency, ADR-100):
//
// 1. the billing profile
// 2. the plan of the active subscription
// 3. the newest invoice
// 4. the account's default
//
// Credit does not need it, because each entry has its own (ADR-129).

import type { SubscriptionStatus } from './gen/schemas/subscriptionStatus'

export type CustomerCurrencySource = 'subscription' | 'billing_profile' | 'invoice' | 'workspace'

export interface CustomerCurrency {
  currency: string
  source: CustomerCurrencySource
}

export interface CurrencySubscription {
  status: SubscriptionStatus
  plan_id?: string
  current_billing_period_start?: string
  created_at?: string
}

export interface CurrencyInput {
  subscriptions?: readonly CurrencySubscription[]
  plans?: readonly { id: string; currency: string }[]
  billingProfileCurrency?: string | null
  invoices?: readonly { currency?: string; created_at?: string }[]
  workspaceDefault: string
}

export function resolveCustomerCurrency(input: CurrencyInput): CustomerCurrency {
  return customerOwnCurrency(input) ?? { currency: input.workspaceDefault.toUpperCase(), source: 'workspace' }
}

// customerOwnCurrency is the currency without the account's default, or
// undefined.
function customerOwnCurrency(input: Omit<CurrencyInput, 'workspaceDefault'>): CustomerCurrency | undefined {
  if (input.billingProfileCurrency) {
    return { currency: input.billingProfileCurrency.toUpperCase(), source: 'billing_profile' }
  }
  const planCurrency = new Map((input.plans ?? []).map(p => [p.id, p.currency]))
  // The server takes this currency for an invoice made by hand too (ADR-100).
  const live = (input.subscriptions ?? [])
    .filter(s => s.status === 'active')
    .sort((a, b) =>
      (b.current_billing_period_start ?? b.created_at ?? '').localeCompare(a.current_billing_period_start ?? a.created_at ?? ''))
  for (const sub of live) {
    const c = sub.plan_id ? planCurrency.get(sub.plan_id) : undefined
    if (c) return { currency: c.toUpperCase(), source: 'subscription' }
  }
  const newest = [...(input.invoices ?? [])]
    .filter(i => i.currency)
    .sort((a, b) => (b.created_at ?? '').localeCompare(a.created_at ?? ''))[0]
  if (newest?.currency) return { currency: newest.currency.toUpperCase(), source: 'invoice' }
  return undefined
}

// The state of a request. data stays if a later load fails, as in React Query.
export interface CurrencyQueryState {
  isLoading: boolean
  isError: boolean
  data?: unknown
}

// settledCustomerCurrency returns the currency once everything has loaded, and
// undefined until then or if something could not be loaded. A guess could be
// wrong, and the server would refuse an invoice in it. The page then shows "—"
// and New invoice is disabled. If only a later load fails, the older data still
// counts.
//
// Without the settings there is an answer only for a customer with a currency
// of their own.
export function settledCustomerCurrency(
  queries: readonly CurrencyQueryState[],
  input: () => Omit<CurrencyInput, 'workspaceDefault'> & { workspaceDefault: string | undefined },
): CustomerCurrency | undefined {
  if (queries.some(q => q.isLoading || (q.isError && q.data === undefined))) return undefined
  const i = input()
  if (i.workspaceDefault === undefined) return customerOwnCurrency(i)
  return resolveCustomerCurrency({ ...i, workspaceDefault: i.workspaceDefault })
}

// invoiceCurrencyPin says why the currency cannot be changed, or returns null
// if it can. If it comes from the billing profile or an active plan, the server
// refuses any other (409 customer_currency_conflict). The newest invoice and
// the default are only suggestions. The parameter what is the name of the thing
// being made, for the text.
export function invoiceCurrencyPin(c: CustomerCurrency, what = 'the invoice'): string | null {
  switch (c.source) {
    case 'billing_profile':
      return `This customer is billed in ${c.currency} (billing profile), so ${what} is too.`
    case 'subscription':
      return `This customer is billed in ${c.currency} (their plan), so ${what} is too.`
    default:
      return null
  }
}

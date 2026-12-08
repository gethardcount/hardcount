// The one answer to "which currency is this customer billed in?".
//
// Every money figure on a customer that has no currency of its own (an empty
// usage window, a margin with no revenue yet, the default of the New invoice
// and Grant credit dialogs) is shown in this currency. Before, each
// card fell back on its own: the credit balance took the billing profile and
// then the invoices, the usage and margin cards took the workspace default. A
// customer on a EUR plan with no profile and no invoice yet read $0.00 in
// three places and €45.00 in the fourth.
//
// Order, first match wins. It is the order the billing engine draws an
// invoice in (engine.invoiceCurrency, ADR-100), so the page shows the
// currency the next invoice will use:
//  1. the billing profile's currency;
//  2. the plan of the customer's active subscription (the
//     one whose period started last, the same "primary" pick
//     GET /v1/customers/{id}/usage makes). A plan has exactly one currency;
//  3. the newest invoice's currency;
//  4. the workspace default.
//
// Credit is not such a figure: each ledger row stores its own currency and
// pays only invoices in it (ADR-129), so credit amounts are shown in theirs.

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

// customerOwnCurrency is steps 1 to 3: the customer's own currency, or
// undefined when only the workspace default can answer.
function customerOwnCurrency(input: Omit<CurrencyInput, 'workspaceDefault'>): CustomerCurrency | undefined {
  if (input.billingProfileCurrency) {
    return { currency: input.billingProfileCurrency.toUpperCase(), source: 'billing_profile' }
  }
  const planCurrency = new Map((input.plans ?? []).map(p => [p.id, p.currency]))
  // An active subscription fixes the customer's currency: POST /v1/invoices
  // pins a manual invoice to it too (ADR-100).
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

// The state of one query feeding the answer (a react-query result fits).
// data is what the query last loaded; react-query keeps it when a later
// refresh fails.
export interface CurrencyQueryState {
  isLoading: boolean
  isError: boolean
  data?: unknown
}

// settledCustomerCurrency answers only once every query has loaded without
// error. While one loads, answering with the workspace default showed a EUR
// customer's figures in dollars for a moment. When one has failed, the
// fallback would be a guess: a failed billing-profile read would skip the
// profile's currency, and a New invoice dialog would open in a currency the
// engine then refuses. Undefined makes the page show "—" and keep New invoice
// disabled.
//
// A failed refresh is not a failed read: the query still holds what it loaded
// before, and the answer stays the one it gave.
//
// The workspace default is undefined while the account settings load or after
// they failed. Then only a customer with a currency of their own gets an
// answer, because the settings decide nothing for them.
export function settledCustomerCurrency(
  queries: readonly CurrencyQueryState[],
  input: () => Omit<CurrencyInput, 'workspaceDefault'> & { workspaceDefault: string | undefined },
): CustomerCurrency | undefined {
  if (queries.some(q => q.isLoading || (q.isError && q.data === undefined))) return undefined
  const i = input()
  if (i.workspaceDefault === undefined) return customerOwnCurrency(i)
  return resolveCustomerCurrency({ ...i, workspaceDefault: i.workspaceDefault })
}

// invoiceCurrencyPin is why a manual invoice can only be in the customer's
// currency, or null when it can be in any. POST /v1/invoices refuses another
// currency (409 customer_currency_conflict) when the billing profile sets it
// or a live subscription's plan does; the newest invoice and the workspace
// default only suggest one. The New invoice and Sell credit dialogs fix the
// picker and show this line; `what` names what is being made.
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

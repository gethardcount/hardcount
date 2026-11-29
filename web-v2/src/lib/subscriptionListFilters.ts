// The Subscriptions list tabs and the API filter each one sends. Most tabs
// are a status, but failing billing is not: it is its own server filter.

export const SUBSCRIPTION_TABS = [
  { value: '', label: 'All' },
  { value: 'active', label: 'Active' },
  { value: 'canceled', label: 'Canceled' },
  { value: 'billing_failing', label: 'Billing failing' },
] as const

export interface SubscriptionListParams {
  status?: string
  billing?: string
}

// subscriptionTabParams is the query a tab sends to GET /v1/subscriptions.
export function subscriptionTabParams(tab: string): SubscriptionListParams {
  if (tab === '') return {}
  if (tab === 'billing_failing') return { billing: 'failing' }
  return { status: tab }
}

// subscriptionTabEmptyTitle is the empty-state title when a tab has no rows.
export function subscriptionTabEmptyTitle(tab: string): string {
  if (tab === 'billing_failing') return 'No subscriptions with failing billing'
  return `No ${tab} subscriptions`
}

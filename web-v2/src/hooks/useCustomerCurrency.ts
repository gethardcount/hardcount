import { useQuery } from '@tanstack/react-query'
import { api, ApiError } from '@/lib/api'
import { profileOrAbsent } from '@/lib/billingProfileLoad'
import { settledCustomerCurrency, type CustomerCurrency } from '@/lib/customerCurrency'
import type { SubscriptionStatus } from '@/lib/gen/schemas/subscriptionStatus'
import { useTenantSettings } from '@/hooks/useTenantSettings'

// useCustomerSubscriptions returns a customer's active or canceled
// subscriptions, at most the newest 100. Ask for one status at a time. In a
// list of both, many canceled ones could push the active one out.
export function useCustomerSubscriptions(customerId: string | undefined, status: SubscriptionStatus) {
  return useQuery({
    queryKey: ['customer-subs-upcoming', customerId, status],
    queryFn: () => api.listSubscriptions(`customer_id=${encodeURIComponent(customerId!)}&status=${status}&limit=100`),
    enabled: !!customerId,
  })
}

// CustomerCurrencyRead is a customer's currency or, without it, the reason.
// With neither, it is still loading.
export interface CustomerCurrencyRead {
  currency?: CustomerCurrency
  // Set when something that is needed could not be loaded. retry loads it
  // again.
  failure?: { error: unknown; retry: () => void }
}

// useCustomerCurrency returns the currency of a customer
// (resolveCustomerCurrency). It reads the active subscriptions, all plans, the
// billing profile, the newest invoices and the account settings. Archived plans
// are needed too, because a customer can still be on one. The settings matter
// only if nothing else gives a currency.
//
// Until the customer's data has loaded there is no answer, and none if a part
// of it cannot be loaded (settledCustomerCurrency).
export function useCustomerCurrency(customerId: string | undefined): CustomerCurrencyRead {
  const subs = useCustomerSubscriptions(customerId, 'active')
  const plans = useQuery({
    queryKey: ['plans'],
    queryFn: () => api.listPlans(),
  })
  const profile = useQuery({
    queryKey: ['customer-billing-profile', customerId],
    queryFn: () => profileOrAbsent(
      () => api.getBillingProfile(customerId!),
      err => err instanceof ApiError && err.status === 404,
    ),
    enabled: !!customerId,
  })
  const overview = useQuery({
    queryKey: ['customer-overview', customerId],
    queryFn: () => api.customerOverview(customerId!),
    enabled: !!customerId,
  })
  const settings = useTenantSettings()
  const reads = [subs, plans, profile, overview]
  const currency = settledCustomerCurrency(reads, () => ({
    subscriptions: subs.data?.data,
    plans: plans.data?.data,
    billingProfileCurrency: profile.data?.currency,
    invoices: overview.data?.recent_invoices,
    workspaceDefault: settings.data?.default_currency,
  }))
  if (currency) return { currency }
  // What is still loading may give an answer. Only when nothing is loading,
  // report what failed.
  const failed = [...reads, settings].filter(q => q.isError && q.data === undefined)
  if (failed.length === 0 || reads.some(q => q.isLoading)) return {}
  return {
    failure: {
      error: failed[0].error,
      retry: () => { for (const q of failed) void q.refetch() },
    },
  }
}

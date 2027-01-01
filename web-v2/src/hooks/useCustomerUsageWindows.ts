import { useQuery } from '@tanstack/react-query'
import { api, type Customer, type CustomerUsage } from '@/lib/api'
import { lastInvoicedPeriod } from '@/lib/usageWindow'

// Queries that the Activity and Margin cards share (ADR-121).

// fetchCustomerUsageOrNull reads GET /v1/customers/{id}/usage. It returns null
// for a customer without a plan (422 customer_has_no_plan) and for one that
// does not exist (404), so that the card is empty and shows no error. Other
// errors are thrown.
export async function fetchCustomerUsageOrNull(
  customerId: string,
  params?: { from?: string; to?: string },
): Promise<CustomerUsage | null> {
  try {
    return await api.customerUsage(customerId, params)
  } catch (err) {
    if (err && typeof err === 'object' && 'status' in err && 'code' in err) {
      const s = (err as { status: number }).status
      const c = (err as { code?: string }).code
      if (s === 404) return null
      if (s === 422 && c === 'customer_has_no_plan') return null
    }
    throw err
  }
}

// useCurrentCycleUsage returns the usage of the customer's current billing
// period. The server chooses the period, so the request has no dates. The
// Activity card and the Margin card share it.
export function useCurrentCycleUsage(customer: Customer, enabled = true) {
  return useQuery({
    queryKey: ['customer-usage', customer.id, 'cycle'],
    queryFn: () => fetchCustomerUsageOrNull(customer.id),
    enabled,
  })
}

// useLastInvoicedPeriod returns the period of the customer's newest
// subscription invoice (lastInvoicedPeriod), or null. It reads 20 invoices,
// which is enough to find the one that ends last.
export function useLastInvoicedPeriod(customerId: string, enabled = true) {
  return useQuery({
    queryKey: ['customer-last-invoiced-period', customerId],
    queryFn: async () => {
      const qs = new URLSearchParams({ customer_id: customerId, sort: 'period', dir: 'desc', limit: '20' })
      const res = await api.listInvoices(qs.toString())
      return lastInvoicedPeriod(res.data)
    },
    enabled,
  })
}

// useLatestUsageAt returns the time of the customer's newest usage event, or
// null. The list has the newest first.
export function useLatestUsageAt(customerId: string, enabled = true) {
  return useQuery({
    queryKey: ['customer-latest-usage', customerId],
    queryFn: async () => {
      const qs = new URLSearchParams({ customer_id: customerId, limit: '1' })
      const res = await api.listUsageEvents(qs.toString())
      return res.data[0]?.timestamp ?? null
    },
    enabled,
  })
}

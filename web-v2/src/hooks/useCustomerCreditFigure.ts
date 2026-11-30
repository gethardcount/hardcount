import { useQuery } from '@tanstack/react-query'
import { api } from '@/lib/api'
import { useGetLiveCreditBalance } from '@/lib/gen/queries.gen'
import { creditFigure } from '@/lib/liveCredit'

// useCustomerCreditFigure reads a customer's credit for their page: the live
// read and the settled balance, each under one key, so the page's top figure
// and its Credit card share one request of each.
export function useCustomerCreditFigure(customerId: string) {
  const live = useGetLiveCreditBalance(customerId)
  const settled = useQuery({
    queryKey: ['customer-balance', customerId],
    queryFn: () => api.getBalance(customerId),
  })
  return {
    figure: creditFigure({ live: live.data, settled: settled.data, liveFailed: live.isError }),
    live,
    settled,
  }
}

import { useQuery } from '@tanstack/react-query'
import { api } from '@/lib/api'
import { useGetLiveCreditBalance } from '@/lib/gen/queries.gen'
import { creditFigure } from '@/lib/liveCredit'

// useCustomerCreditFigure reads a customer's credit: what is left now, and the
// balance without usage that is not billed yet. The figure at the top of the
// page and the Credits section both use it, and share the requests.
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

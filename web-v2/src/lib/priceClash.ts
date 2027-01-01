import { api, ApiError } from './api'
import { clashedPriceId } from './pricingCopy'

// waitingRemovalOf looks into the refusal of a price that counts from now (409
// price_conflict). If the price in the way is waiting to be removed at the next
// period, it returns its ID, and otherwise null. It reads the plan again, whose
// list leaves out such prices. With the old list, a price that someone has just
// added would look like one of them.
export async function waitingRemovalOf(err: unknown, planId: string): Promise<string | null> {
  if (!(err instanceof ApiError)) return null
  const id = clashedPriceId(err)
  if (!id) return null
  const plan = await api.getPlan(planId).catch(() => null)
  return plan && !plan.prices.some(p => p.id === id) ? id : null
}

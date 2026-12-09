import { api, ApiError } from './api'
import { clashedPriceId } from './pricingCopy'

// waitingRemovalOf returns the price a from-now write was refused for when
// that price is waiting to be removed at the next period, or null. The 409
// price_conflict names the price; the plan, read again now, lists every
// price but those waiting to be removed. Reading it again keeps a price
// added since the page loaded from passing for one being removed.
export async function waitingRemovalOf(err: unknown, planId: string): Promise<string | null> {
  if (!(err instanceof ApiError)) return null
  const id = clashedPriceId(err)
  if (!id) return null
  const plan = await api.getPlan(planId).catch(() => null)
  return plan && !plan.prices.some(p => p.id === id) ? id : null
}

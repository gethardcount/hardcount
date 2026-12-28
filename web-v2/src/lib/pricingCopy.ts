// Words for the plan, meter and price pages that depend on state. Plain
// functions so the unit tests can check each version.

// When a change on a used plan counts (ADR-130 §4, amendment 2026-12-08):
// from each customer's next billing period, the default, or from now.
export type PriceEffective = 'next_period' | 'from_now'

export const EFFECTIVE_QUESTION = 'When does it count?'

export const EFFECTIVE_LABELS: Record<PriceEffective, string> = {
  next_period: "From each customer's next billing period",
  from_now: 'From now',
}

// Until the next period an added price bills nothing, so its usage can stay
// unbilled. The hints for a price added and for an update that adds prices
// say so.
const NEXT_PERIOD_HINTS = {
  add: 'Until then, events this price matches are billed as they are today: by another price of the plan that matches them, or not at all.',
  price: "This period keeps today's prices.",
  update: "This period keeps today's prices.",
  update_adds: "This period keeps today's prices. Until the next one, usage that only an added price matches is not billed.",
}

// The hint under each choice: for a price added, a price changed, or an
// update from a price list, which changes many (update_adds when it also adds
// some). An added price has no old rate: before it, its events went to another
// price of the plan, or to none.
export function effectiveHint(what: 'add' | 'price' | 'update' | 'update_adds', e: PriceEffective): string {
  if (e === 'next_period') return NEXT_PERIOD_HINTS[what]
  switch (what) {
    case 'add':
      return 'Events this price matches pay it from the moment you save. Before that they are billed as they were: by another price of the plan that matched them, or not at all.'
    case 'price':
      return "Usage from the moment you save pays the new price. Usage before it keeps the old one, and this period's invoice shows a line for each."
    case 'update':
    case 'update_adds':
      return "Usage from the moment you update pays the new prices. Each changed price gets a line for before and after the update on this period's invoices."
  }
}

// When a change to a plan's usage prices applies (ADR-130 §5), said on the
// plan page before the operator changes anything.
export function planPricesNotice(used: boolean): string {
  return used
    ? "When you change a price, you choose when it counts: from each customer's next billing period, or from now. A subscriber who joins this plan after a change, by subscribing or moving to it, pays the new prices from then, unless the same subscription was on this plan earlier in that billing period."
    : 'No one has subscribed to this plan yet, so price changes apply at once.'
}

// The description of the add and change dialogs.
export function priceDialogDescription(used: boolean): string {
  return used
    ? 'This plan has had customers, so choose below when the change counts.'
    : planPricesNotice(false)
}

// The toast after a price write, from the server's own answer.
export function priceWriteToast(w: { effective: 'now' | PriceEffective; removed?: boolean }): string {
  if (w.effective === 'from_now') return w.removed ? 'Price removed. It stops counting from now.' : 'Price saved. It counts from now.'
  const what = w.removed ? 'Price removed' : 'Price saved'
  const when = w.effective === 'now' ? '' : ", from each customer's next billing period"
  return `${what}${when}.`
}

// The confirm for removing a price. The events it took go to the plan's next
// most specific price for them.
export function priceRemoveSentence(used: boolean, e: PriceEffective = 'next_period'): string {
  if (!used) return "It is removed at once. Its events go to another price of the plan that matches them, or aren't billed if none does."
  return e === 'from_now'
    ? "From now, its events go to another price of the plan that matches them, or aren't billed if none does. Events before now keep this price."
    : "From each customer's next billing period, its events go to another price of the plan that matches them, or aren't billed if none does. A subscriber who joins this plan after the removal, by subscribing or moving to it, doesn't pay this price, unless the same subscription was on this plan earlier in that billing period."
}

// clashedPriceId returns the price a 409 price_conflict names ("Price
// hc_prc_… could take the same events…"), or null for any other refusal.
export function clashedPriceId(err: { code?: string; message: string }): string | null {
  if (err.code !== 'price_conflict') return null
  return err.message.match(/\bhc_prc_[0-9a-z]+\b/)?.[0] ?? null
}

// The words for a from-now write that ties with a price waiting to be
// removed (lib/priceClash), in the dashboard's notice shape: what clashed and
// what to do in the body, why and the API call in the details. The page
// cannot remove such a price, so the call is how to remove it from now.
export function waitingRemovalClashCopy(what: 'price' | 'update', planId: string, priceId: string): { title: string; sentence: string; details: string; call: string } {
  const todo = `Choose “${EFFECTIVE_LABELS.next_period}”, or first remove that price from now through the API.`
  return {
    title: 'Clashes with a price being removed',
    sentence: what === 'price'
      ? `Price ${priceId} is still billed this period and could take the same events as this price. ${todo}`
      : `Nothing was updated: price ${priceId} is still billed this period and could take the same events as a price this update adds or changes. ${todo}`,
    details: `Price ${priceId} is waiting to be removed at each customer's next billing period, so the plan page doesn't list it. The two have the same number of labels, so neither would win. To remove it from now:`,
    call: `DELETE /v1/plans/${planId}/prices/${priceId}?effective=from_now`,
  }
}

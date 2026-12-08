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

// The hint under each choice: for one price, or for an update from a price
// list, which changes many.
export function effectiveHint(what: 'price' | 'update', e: PriceEffective): string {
  if (e === 'next_period') return "This period keeps today's prices."
  return what === 'price'
    ? "Usage from the moment you save pays the new price. Usage before it keeps the old one, and this period's invoice shows a line for each."
    : "Usage from the moment you update pays the new prices. Each changed price gets a line for before and after the update on this period's invoices."
}

// Said under "From now" when the price added is the plan's first on its
// meter: the plan did not bill that usage before.
export function newMeterFromNowSentence(meterName: string): string {
  return `This plan bills ${meterName} usage from now. Usage before now isn't billed.`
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
    ? 'This plan has had subscribers, so choose below when the change counts.'
    : planPricesNotice(false)
}

// The toast after a price write, from the server's own answer.
export function priceWriteToast(w: { effective: 'now' | PriceEffective; removed?: boolean }): string {
  if (w.effective === 'from_now') return w.removed ? 'Price removed. It stops counting from now.' : 'Price saved. It counts from now.'
  const what = w.removed ? 'Price removed' : 'Price saved'
  const when = w.effective === 'now' ? '' : ", from each subscriber's next billing period"
  return `${what}${when}.`
}

// The confirm for removing a price. The events it took go to the plan's next
// most specific price for them.
export function priceRemoveSentence(used: boolean, e: PriceEffective = 'next_period'): string {
  if (!used) return "It is removed at once. Its events go to another price of the plan that matches them, or aren't billed if none does."
  return e === 'from_now'
    ? "From now, its events go to another price of the plan that matches them, or aren't billed if none does. Events before now keep this price."
    : "From each subscriber's next billing period, its events go to another price of the plan that matches them, or aren't billed if none does. A subscriber who joins this plan after the removal, by subscribing or moving to it, doesn't pay this price, unless the same subscription was on this plan earlier in that billing period."
}

// A change from now that the server refused with 409 price_conflict because
// of a price waiting to be removed at the next period: the running periods
// still bill it, and the plan page does not list it (ADR-130 §4). The
// server's message names the price. A price the page lists is an ordinary
// clash, which the server's own message explains, so this returns null for
// it, and for any other refusal.
export function waitingRemovalClash(err: { code?: string; message: string }, listedIds: readonly string[]): { priceId: string } | null {
  if (err.code !== 'price_conflict') return null
  const priceId = err.message.match(/\bhc_prc_[0-9a-z]+\b/)?.[0]
  if (!priceId || listedIds.includes(priceId)) return null
  return { priceId }
}

// The words for a waiting-removal clash, in the dashboard's notice shape:
// what clashed and what to do in the sentence, the why and the API call in
// the details. The page cannot remove such a price, so the call is the way
// to remove it from now; choosing the next period needs no call.
export function waitingRemovalClashCopy(what: 'price' | 'update', planId: string, priceId: string): { title: string; sentence: string; details: string; call: string } {
  const next = `“${EFFECTIVE_LABELS.next_period}”`
  return {
    title: 'Clashes with a price being removed',
    sentence: what === 'price'
      ? `From now, this price and price ${priceId} could both take the same events, and that price is still billed this period. Choose ${next}, or remove that price from now first.`
      : `Nothing was updated: from now, a price this update adds and price ${priceId} could both take the same events, and that price is still billed this period. Choose ${next}, or remove that price from now first.`,
    details: `Price ${priceId} is waiting to be removed at each customer's next billing period, so the plan page doesn't list it. The two have the same number of labels, so neither would win. To remove it from now, use the API:`,
    call: `DELETE /v1/plans/${planId}/prices/${priceId}?effective=from_now`,
  }
}

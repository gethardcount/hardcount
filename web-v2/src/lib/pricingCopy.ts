// Words for the plan, meter and price pages that depend on state. Plain
// functions so the unit tests can check each version.

// When a change to a plan's usage prices applies (ADR-130 §5), said before
// the operator saves.
export function planPricesNotice(used: boolean): string {
  return used
    ? "Price changes apply from each subscriber's next billing period. A subscriber who joins this plan after a change, by subscribing or moving to it, pays the new prices from then, unless the same subscription was on this plan earlier in that billing period."
    : 'No one has subscribed to this plan yet, so price changes apply at once.'
}

// The toast after a price write, from the server's own answer.
export function priceWriteToast(w: { effective: 'now' | 'next_period'; removed?: boolean }): string {
  const what = w.removed ? 'Price removed' : 'Price saved'
  const when = w.effective === 'now' ? '' : ", from each subscriber's next billing period"
  return `${what}${when}.`
}

// The confirm for removing a price. The events it took go to the plan's next
// most specific price for them.
export function priceRemoveSentence(used: boolean): string {
  return used
    ? "From each subscriber's next billing period, its events go to another price of the plan that matches them, or aren't billed if none does. A subscriber who joins this plan after the removal, by subscribing or moving to it, doesn't pay this price, unless the same subscription was on this plan earlier in that billing period."
    : "It is removed at once. Its events go to another price of the plan that matches them, or aren't billed if none does."
}

// Words for the plan page's Update prices dialog. Plain functions so the
// unit tests can check each one. The wire's kinds never reach the screen:
// each has its words here.

import type { UpdatePricesPreview } from './gen/schemas/updatePricesPreview'
import type { Recipe } from './gen/schemas/recipe'

// The providers' names as their companies write them. Any other provider
// shows its key with a capital letter.
const PROVIDER_NAMES: Record<string, string> = { anthropic: 'Anthropic', openai: 'OpenAI' }

export function providerName(key: string): string {
  return PROVIDER_NAMES[key] ?? key.charAt(0).toUpperCase() + key.slice(1)
}

// "Anthropic", "Anthropic and OpenAI", "A, B and C".
export function providerNames(keys: string[]): string {
  const names = keys.map(providerName)
  return names.length <= 1 ? (names[0] ?? '') : `${names.slice(0, -1).join(', ')} and ${names[names.length - 1]}`
}

// The list's name, found by its key or by a key it replaced; the key when
// this release has neither.
export function listName(key: string, recipes: Recipe[] | undefined): string {
  return recipes?.find(r => r.key === key || r.replaces?.includes(key))?.name ?? key
}

// Why the update leaves a price or a cost as it is, for each kind it can
// give, in the order the dialog lists them.
export const LEFT_ALONE_REASONS: Record<string, string> = {
  edited: 'Edited by you',
  set_by_hand: 'Set by you',
  removed: 'Removed by you',
  gone_from_list: 'No longer in the list',
  provider_not_taken: 'Provider not taken',
  ties: 'Would clash with another price',
}

function count(n: number, one: string): string {
  return `${n} ${one}${n === 1 ? '' : 's'}`
}

// The one sentence for the lines already at the list's rate that the update
// records as the list's, or '' when there are none.
export function followsListSentence(prices: number, costs: number): string {
  if (prices === 0 && costs === 0) return ''
  const what = [prices && count(prices, 'price'), costs && count(costs, 'cost')].filter(Boolean).join(' and ')
  return `${what} already ${prices + costs === 1 ? 'matches' : 'match'} the list and will follow it again.`
}

// When the price changes count: as for a price edited by hand.
export function effectiveSentence(effective: UpdatePricesPreview['effective']): string {
  return effective === 'now'
    ? 'The new prices count at once: no customer has used this plan.'
    : "The new prices count from each customer's next billing period."
}

// What the update records when it changes no price or cost, or '' when it
// changes some or nothing differs.
export function recordOnlySentence(p: UpdatePricesPreview): string {
  const lines = p.prices.changes.length + p.costs.changes.length + p.prices.follows_list.length + p.costs.follows_list.length
  if (p.up_to_date || lines > 0) return ''
  return `No price or cost changes. The plan will record version ${p.to.version} of the list, at a ${p.markup_percent}% markup, for ${providerNames(p.providers)}.`
}

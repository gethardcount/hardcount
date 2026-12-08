// Words for the plan page's Update prices dialog. Plain functions so the
// unit tests can check each one. The wire's kinds never reach the screen:
// each has its words here.

import type { PlanPriceList } from './gen/schemas/planPriceList'
import type { Recipe } from './gen/schemas/recipe'
import type { UpdatePricesPreview } from './gen/schemas/updatePricesPreview'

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

// The list in this release that updates a plan made from the list `key`:
// that list, or the one that replaced it.
export function listFor(key: string, recipes: Recipe[] | undefined): Recipe | undefined {
  return recipes?.find(r => r.key === key || r.replaces?.includes(key))
}

// The plan page's sentence for a plan a list made. A plan made from a list
// that a later one replaced names the old list by its key, with its own
// version, and then the list that replaced it.
export function madeFromSentence(list: PlanPriceList, recipe: Recipe | undefined): string {
  const how = `version ${list.version}, at a ${list.markup_percent}% markup, for ${providerNames(list.providers)}.`
  if (!recipe) return `Made from the price list “${list.key}”, ${how}`
  if (recipe.key === list.key) return `Made from the price list “${recipe.name}”, ${how}`
  return `Made from the price list “${list.key}”, ${how} “${recipe.name}” replaced that list.`
}

// Why the update leaves a price or a cost as it is: one heading per kind
// of line it leaves alone, in the order the dialog shows them.
export const LEFT_ALONE_REASONS: Record<string, string> = {
  edited: 'Edited by you',
  set_by_hand: 'Set by you',
  removed: 'Removed by you',
  gone_from_list: 'No longer in the list',
  provider_not_taken: 'Provider not taken',
  ties: 'Would clash with another price',
}

export function count(n: number, one: string): string {
  return `${n} ${one}${n === 1 ? '' : 's'}`
}

// The one sentence for the prices and costs already at the list's rate but
// not yet recorded as written by it, or '' when there are none.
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

// What the plan follows after the update, when that differs from what it
// follows now; '' when it does not. With no line to write it says so first.
export function recordSentence(p: UpdatePricesPreview): string {
  const same = p.from.key === p.to.key && p.from.version === p.to.version &&
    p.markup_percent_from === p.markup_percent && p.providers_from.join() === p.providers.join()
  if (p.up_to_date || same) return ''
  const lines = p.prices.changes.length + p.costs.changes.length + p.prices.follows_list.length + p.costs.follows_list.length
  const then = `The plan will then follow version ${p.to.version} of the list, at a ${p.markup_percent}% markup, for ${providerNames(p.providers)}.`
  return lines === 0 ? `No price or cost changes. ${then}` : then
}

// Words for the plan page's Update prices dialog. Plain functions so the
// unit tests can check each one. The wire's kinds never reach the screen:
// each has its words here.

import type { PlanPriceList } from './gen/schemas/planPriceList'
import type { PriceList } from './gen/schemas/priceList'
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

// The plan page's sentence for a plan a list made. list is absent until the
// lists have loaded, and then the sentence has the key.
export function madeFromSentence(from: PlanPriceList, list: PriceList | undefined): string {
  return `Made from the price list “${list?.name ?? from.key}”, version ${from.version}, at a ${from.markup_percent}% markup, for ${providerNames(from.providers)}.`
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

// Said when an update counts at once: on a used plan the dialog asks when
// it counts instead (EffectiveChoice).
export const AT_ONCE_SENTENCE = 'The new prices count at once: no customer has used this plan.'

// The sentence under the preview's lines. It says that no price or cost
// changes when there is no line to write: the update may still record a price
// typed at the list's rate as the list's. It then names the version, markup
// and providers the plan will follow, when they change. It is empty when the
// plan is up to date, or when only lines change.
export function recordSentence(p: UpdatePricesPreview): string {
  if (p.up_to_date) return ''
  const same = p.from.key === p.to.key && p.from.version === p.to.version &&
    p.markup_percent_from === p.markup_percent && p.providers_from.join() === p.providers.join()
  return [
    p.prices.changes.length + p.costs.changes.length === 0 && 'No price or cost changes.',
    !same && `The plan will then follow version ${p.to.version} of the list, at a ${p.markup_percent}% markup, for ${providerNames(p.providers)}.`,
  ].filter(Boolean).join(' ')
}

// Words for the Update prices dialog. Never show the server's own names for the
// kinds of changes.

import type { PlanPriceList } from './gen/schemas/planPriceList'
import type { PriceList } from './gen/schemas/priceList'
import type { UpdatePricesPreview } from './gen/schemas/updatePricesPreview'

// The names as the companies write them. Any other provider gets a capital
// letter.
const PROVIDER_NAMES: Record<string, string> = { anthropic: 'Anthropic', openai: 'OpenAI' }

export function providerName(key: string): string {
  return PROVIDER_NAMES[key] ?? key.charAt(0).toUpperCase() + key.slice(1)
}

// providerNames joins names: "Anthropic", "Anthropic and OpenAI", "A, B and C".
export function providerNames(keys: string[]): string {
  const names = keys.map(providerName)
  return names.length <= 1 ? (names[0] ?? '') : `${names.slice(0, -1).join(', ')} and ${names[names.length - 1]}`
}

// madeFromSentence says from which price list the plan was made. Until the
// lists have loaded, it has the list's key and not its name.
export function madeFromSentence(from: PlanPriceList, list: PriceList | undefined): string {
  return `Made from the price list “${list?.name ?? from.key}”, version ${from.version}, at a ${from.markup_percent}% markup, for ${providerNames(from.providers)}.`
}

// Why an update leaves a price or cost as it is: a heading for each reason, in
// the order of the dialog.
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

// For a plan that no customer has used. For any other, the dialog asks when the
// prices count (EffectiveChoice).
export const AT_ONCE_SENTENCE = 'The new prices count at once: no customer has used this plan.'

// recordSentence is the sentence below the changes. If no price or cost
// changes, it says so. The update may still save something: if an operator typed
// a price that is the same as the list's, it is now saved as coming from the
// list. The sentence then names the version, the markup and the providers that
// the plan will follow, if they change. It is empty if the plan is up to date,
// or if only prices or costs change.
export function recordSentence(p: UpdatePricesPreview): string {
  if (p.up_to_date) return ''
  const same = p.from.key === p.to.key && p.from.version === p.to.version &&
    p.markup_percent_from === p.markup_percent && p.providers_from.join() === p.providers.join()
  return [
    p.prices.changes.length + p.costs.changes.length === 0 && 'No price or cost changes.',
    !same && `The plan will then follow version ${p.to.version} of the list, at a ${p.markup_percent}% markup, for ${providerNames(p.providers)}.`,
  ].filter(Boolean).join(' ')
}

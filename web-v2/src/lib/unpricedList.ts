// Home's list of usage no price bills (GET /v1/usage/unpriced): the words
// on each line, and the link its "Add price" opens. The link opens the plan
// page's Add price dialog filled in with the line's meter and labels.
//
// This module imports only types so the unit tests can load it
// (tests/unpricedList.test.ts).

import type { UnpricedUsageLine } from './gen/schemas/unpricedUsageLine'
import type { LabelRow } from './dimensionLabels'

export const UNPRICED_CARD_TITLE = 'Usage no price bills'
export const UNPRICED_CARD_LINE = 'The last 30 days. Customers sent this usage, and no price of their plan bills it. It stays unbilled until a price takes it, and the usage before that stays free.'

// reasonText says why no price takes a line's usage.
export function reasonText(reason: UnpricedUsageLine['reason']): string {
  return reason === 'not_on_plan' ? 'The plan has no price for this meter' : 'No price of the plan takes these labels'
}

// costText is what the line's usage cost at the providers, and how many of
// its events carried no cost. usd formats US cents: provider costs are in
// US cents, whatever the plan's currency.
export function costText(line: Pick<UnpricedUsageLine, 'provider_cost_cents' | 'events' | 'events_without_cost'>, usd: (cents: string) => string): string {
  if (line.events_without_cost === line.events) return 'No provider cost recorded'
  const cost = `${usd(line.provider_cost_cents)} at your providers`
  if (line.events_without_cost === 0) return cost
  return `${cost}; ${line.events_without_cost.toLocaleString('en-US')} of ${line.events.toLocaleString('en-US')} events carried no cost`
}

const ADD_PRICE = 'add_price'
const LABELS = 'labels'

// addPriceLink opens the line's plan with its Add price dialog filled in.
export function addPriceLink(line: Pick<UnpricedUsageLine, 'plan_id' | 'meter_id' | 'labels'>): string {
  const q = new URLSearchParams({ [ADD_PRICE]: line.meter_id, [LABELS]: JSON.stringify(line.labels ?? {}) })
  return `/plans/${encodeURIComponent(line.plan_id)}?${q}`
}

export interface AddPriceFrom {
  meterId: string
  labels: LabelRow[]
}

// readAddPrice reads addPriceLink's query, or null when there is none. A
// label whose value the events sent as a number or true/false is filled in
// as text: a price's labels are text.
export function readAddPrice(q: URLSearchParams): AddPriceFrom | null {
  const meterId = q.get(ADD_PRICE)
  if (!meterId) return null
  let labels: LabelRow[] = []
  try {
    const raw = JSON.parse(q.get(LABELS) ?? '{}')
    if (raw && typeof raw === 'object' && !Array.isArray(raw)) {
      labels = Object.entries(raw).map(([key, value]) => ({ key, value: String(value) }))
    }
  } catch {
    // A link edited by hand: open the dialog with the meter only.
  }
  return { meterId, labels }
}

// withoutAddPrice is q without addPriceLink's keys, for when the dialog
// closes.
export function withoutAddPrice(q: URLSearchParams): URLSearchParams {
  const out = new URLSearchParams(q)
  out.delete(ADD_PRICE)
  out.delete(LABELS)
  return out
}

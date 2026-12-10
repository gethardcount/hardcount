// Home's list of usage no price bills (GET /v1/usage/unpriced): the words
// on each line, and the link its "Add price" opens. The link opens the plan
// page's Add price dialog filled in with the line's meter and labels.
//
// This module imports only types so the unit tests can load it
// (tests/unpricedList.test.ts).

import type { UnpricedUsageLine } from './gen/schemas/unpricedUsageLine'
import type { LabelRow } from './dimensionLabels'

export const UNPRICED_CARD_TITLE = 'Usage no price bills'
export const UNPRICED_CARD_LINE = 'The last 30 days. Customers sent this usage, and no price of their plan bills it. A line leaves once a price takes its usage, from now or from the next period; the usage before that stays unbilled.'

// reasonText says why no price takes a line's usage.
export function reasonText(reason: UnpricedUsageLine['reason']): string {
  return reason === 'not_on_plan' ? 'The plan has no price for this meter' : 'The plan prices this meter, but no price of it takes these events'
}

type Labels = UnpricedUsageLine['labels']

// shownLabels is the line's labels as text, for the label chips.
export function shownLabels(labels: Labels): Record<string, string> {
  return Object.fromEntries(Object.entries(labels ?? {}).map(([k, v]) => [k, typeof v === 'string' ? v : JSON.stringify(v)]))
}

function kindOf(v: unknown): string {
  if (v === null) return 'null'
  if (typeof v === 'number') return 'a number'
  if (typeof v === 'boolean') return 'true/false'
  return 'a list or object'
}

// notTextNote names the labels the events sent as something other than
// text, or is null when there are none. A price's labels are text, so a
// price naming such a label never takes these events (usage.takes), and
// Add price leaves it out.
export function notTextNote(labels: Labels): string | null {
  const bad = Object.entries(labels ?? {}).filter(([, v]) => typeof v !== 'string')
  if (bad.length === 0) return null
  const it = bad.length === 1 ? 'it' : 'them'
  const list = bad.map(([k, v]) => `${k} (${kindOf(v)})`).join(', ')
  return `Not sent as text: ${list}. A price's labels are text, so no price naming ${it} takes these events. Send ${it} as text; Add price leaves ${it} out.`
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

// addPriceLink opens the line's plan with its Add price dialog filled in,
// with the labels sent as text (notTextNote).
export function addPriceLink(line: Pick<UnpricedUsageLine, 'plan_id' | 'meter_id' | 'labels'>): string {
  const text = Object.fromEntries(Object.entries(line.labels ?? {}).filter(([, v]) => typeof v === 'string'))
  const q = new URLSearchParams({ [ADD_PRICE]: line.meter_id, [LABELS]: JSON.stringify(text) })
  return `/plans/${encodeURIComponent(line.plan_id)}?${q}`
}

export interface AddPriceFrom {
  meterId: string
  labels: LabelRow[]
}

// readAddPrice reads addPriceLink's query, or null when there is none.
// A value that is not text, from a link edited by hand, is left out.
export function readAddPrice(q: URLSearchParams): AddPriceFrom | null {
  const meterId = q.get(ADD_PRICE)
  if (!meterId) return null
  let labels: LabelRow[] = []
  try {
    const raw = JSON.parse(q.get(LABELS) ?? '{}')
    if (raw && typeof raw === 'object' && !Array.isArray(raw)) {
      labels = Object.entries(raw).filter(([, v]) => typeof v === 'string').map(([key, value]) => ({ key, value: value as string }))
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

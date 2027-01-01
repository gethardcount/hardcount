// The list on Home of usage that no price bills (GET /v1/usage/unpriced): its
// words, and the link of "Add price". The link opens the plan with the dialog
// filled in.
//
// It imports only types, so that it can be tested alone
// (tests/unpricedList.test.ts).

import type { UnpricedUsageLine } from './gen/schemas/unpricedUsageLine'
import type { LabelRow } from './dimensionLabels'

export const UNPRICED_CARD_TITLE = 'Usage no price bills'
export const UNPRICED_CARD_LINE = 'The last 30 days. Customers sent this usage, and no price of their plan bills it. A line leaves once a price takes its usage, from now or from the next period; the usage before that stays unbilled.'

// reasonText says why no price bills the usage.
export function reasonText(reason: UnpricedUsageLine['reason']): string {
  return reason === 'not_on_plan' ? 'The plan has no price for this meter' : 'The plan prices this meter, but no price of it takes these events'
}

type Labels = UnpricedUsageLine['labels']

// shownLabels returns the labels as text.
export function shownLabels(labels: Labels): Record<string, string> {
  return Object.fromEntries(Object.entries(labels ?? {}).map(([k, v]) => [k, typeof v === 'string' ? v : JSON.stringify(v)]))
}

function kindOf(v: unknown): string {
  if (v === null) return 'null'
  if (typeof v === 'number') return 'a number'
  if (typeof v === 'boolean') return 'true/false'
  return 'a list or object'
}

// notTextNote names the labels whose value is not text, or returns null. A
// price has only text in its labels, so it can never match such an event
// (usage.takes). Add price leaves these labels out.
export function notTextNote(labels: Labels): string | null {
  const bad = Object.entries(labels ?? {}).filter(([, v]) => typeof v !== 'string')
  if (bad.length === 0) return null
  const it = bad.length === 1 ? 'it' : 'them'
  const list = bad.map(([k, v]) => `${k} (${kindOf(v)})`).join(', ')
  return `Not sent as text: ${list}. A price's labels are text, so no price naming ${it} takes these events. Send ${it} as text; Add price leaves ${it} out.`
}

// costText says what the usage cost at the providers, and how many events had
// no cost. The costs are always in US cents, whatever the plan's currency is.
// usd formats them.
export function costText(line: Pick<UnpricedUsageLine, 'provider_cost_cents' | 'events' | 'events_without_cost'>, usd: (cents: string) => string): string {
  if (line.events_without_cost === line.events) return 'No provider cost recorded'
  const cost = `${usd(line.provider_cost_cents)} at your providers`
  if (line.events_without_cost === 0) return cost
  return `${cost}; ${line.events_without_cost.toLocaleString('en-US')} of ${line.events.toLocaleString('en-US')} events carried no cost`
}

const ADD_PRICE = 'add_price'
const LABELS = 'labels'

// addPriceLink opens the plan with the Add price dialog, filled in with the
// meter and the labels that are text.
export function addPriceLink(line: Pick<UnpricedUsageLine, 'plan_id' | 'meter_id' | 'labels'>): string {
  const text = Object.fromEntries(Object.entries(line.labels ?? {}).filter(([, v]) => typeof v === 'string'))
  const q = new URLSearchParams({ [ADD_PRICE]: line.meter_id, [LABELS]: JSON.stringify(text) })
  return `/plans/${encodeURIComponent(line.plan_id)}?${q}`
}

export interface AddPriceFrom {
  meterId: string
  labels: LabelRow[]
}

// readAddPrice reads that link, or returns null if there is none. It leaves out
// a value that is not text, in case someone has changed the link.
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
    // The labels cannot be read. Open the dialog with the meter only.
  }
  return { meterId, labels }
}

// withoutAddPrice takes this link out of the address, for when the dialog
// closes.
export function withoutAddPrice(q: URLSearchParams): URLSearchParams {
  const out = new URLSearchParams(q)
  out.delete(ADD_PRICE)
  out.delete(LABELS)
  return out
}

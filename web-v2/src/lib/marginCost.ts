// What the Margin card says about the costs. Without any costs the margin would
// be 100%, which is not true. So the server sends no margin then, and
// costed_events and cost_rates_configured say why.

export type MarginCostState =
  | 'measured'   // at least one event in the window carries a provider cost
  | 'no-rates'   // the workspace has no provider cost rate at all
  | 'no-match'   // rates exist, but none matched this usage
  | 'no-usage'   // nothing in the window to cost

export function marginCostState(rep: {
  revenue_cents: number
  // With two or more, revenue_cents is 0 although there is usage.
  revenue_currencies: string[]
  costed_events?: number
  cost_rates_configured?: boolean
  unresolved_events: number
}): MarginCostState {
  if ((rep.costed_events ?? 0) > 0) return 'measured'
  if (rep.cost_rates_configured === false) return 'no-rates'
  if (rep.revenue_cents === 0 && rep.revenue_currencies.length === 0 && rep.unresolved_events === 0) return 'no-usage'
  return 'no-match'
}

// marginCostNote is the sentence under the figures, or null if the costs are
// known.
export function marginCostNote(state: MarginCostState): string | null {
  switch (state) {
    case 'measured': return null
    case 'no-rates': return 'No provider costs configured, so there is no margin to show.'
    case 'no-match': return 'No provider rate matched this usage, so its cost and margin are unknown.'
    case 'no-usage': return null
  }
}

// formatMarginBps shows a margin from the server as a percent with one decimal,
// or "—" if there is none. The card never works one out itself, so the rows and
// the total always use the same formula.
export function formatMarginBps(bps: number | null | undefined): string {
  return bps == null ? '—' : `${(bps / 100).toFixed(1)}%`
}

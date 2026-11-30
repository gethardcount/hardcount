// The customer page's credit figure: what is left after this period's usage,
// from the live read (GET /v1/credits/balance/{customer_id}/live, the read a
// gateway gates on), with the balance and the usage not invoiced yet beside
// it. The settled balance moves only when an invoice draws the credit, so on
// its own it reads full while usage runs it down. One figure per currency,
// never added together.
import { formatCents } from './money.ts'
import type { CreditLiveBalance } from './gen/schemas/creditLiveBalance.ts'

export const LIVE_UNREAD = "Couldn't read this period's usage, so this is the balance before it."

export interface CreditFigure {
  label: 'Credit left' | 'Credit balance'
  figures: { currency: string; cents: number; line: string | null }[]
  note: string | null
}

// creditFigure: from the live read when it answered. When it failed, the
// settled balance, called a balance, with LIVE_UNREAD. Null while the read it
// needs is still loading, or when the settled balance failed too: the page
// then shows its own load state.
export function creditFigure({ live, settled, liveFailed }: {
  live: CreditLiveBalance | undefined
  settled: { data: { currency: string; balance_cents: number }[] } | undefined
  liveFailed: boolean
}): CreditFigure | null {
  const byCurrency = <T extends { currency: string }>(rows: T[]) => [...rows].sort((a, b) => a.currency.localeCompare(b.currency))
  if (live) {
    return {
      label: 'Credit left',
      figures: byCurrency(live.balances).map(b => ({
        currency: b.currency,
        cents: b.estimated_remaining_cents,
        line: `Balance ${formatCents(b.balance_cents, b.currency)} · Usage not invoiced ${formatCents(b.unbilled_usage_cents, b.currency)}`,
      })),
      note: null,
    }
  }
  if (liveFailed && settled) {
    return {
      label: 'Credit balance',
      figures: byCurrency(settled.data).map(b => ({ currency: b.currency, cents: b.balance_cents, line: null })),
      note: LIVE_UNREAD,
    }
  }
  return null
}

// The customer page's credit figure: what is left, from the live read (GET
// /v1/credits/balance/{customer_id}/live, the figure GET /v1/gate gives), with
// the parts beside it: the balance, what invoices still have to draw, and the
// usage not invoiced yet. The settled balance moves only when an invoice draws
// the credit, so on its own it reads full while usage runs it down. One
// figure per currency, never added together.
import { formatCents } from './money.ts'
import type { CreditLiveBalance } from './gen/schemas/creditLiveBalance.ts'

export const LIVE_UNREAD = "Couldn't read this period's usage, so this is the balance before it and before invoices waiting for credit."

export interface CreditFigure {
  label: 'Credit left' | 'Credit balance'
  // pastZero: how far past zero the customer has gone, or null.
  figures: { currency: string; cents: number; line: string | null; pastZero: string | null }[]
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
        line: [
          `Balance ${formatCents(b.balance_cents, b.currency)}`,
          // Only while an invoice waits: it is the reason the figure is below the balance less the usage.
          ...(b.waiting_for_credit_cents > 0 ? [`Waiting for credit ${formatCents(b.waiting_for_credit_cents, b.currency)}`] : []),
          `Usage not invoiced ${formatCents(b.unbilled_usage_cents, b.currency)}`,
        ].join(' · '),
        pastZero: b.past_zero_cents > 0
          ? `${formatCents(b.past_zero_cents, b.currency)} past zero. Their next credit purchase pays it first.`
          : null,
      })),
      note: null,
    }
  }
  if (liveFailed && settled) {
    return {
      label: 'Credit balance',
      figures: byCurrency(settled.data).map(b => ({ currency: b.currency, cents: b.balance_cents, line: null, pastZero: null })),
      note: LIVE_UNREAD,
    }
  }
  return null
}

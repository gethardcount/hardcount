// What is left of a customer's credit now (GET
// /v1/credits/balance/{customer_id}/live), as GET /v1/gate counts it. Beside it
// are its parts: the balance, the invoices that wait for credit, and the usage
// that is not invoiced yet. The balance alone changes only with an invoice, so
// it would look full while usage is using it up. Each currency has its own
// figure.
import { formatCents } from './money.ts'
import type { CreditLiveBalance } from './gen/schemas/creditLiveBalance.ts'

export const LIVE_UNREAD = "Couldn't read this period's usage, so this is the balance before it and before invoices waiting for credit."

export interface CreditFigure {
  label: 'Credit left' | 'Credit balance'
  // How far the customer is below zero, or null.
  figures: { currency: string; cents: number; line: string | null; pastZero: string | null }[]
  note: string | null
}

// creditFigure returns the figure to show. If what is left now cannot be
// loaded, it shows the balance and says so (LIVE_UNREAD). It returns null while
// it loads, and if the balance cannot be loaded either.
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
          // Only if an invoice waits, because it explains why less is left than
          // the balance without the usage.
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

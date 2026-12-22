// Home's "needs attention" lines. Each line's count is the total of the list
// it links to, read with the same filter, so the two never disagree (C-04).
//
// Dependency-free so the unit tests can load it.

import { outstandingText, type CurrencyAmount } from './money.ts'

export type AttentionSeverity = 'info' | 'warning' | 'danger'

export interface AttentionLine {
  severity: AttentionSeverity
  text: string
  to: string
}

// The lists each line counts and opens. A count is the list's `total` for
// this query with limit=1.
export const ATTENTION_LISTS = {
  // A row of the Credit list is one customer's balance in one currency, so
  // these two lines count balances, not customers.
  outOfCredit: { query: 'balance=out', to: '/credits?balance=out' },
  lowOnCredit: { query: 'balance=low', to: '/credits?balance=low' },
  // Paid top-ups: the bank holds a chargeback on the payment, or a refund was
  // made in Stripe with no credit note yet. Either way, no credit note has
  // taken back credit for that money.
  disputedTopups: { query: 'attention=dispute_open', to: '/invoices?attention=dispute_open' },
  unrecordedReturns: { query: 'attention=outside_return_unrecorded', to: '/invoices?attention=outside_return_unrecorded' },
  // Invoices the customer paid twice, or paid after they were voided, where
  // the extra payment is not refunded in Stripe yet.
  paymentsToRefund: { query: 'attention=payment_to_refund', to: '/invoices?attention=payment_to_refund' },
  failed: { query: 'status=finalized&payment_status=failed', to: '/invoices?status=finalized&payment_status=failed' },
  open: { query: 'status=finalized', to: '/invoices?status=finalized' },
  // Active customers with no plan: their usage is recorded but not billed.
  noPlan: { query: 'plan=none&status=active', to: '/customers?plan=none&status=active' },
  // Customers whose plan's billing is failing: an ended period is not
  // invoiced until it is retried or what failed is fixed.
  billingFailing: { query: 'billing=failing', to: '/customers?billing=failing' },
} as const

export interface AttentionCounts {
  // undefined while loading or after a failed read: no line rather than 0.
  // lowOnCredit is 0 while the account has no low-balance setting.
  outOfCredit?: number
  lowOnCredit?: number
  disputedTopups?: number
  unrecordedReturns?: number
  paymentsToRefund?: number
  failed?: number
  open?: number
  noPlan?: number
  billingFailing?: number
  // Refunds share their predicate with the credit-notes filter on the server
  // (domain.CreditNoteRefundNeedsAttentionSQL), so the overview's count is
  // the list's.
  refunds?: number
  // The overview's amount owed on the open invoices, per currency.
  outstanding?: readonly CurrencyAmount[]
}

const plural = (n: number, one: string, many: string) => `${n} ${n === 1 ? one : many}`

// Critical lines come first, then warnings, then information.
const SEVERITY_ORDER: Record<AttentionSeverity, number> = { danger: 0, warning: 1, info: 2 }

export function homeAttentionLines(c: AttentionCounts): AttentionLine[] {
  const lines: AttentionLine[] = []
  if (c.outOfCredit) {
    lines.push({
      severity: 'warning',
      text: `${plural(c.outOfCredit, 'credit balance has', 'credit balances have')} run out`,
      to: ATTENTION_LISTS.outOfCredit.to,
    })
  }
  if (c.lowOnCredit) {
    lines.push({
      severity: 'info',
      text: `${plural(c.lowOnCredit, 'credit balance is', 'credit balances are')} low`,
      to: ATTENTION_LISTS.lowOnCredit.to,
    })
  }
  if (c.disputedTopups) {
    lines.push({
      severity: 'danger',
      text: `${plural(c.disputedTopups, 'top-up payment is', 'top-up payments are')} disputed`,
      to: ATTENTION_LISTS.disputedTopups.to,
    })
  }
  if (c.unrecordedReturns) {
    lines.push({
      severity: 'danger',
      text: `${plural(c.unrecordedReturns, 'top-up has', 'top-ups have')} a refund made in Stripe not recorded yet`,
      to: ATTENTION_LISTS.unrecordedReturns.to,
    })
  }
  if (c.paymentsToRefund) {
    lines.push({
      severity: 'danger',
      text: `${plural(c.paymentsToRefund, 'invoice has', 'invoices have')} a payment to refund in Stripe`,
      to: ATTENTION_LISTS.paymentsToRefund.to,
    })
  }
  if (c.failed) {
    lines.push({
      severity: 'danger',
      text: `${plural(c.failed, 'open invoice', 'open invoices')} with a failed payment`,
      to: ATTENTION_LISTS.failed.to,
    })
  }
  if (c.billingFailing) {
    lines.push({
      severity: 'danger',
      text: `Billing is failing for ${plural(c.billingFailing, 'customer', 'customers')}`,
      to: ATTENTION_LISTS.billingFailing.to,
    })
  }
  if (c.noPlan) {
    lines.push({
      severity: 'warning',
      text: `${plural(c.noPlan, 'customer has', 'customers have')} no plan, so their usage is not billed`,
      to: ATTENTION_LISTS.noPlan.to,
    })
  }
  if (c.refunds) {
    lines.push({
      severity: 'danger',
      text: `${c.refunds} ${c.refunds === 1 ? 'refund needs' : 'refunds need'} attention`,
      to: '/credit-notes?refund_status=needs_attention',
    })
  }
  if (c.open) {
    lines.push({
      severity: 'info',
      text: outstandingText(c.open, c.outstanding ?? []),
      to: ATTENTION_LISTS.open.to,
    })
  }
  // A stable sort keeps each group in the order above.
  return lines.sort((a, b) => SEVERITY_ORDER[a.severity] - SEVERITY_ORDER[b.severity])
}

// The lines on Home about what needs someone to act. Each number is the total
// of the list that the line opens, with the same filter, so the two are always
// equal.
//
// It imports nothing from React, so that it can be tested alone.

import { outstandingText, type CurrencyAmount } from './money.ts'

export type AttentionSeverity = 'info' | 'warning' | 'danger'

export interface AttentionLine {
  severity: AttentionSeverity
  text: string
  to: string
}

// The filter for each number, and the address of its list.
export const ATTENTION_LISTS = {
  // A row of the Credit list is a balance in one currency, so these two count
  // balances and not customers.
  outOfCredit: { query: 'balance=out', to: '/credits?balance=out' },
  lowOnCredit: { query: 'balance=low', to: '/credits?balance=low' },
  // Top-ups with a dispute about the payment, and top-ups that were refunded in
  // Stripe without a credit note here. In both cases the credit has not been
  // taken back.
  disputedTopups: { query: 'attention=dispute_open', to: '/invoices?attention=dispute_open' },
  unrecordedReturns: { query: 'attention=outside_return_unrecorded', to: '/invoices?attention=outside_return_unrecorded' },
  // Invoices that the customer paid twice, or paid after they were voided. That
  // payment is not refunded yet.
  paymentsToRefund: { query: 'attention=payment_to_refund', to: '/invoices?attention=payment_to_refund' },
  failed: { query: 'status=finalized&payment_status=failed', to: '/invoices?status=finalized&payment_status=failed' },
  open: { query: 'status=finalized', to: '/invoices?status=finalized' },
  // Active customers without a plan. Their usage is recorded but not billed.
  noPlan: { query: 'plan=none&status=active', to: '/customers?plan=none&status=active' },
  // Customers without an invoice for a period that has ended, because something
  // failed. It is tried again until it works.
  billingFailing: { query: 'billing=failing', to: '/customers?billing=failing' },
} as const

export interface AttentionCounts {
  // Undefined while it loads or if it could not be loaded. Then show no line,
  // and not 0. lowOnCredit is 0 if the account has not set a limit.
  outOfCredit?: number
  lowOnCredit?: number
  disputedTopups?: number
  unrecordedReturns?: number
  paymentsToRefund?: number
  failed?: number
  open?: number
  noPlan?: number
  billingFailing?: number
  // The server counts with the same rule as the list of credit notes
  // (domain.CreditNoteRefundNeedsAttentionSQL).
  refunds?: number
  // What is due on open invoices, for each currency.
  outstanding?: readonly CurrencyAmount[]
}

const plural = (n: number, one: string, many: string) => `${n} ${n === 1 ? one : many}`

// The most urgent first.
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
  // Sorting keeps the order above within each group.
  return lines.sort((a, b) => SEVERITY_ORDER[a.severity] - SEVERITY_ORDER[b.severity])
}

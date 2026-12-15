/**
 * Which invoice states have stopped being collectible, and what to call the
 * money once they have.
 *
 * This exists because the same rule has now been missed three times, always
 * the same way — a branch tests `voided` (with or without `paid`) and forgets
 * `uncollectible`, so a written-off invoice keeps demanding payment:
 *
 *   1. #651 relabelled the figure on the hosted invoice's totals block and
 *      left its twin in the header saying "Amount due" — that page's own
 *      comment records the fix as "Same rule, both places."
 *   2. The public payment-update page never read invoice status at all: a
 *      VOIDED invoice rendered "Payment method needed · Amount due $25.00"
 *      (found on the FLOW D4 walk, 2026-07-28).
 *   3. That fix covered `paid || voided` and stopped there, so a WRITTEN-OFF
 *      invoice still showed the amber demand — while the hosted invoice page,
 *      facing the same customer from the same dunning email, already said
 *      "This invoice is closed". Two public pages, opposite answers, same
 *      invoice (found live on TC Walk Co VLX-000152, 2026-08-05).
 *
 * Three misses of one rule is the point at which a shared predicate is cheaper
 * than the next miss. The hosted invoice page and the operator pages read
 * this, and it is pinned by tests/invoiceTerminal.test.ts. (The payment-update
 * page is gone.)
 */

import { formatCents } from './money.ts'
import { paymentIsUnresolved } from './status.ts'

/**
 * Terminal = collection has ended, by any route. `uncollectible` belongs here
 * even though a write-off does NOT annul the debt (the invoice stays on the
 * books and MarkPaid remains legal from it) — what ended is SELF-SERVICE
 * collection, which is the only thing these customer-facing pages offer.
 */
export const TERMINAL_INVOICE_STATUSES = ['paid', 'voided', 'uncollectible'] as const

export function isTerminalInvoiceStatus(status: string | undefined | null): boolean {
  return !!status && (TERMINAL_INVOICE_STATUSES as readonly string[]).includes(status)
}

/**
 * The label for `amount_due_cents`, which means different things by status:
 *
 * - void / write-off: it SURVIVES — the transition ends collection, it does not
 *   rewrite the figure — so it is the invoice's amount, and calling it "Amount
 *   Due" on an invoice nobody is collecting is the lie.
 * - paid: it is ZEROED — the settle moves it into `amount_paid_cents`
 *   (MarkPaid). Labelled "Invoice amount" it read "Invoice amount $0.00" on a
 *   paid invoice (found walking FLOW I10, 2026-10-11); "Amount due $0.00" is
 *   the true statement. Pages that headline a paid invoice show
 *   `amount_paid_cents` instead.
 */
export function invoiceAmountLabel(status: string | undefined | null): string {
  if (status === 'paid') return 'Amount due'
  return isTerminalInvoiceStatus(status) ? 'Invoice amount' : 'Amount due'
}

// ── Every screen's reads of an invoice's money and payment fields ──────────
//
// `payment_status` and `amount_due_cents` mean different things by status: a
// void keeps both as they were, a settle zeroes amount_due, a write-off is no
// longer collected. Read raw, a voided invoice showed "pending" and "$29.00
// due" on Home, the command palette, the Invoices and
// Dunning lists and the customer's "Last invoice", while its own page said
// $0.00 (product sweep 2026-10-21, A7 / E1 / E2 / E3). Screens read these
// fields only through the helpers below; the lint rule in eslint.config.js
// fails a raw read anywhere outside src/lib.

export interface InvoiceMoneyInput {
  status?: string | null
  billing_reason?: string
  payment_status?: string
  tax_status?: string
  amount_due_cents: number
  amount_paid_cents?: number
  credits_applied_cents?: number
  currency: string
}

/**
 * What is still owed, as the invoice's own page states it. A void annuls the
 * debt, so nothing is owed even though amount_due survives. A write-off stays
 * on the books (ADR-110: MarkPaid remains legal), so it still owes amount_due.
 * A paid invoice's amount_due is already zero.
 */
export function invoiceDueCents(inv: InvoiceMoneyInput): number {
  return inv.status === 'voided' ? 0 : inv.amount_due_cents
}

/**
 * The invoice's amount on a row: what a list shows under "Amount", and what
 * the server's amount sort orders by (invoiceSortColumn in
 * internal/invoice/postgres.go). Paid: what the payment and the customer
 * credit applied paid together, because the settle zeroed amount_due and
 * credit never reaches amount_paid: an invoice a prepaid commit paid in full
 * read "$0.00 paid". Everything else: amount_due, which a void and a write-off
 * keep, so a void reads the amount it was voided at. Not what is owed: that
 * is invoiceDueCents, and a void owes nothing.
 */
export function invoiceAmountCents(inv: InvoiceMoneyInput): number {
  if (inv.status === 'paid') return (inv.amount_paid_cents ?? 0) + (inv.credits_applied_cents ?? 0)
  return inv.amount_due_cents
}

/**
 * The amount a row shows beside the invoice's status badge, with the word that
 * says what it is. Open: "$29.00 due". Paid: "$29.00 paid". Draft, void and
 * write-off: the invoice amount, bare; the badge beside it says which.
 */
export function invoiceRowAmount(inv: InvoiceMoneyInput): string {
  const amount = formatCents(invoiceAmountCents(inv), inv.currency)
  if (inv.status === 'paid') return `${amount} paid`
  return inv.status === 'finalized' ? `${amount} due` : amount
}

/** The public pages' amount line: amount_due under the status-aware label. */
export function invoiceAmountLine(inv: InvoiceMoneyInput): { label: string; cents: number } {
  return { label: invoiceAmountLabel(inv.status), cents: inv.amount_due_cents }
}

/** The headline figure: a paid invoice leads with what was paid. */
export function invoiceHeadline(inv: InvoiceMoneyInput): { label: string; cents: number } {
  if (inv.status === 'paid') return { label: 'Amount paid', cents: inv.amount_paid_cents ?? 0 }
  return invoiceAmountLine(inv)
}

export function invoicePaymentSucceeded(inv: InvoiceMoneyInput): boolean {
  return inv.payment_status === 'succeeded'
}

/**
 * Which unresolved payment the invoice carries: 'processing' (a charge still
 * confirming) or 'unknown' (Stripe has not confirmed the charge yet), or null.
 * Same rule as paymentIsUnresolved in lib/status.
 */
export function invoicePaymentInFlight(inv: InvoiceMoneyInput): 'processing' | 'unknown' | null {
  if (!inv.payment_status || !paymentIsUnresolved(inv.payment_status)) return null
  return inv.payment_status === 'processing' ? 'processing' : 'unknown'
}

/**
 * Whether the invoice has a card charge Stripe has not answered (unknown).
 * Void and Record payment end it once its charge hold ends (the server
 * refuses them for the hold's 5 minutes, and the page does not know the
 * hold). Not an unpaid top-up, whose every action waits for Stripe.
 */
export function hasUnclearCharge(inv: InvoiceMoneyInput): boolean {
  return invoicePaymentInFlight(inv) === 'unknown' && !(inv.status === 'draft' && inv.billing_reason === 'topup')
}

/**
 * Whether a payment may be taken for the invoice, the server's rule
 * (domain.Invoice.OpenForPayment): a finalized invoice, or an unpaid top-up
 * whose tax is ok, which its payment issues.
 */
export function openForPayment(inv: { status?: string | null; billing_reason?: string; tax_status?: string }): boolean {
  return inv.status === 'finalized' ||
    (inv.status === 'draft' && inv.billing_reason === 'topup' && inv.tax_status === 'ok')
}

/**
 * Whether the invoice is a usage invoice, paid from credit only, the server's
 * rule (domain.Invoice.PaidFromCreditOnly): a subscription's billing made it,
 * not an operator (manual, or none from before the stamp) and not a top-up.
 * For a draft, before the server's notice says so.
 */
export function paidFromCredit(inv: { billing_reason?: string | null }): boolean {
  return !!inv.billing_reason && inv.billing_reason !== 'manual' && inv.billing_reason !== 'topup'
}

/**
 * Whether credit does not cover a usage invoice yet, the server's rule
 * (domain.Invoice.AwaitingCredit): open with an amount due, which the
 * customer's next credit purchase pays first.
 */
export function awaitingCredit(inv: { status?: string | null; billing_reason?: string; tax_status?: string; amount_due_cents: number }): boolean {
  return paidFromCredit(inv) && openForPayment(inv) && inv.amount_due_cents > 0
}

/** Open, something due, and no payment succeeded or unresolved: a charge can start. */
export function invoiceCanCollect(inv: InvoiceMoneyInput): boolean {
  return openForPayment(inv) &&
    !invoicePaymentSucceeded(inv) &&
    invoicePaymentInFlight(inv) === null &&
    inv.amount_due_cents > 0
}

/**
 * Whether the invoice page offers Collect payment: an open invoice with a
 * card to charge. Never on a usage invoice, which the server marks
 * paid_from_credit: no card is charged for it, and each billing run applies
 * the customer's credit. Credit pays no other invoice, so with no card there
 * is nothing Collect could do.
 */
export function invoiceShowsCollect(inv: InvoiceMoneyInput, hasPaymentMethod: boolean, attentionReason?: string): boolean {
  return invoiceCanCollect(inv) && attentionReason !== 'paid_from_credit' && hasPaymentMethod
}

/**
 * Open with no payment succeeded or processing. An unclear charge ('unknown':
 * Stripe has not confirmed it yet) still awaits payment.
 */
export function invoiceAwaitingPayment(inv: InvoiceMoneyInput): boolean {
  return inv.status === 'finalized' &&
    !invoicePaymentSucceeded(inv) &&
    inv.payment_status !== 'processing'
}

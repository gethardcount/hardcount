/**
 * Which invoices are no longer collected, and what to call their amounts. Use
 * these everywhere, and do not check the status by hand. It is easy to forget
 * that a written-off invoice ('uncollectible') is closed too, and to ask the
 * customer to pay it. tests/invoiceTerminal.test.ts checks them.
 */

import { formatCents } from './money.ts'
import { paymentIsUnresolved } from './status.ts'

/**
 * The customer can no longer pay these on their page. A written-off invoice is
 * still owed, and the operator can record a payment for it.
 */
export const TERMINAL_INVOICE_STATUSES = ['paid', 'voided', 'uncollectible'] as const

export function isTerminalInvoiceStatus(status: string | undefined | null): boolean {
  return !!status && (TERMINAL_INVOICE_STATUSES as readonly string[]).includes(status)
}

/**
 * Returns the label for amount_due_cents. A voided or written-off invoice
 * keeps that amount, but nobody collects it, so call it "Invoice amount". On a
 * paid one it is 0, so "Amount due $0.00" is right. To show what was paid, use
 * amount_paid_cents.
 */
export function invoiceAmountLabel(status: string | undefined | null): string {
  if (status === 'paid') return 'Amount due'
  return isTerminalInvoiceStatus(status) ? 'Invoice amount' : 'Amount due'
}

// What each screen reads of an invoice's money
//
// payment_status and amount_due_cents mean different things for each status. A
// voided invoice keeps both, and would look as if it were still owed. So read
// them only through the functions below. A rule in eslint.config.js checks that
// outside src/lib.

export interface InvoiceMoneyInput {
  status?: string | null
  billing_reason?: string
  payment_status?: string
  amount_due_cents: number
  amount_paid_cents?: number
  credits_applied_cents?: number
  currency: string
}

/**
 * Returns what is still owed. Nothing is owed on a voided invoice, although it
 * keeps its amount. A written-off one is still owed (ADR-110). On a paid one
 * the amount is already 0.
 */
export function invoiceDueCents(inv: InvoiceMoneyInput): number {
  return inv.status === 'voided' ? 0 : inv.amount_due_cents
}

/**
 * Returns the amount for a list. The server sorts by the same
 * (invoiceAmountShown in internal/invoice/postgres_list.go). For a paid
 * invoice it is what was paid, by card and from credit, because its amount due
 * is 0. For any other it is the amount due, which a voided or written-off one
 * keeps. What is still owed is invoiceDueCents.
 */
export function invoiceAmountCents(inv: InvoiceMoneyInput): number {
  if (inv.status === 'paid') return (inv.amount_paid_cents ?? 0) + (inv.credits_applied_cents ?? 0)
  return inv.amount_due_cents
}

/**
 * Returns the amount beside the badge: "$29.00 due" for an open invoice,
 * "$29.00 paid" for a paid one, and only the amount for the others, where the
 * badge says enough.
 */
export function invoiceRowAmount(inv: InvoiceMoneyInput): string {
  const amount = formatCents(invoiceAmountCents(inv), inv.currency)
  if (inv.status === 'paid') return `${amount} paid`
  return inv.status === 'finalized' ? `${amount} due` : amount
}

/** Returns the amount due and its label for the customer's page. */
export function invoiceAmountLine(inv: InvoiceMoneyInput): { label: string; cents: number } {
  return { label: invoiceAmountLabel(inv.status), cents: inv.amount_due_cents }
}

/** Returns the large amount at the top: for a paid invoice, what was paid. */
export function invoiceHeadline(inv: InvoiceMoneyInput): { label: string; cents: number } {
  if (inv.status === 'paid') return { label: 'Amount paid', cents: inv.amount_paid_cents ?? 0 }
  return invoiceAmountLine(inv)
}

export function invoicePaymentSucceeded(inv: InvoiceMoneyInput): boolean {
  return inv.payment_status === 'succeeded'
}

/**
 * Says whether Stripe has not yet said if a charge worked (paymentIsUnresolved
 * in lib/status).
 */
export function invoicePaymentInFlight(inv: InvoiceMoneyInput): boolean {
  return !!inv.payment_status && paymentIsUnresolved(inv.payment_status)
}

/**
 * Says whether an operator can end such a charge, with Void or Record payment.
 * During the first 5 minutes the server still refuses, which the page does not
 * know. Never for an unpaid top-up, which has to wait for Stripe.
 */
export function hasUnclearCharge(inv: InvoiceMoneyInput): boolean {
  return invoicePaymentInFlight(inv) && !(inv.status === 'draft' && inv.billing_reason === 'topup')
}

/**
 * Says whether the invoice can be paid, like domain.Invoice.OpenForPayment: a
 * finalized invoice, or an unpaid top-up.
 */
export function openForPayment(inv: { status?: string | null; billing_reason?: string }): boolean {
  return inv.status === 'finalized' ||
    (inv.status === 'draft' && inv.billing_reason === 'topup')
}

/**
 * Says whether only credit pays the invoice, like
 * domain.Invoice.PaidFromCreditOnly: an invoice for a plan. An invoice made by
 * hand and a top-up are not. An old one without a billing_reason counts as
 * made by hand.
 */
export function paidFromCredit(inv: { billing_reason?: string | null }): boolean {
  return !!inv.billing_reason && inv.billing_reason !== 'manual' && inv.billing_reason !== 'topup'
}

/**
 * Says whether a usage invoice waits for credit, like
 * domain.Invoice.AwaitingCredit. The next credit that the customer buys pays
 * it first.
 */
export function awaitingCredit(inv: { status?: string | null; billing_reason?: string; amount_due_cents: number }): boolean {
  return paidFromCredit(inv) && openForPayment(inv) && inv.amount_due_cents > 0
}

/**
 * Says whether a charge can start: it is open, something is due, and no
 * payment worked or is being checked.
 */
export function invoiceCanCollect(inv: InvoiceMoneyInput): boolean {
  return openForPayment(inv) &&
    !invoicePaymentSucceeded(inv) &&
    !invoicePaymentInFlight(inv) &&
    inv.amount_due_cents > 0
}

/**
 * Says whether to offer Collect payment: for an open invoice with a card to
 * charge. Never for a usage invoice (paid_from_credit). Only credit pays that,
 * and every billing run uses what there is.
 */
export function invoiceShowsCollect(inv: InvoiceMoneyInput, hasPaymentMethod: boolean, attentionReason?: string): boolean {
  return invoiceCanCollect(inv) && attentionReason !== 'paid_from_credit' && hasPaymentMethod
}

/**
 * Says whether the invoice is finalized and not paid. While Stripe has not
 * said if a charge worked, it still counts.
 */
export function invoiceAwaitingPayment(inv: InvoiceMoneyInput): boolean {
  return inv.status === 'finalized' &&
    !invoicePaymentSucceeded(inv)
}

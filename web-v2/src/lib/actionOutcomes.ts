// The message after an action. It says what the server did, and not what was
// asked for. tests/actionOutcomes.test.ts checks each case.

import { isUnpaidTopup } from './invoiceDocument'

export type OutcomeTone = 'success' | 'info' | 'warning' | 'error'

export interface Outcome {
  tone: OutcomeTone
  title: string
  description?: string
}

// collectOutcome reads the invoice that "Charge now" returns. It may be paid by
// card or from credit, the charge may still be confirming, or a result may have
// come in during the call, also a failure. A declined card is an error and does
// not come here. A top-up is called a top-up, because it has no number until it
// is paid.
export function collectOutcome(inv: {
  invoice_number: string
  billing_reason?: string
  status: string
  payment_status: string
  amount_paid_cents: number
  stripe_payment_intent_id?: string | null
}): Outcome {
  const topup = inv.billing_reason === 'topup'
  const n = topup ? 'Top-up' : inv.invoice_number
  const thing = topup ? 'top-up' : 'invoice'
  if (topup && (inv.status === 'paid' || inv.payment_status === 'succeeded')) {
    // The payment issued the top-up and granted its credit in one step.
    return { tone: 'success', title: 'Top-up paid', description: "Its credit is on the customer's balance." }
  }
  if (inv.status === 'paid' || inv.payment_status === 'succeeded') {
    // Paid from credit means: nothing was paid and there is no PaymentIntent.
    // Check both. If Stripe took the money but the server could not read the
    // invoice again, it returns the old one, where amount_paid is still 0
    // (chargeInvoice in internal/payment/stripe.go).
    return inv.amount_paid_cents === 0 && !inv.stripe_payment_intent_id
      ? { tone: 'success', title: `${n} paid`, description: "Covered by the customer's credit balance. No card was charged." }
      : { tone: 'success', title: `${n} paid` }
  }
  switch (inv.payment_status) {
    case 'failed':
      return { tone: 'error', title: `${n} payment failed`, description: `The reason is shown on this ${thing}.` }
    case 'unknown':
      return { tone: 'info', title: 'Payment started', description: 'Stripe has not confirmed it yet. This page updates when it does.' }
    default:
      return { tone: 'info', title: `${n} not charged`, description: 'No payment was made. Refresh to see the latest status.' }
  }
}

// invoicePageOutcome is the message after an action on the invoice page. inv is
// the invoice from before the action. An unpaid top-up is not an invoice yet,
// so for it the words are about a top-up and its payment link.
export type InvoicePageAction = 'voided' | 'payment_recorded' | 'email_sent'

export function invoicePageOutcome(
  action: InvoicePageAction,
  inv: { status: string; billing_reason?: string | null; invoice_number?: string | null },
): Outcome {
  const topup = isUnpaidTopup(inv)
  switch (action) {
    case 'voided':
      return { tone: 'success', title: topup ? 'Top-up withdrawn' : `Invoice ${inv.invoice_number} voided` }
    case 'payment_recorded':
      return topup
        ? { tone: 'success', title: 'Top-up paid', description: "Payment recorded. Its credit is on the customer's balance." }
        : { tone: 'success', title: `Payment recorded — ${inv.invoice_number} marked paid` }
    case 'email_sent':
      return { tone: 'success', title: topup ? 'Top-up link sent' : 'Invoice email sent' }
  }
}

// newInvoiceOutcome is the one message after New invoice. If the email fails,
// the invoice is still finalized and not a draft, and the message says so.
export type NewInvoiceResult =
  | { kind: 'draft' }
  | { kind: 'sent' }
  | { kind: 'email_failed'; recipient: string }
  | { kind: 'no_email' }
  | { kind: 'email_not_configured' }

// emailStepAfterFinalize says what Save & send has to do after finalizing. If
// the customer has no card, finalizing has already sent the invoice
// (invoice_emailed_at), and a second email would be one too many. Otherwise
// send it, if there is an address.
export function emailStepAfterFinalize(
  finalized: { invoice_emailed_at?: string },
  recipient: string | undefined,
): 'already_emailed' | 'send' | 'no_email' {
  if (finalized.invoice_emailed_at) return 'already_emailed'
  return recipient ? 'send' : 'no_email'
}

export function newInvoiceOutcome(invoiceNumber: string, result: NewInvoiceResult): Outcome {
  switch (result.kind) {
    case 'sent':
      return { tone: 'success', title: `Invoice ${invoiceNumber} sent` }
    case 'email_failed':
      return {
        tone: 'warning',
        title: `Invoice ${invoiceNumber} finalized, email not sent`,
        description: `Couldn't email ${result.recipient}. Send it from the invoice page.`,
      }
    case 'email_not_configured':
      return {
        tone: 'warning',
        title: `Invoice ${invoiceNumber} finalized, email not sent`,
        description: EMAIL_NOT_CONFIGURED_MESSAGE,
      }
    case 'no_email':
      return {
        tone: 'warning',
        title: `Invoice ${invoiceNumber} finalized, not emailed`,
        description: 'The customer has no email address. Add one, then send it from the invoice page.',
      }
    default:
      return { tone: 'success', title: `Draft ${invoiceNumber} saved` }
  }
}

// The code of the 409 for an email that the server cannot send, because it has
// no SMTP. Error messages show the server's sentence. Save & send reads the
// code, to say that the invoice is finalized but was not emailed.
export const EMAIL_NOT_CONFIGURED = 'email_not_configured'
export const EMAIL_NOT_CONFIGURED_MESSAGE = "Email isn't set up on this server, so nothing was sent."

export function isEmailNotConfigured(err: unknown): boolean {
  return typeof err === 'object' && err !== null && (err as { code?: unknown }).code === EMAIL_NOT_CONFIGURED
}

// marginCardView chooses what the Margin card shows. An error and a missing
// date need a state of their own, or the card would show its spinner for ever.
export type MarginCardView = 'pick-dates' | 'error' | 'loading' | 'ready'

export function marginCardView(s: { hasWindow: boolean; isError: boolean; hasData: boolean }): MarginCardView {
  if (!s.hasWindow) return 'pick-dates'
  if (s.isError) return 'error'
  if (s.hasData) return 'ready'
  return 'loading'
}

// recordStripeRefundOutcome is the message after "Record as credit note"
// (ADR-134). The note records a refund that was already made in Stripe, so the
// message says that no second one was sent.
export function recordStripeRefundOutcome(cn: { credit_note_number: string }): Outcome {
  return {
    tone: 'success',
    title: `Recorded as ${cn.credit_note_number}`,
    description: 'The refund made in Stripe is on this invoice now. Nothing was refunded again.',
  }
}

// attachStripeRefundOutcome is the message after "Attach to …". The refund that
// was made in Stripe takes the place of the note's own, which had failed.
export function attachStripeRefundOutcome(cn: { credit_note_number: string; refund_status: string }): Outcome {
  if (cn.refund_status !== 'succeeded') {
    return { tone: 'warning', title: `${cn.credit_note_number} not updated yet`, description: 'Refresh to check it before trying again.' }
  }
  return {
    tone: 'success',
    title: `Refund attached to ${cn.credit_note_number}`,
    description: 'Its card refund is now the refund made in Stripe. Nothing was refunded again.',
  }
}

// The code of the 409 for Retry refund, while the invoice has a refund from
// Stripe that is not recorded yet (ADR-134). A retry could pay the customer
// twice. The server's sentence says what to do, and the message adds a link to
// the invoice, where the buttons are.
export const STRIPE_REFUND_UNRESOLVED = 'stripe_refund_unresolved'

export function isStripeRefundUnresolved(err: unknown): boolean {
  return typeof err === 'object' && err !== null && (err as { code?: unknown }).code === STRIPE_REFUND_UNRESOLVED
}

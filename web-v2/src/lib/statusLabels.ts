// The names and colors of every status. Every badge uses these, so that a
// status looks the same on all pages. Never show a code from the server, or
// choose a color on a page.

import { isTerminalInvoiceStatus } from './invoiceTerminal.ts'
import type { SubscriptionStatus } from './gen/schemas/subscriptionStatus'

export type StatusTone = 'neutral' | 'info' | 'success' | 'warning' | 'danger'
export interface StatusDisplay { label: string; tone: StatusTone }

// humanizeStatus makes words from a code: "no_endpoints" becomes "No
// endpoints". It is for codes without a label of their own.
export function humanizeStatus(code: string): string {
  const s = code.replace(/[_-]+/g, ' ').trim()
  return s ? s[0].toUpperCase() + s.slice(1).toLowerCase() : ''
}

export interface InvoiceStatusInput {
  status: string
  payment_status?: string
  due_at?: string | null
  billing_reason?: string | null
}

// invoiceStatus is the one badge of an invoice. It joins the status and the
// payment: Draft, Open, Past due, Paid, Void, Uncollectible or Payment failed.
// nowMs is only for Past due. While it is undefined, an open invoice is Open.
export function invoiceStatus(inv: InvoiceStatusInput, nowMs: number | undefined): StatusDisplay {
  // An unpaid top-up is stored as a draft, but it is ready and waits for the
  // payment. Voiding it withdraws it.
  if (inv.billing_reason === 'topup' && inv.status === 'draft') {
    if (inv.payment_status === 'failed') return { label: 'Payment failed', tone: 'danger' }
    return { label: 'Awaiting payment', tone: 'info' }
  }
  if (inv.billing_reason === 'topup' && inv.status === 'voided') return { label: 'Withdrawn', tone: 'neutral' }
  switch (inv.status) {
    case 'draft': return { label: 'Draft', tone: 'neutral' }
    case 'voided': return { label: 'Void', tone: 'neutral' }
    case 'uncollectible': return { label: 'Uncollectible', tone: 'danger' }
    case 'paid': return { label: 'Paid', tone: 'success' }
  }
  if (inv.payment_status === 'succeeded') return { label: 'Paid', tone: 'success' }
  if (inv.payment_status === 'failed') return { label: 'Payment failed', tone: 'danger' }
  if (inv.status === 'finalized') {
    const due = inv.due_at ? new Date(inv.due_at).getTime() : NaN
    if (nowMs !== undefined && !Number.isNaN(due) && due < nowMs) return { label: 'Past due', tone: 'danger' }
    return { label: 'Open', tone: 'info' }
  }
  return { label: humanizeStatus(inv.status), tone: 'neutral' }
}

// invoicePaymentChip is the second badge, for the payment, or null if it would
// say nothing new. So it is mostly "Pending" or "Unknown" beside Open. A draft
// has no payment yet. Paid, Void and Payment failed say it all.
//
// A written-off invoice has one only for "Unknown". In v0.12.0 an invoice could
// be written off while a charge was not confirmed, and it becomes paid if that
// charge worked (docs/payments.md).
export function invoicePaymentChip(inv: InvoiceStatusInput): StatusDisplay | null {
  if (inv.status === 'uncollectible') return inv.payment_status === 'unknown' ? genericStatus('unknown') : null
  if (inv.status === 'draft' || isTerminalInvoiceStatus(inv.status)) return null
  if (!inv.payment_status) return null
  if (inv.status === 'finalized' && PAYMENT_IN_BADGE.has(inv.payment_status)) return null
  return genericStatus(inv.payment_status)
}

// For a finalized invoice, the first badge already says these.
const PAYMENT_IN_BADGE = new Set(['succeeded', 'failed'])

export interface SubscriptionStatusInput {
  status: SubscriptionStatus
}

// subscriptionStatus is the badge of a subscription.
export function subscriptionStatus(sub: SubscriptionStatusInput): StatusDisplay {
  switch (sub.status) {
    case 'active': return { label: 'Active', tone: 'success' }
    case 'canceled': return { label: 'Canceled', tone: 'neutral' }
  }
}

// sentEmailStatus is the badge of an email to a customer. "dispatched" means
// that the mail server has it, so say "Sent".
export function sentEmailStatus(em: { status: string }): StatusDisplay {
  switch (em.status) {
    case 'pending': return { label: 'Queued', tone: 'neutral' }
    case 'dispatched': return { label: 'Sent', tone: 'info' }
    case 'failed': return { label: 'Failed', tone: 'danger' }
    case 'skipped': return { label: 'Not sent: settled first', tone: 'neutral' }
  }
  return { label: humanizeStatus(em.status), tone: 'neutral' }
}

// genericStatus is the badge for everything else, such as customers, plans,
// credit notes and API keys.
const TONES: Record<string, StatusTone> = {
  active: 'success', succeeded: 'success', delivered: 'success', resolved: 'success', ready: 'success', recovered: 'success',
  pending: 'warning', paused: 'warning', escalated: 'warning',
  failed: 'danger', revoked: 'danger', expired: 'danger', disabled: 'neutral',
  archived: 'neutral', canceled: 'neutral', draft: 'neutral', skipped: 'neutral', no_endpoints: 'neutral',
  issued: 'info', voided: 'neutral',
}
const LABELS: Record<string, string> = {
  no_endpoints: 'No endpoint',
  voided: 'Void',
}

export function genericStatus(code: string): StatusDisplay {
  return { label: LABELS[code] ?? humanizeStatus(code), tone: TONES[code] ?? 'neutral' }
}

// webhookStatus is the badge of a webhook event or of one delivery. A delivery
// that waits is "Sending" before its first try and "Retrying" after it. An
// event does not say which, so it is "In progress". "no_endpoints" means that
// no endpoint wants the event.
export function webhookStatus(status: string, tried?: boolean): StatusDisplay {
  switch (status) {
    case 'delivered':
    case 'succeeded': return { label: 'Delivered', tone: 'success' }
    case 'pending':
      if (tried === undefined) return { label: 'In progress', tone: 'info' }
      return tried ? { label: 'Retrying', tone: 'warning' } : { label: 'Sending', tone: 'info' }
    case 'failed': return { label: 'Failed', tone: 'danger' }
    case 'no_endpoints': return { label: 'Not sent', tone: 'neutral' }
  }
  return genericStatus(status)
}

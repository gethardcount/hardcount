// The notice above an invoice, and what it says.

import type { SubscriptionStatus } from '@/lib/gen/schemas/subscriptionStatus'

// Show at most one notice. The server's comes first, and then that the invoice
// was written off. For a written-off invoice the server has one only if it is
// more important:
//
// - a payment does not add up
// - the invoice gave credit that can still be used, although it was not paid
// - a payment is still being confirmed. Record payment must not be offered
//   beside it, or the money could be recorded twice.
export type InvoiceNotice = 'attention' | 'written_off' | null

export function pickInvoiceNotice(invoice: { status: string; attention?: unknown | null }): InvoiceNotice {
  if (invoice.attention) return 'attention'
  if (invoice.status === 'uncollectible') return 'written_off'
  return null
}

// The line about the plan. Writing off an invoice does not end the plan
// (ADR-112), so say whether it still bills.
export interface WrittenOffPlanLine {
  text: string
  // Whether to offer Open customer. Only while the plan still bills, because
  // the operator may want to change that.
  openCustomer: boolean
}

export function writtenOffPlanLine(
  subscription: { status: SubscriptionStatus } | null | undefined,
): WrittenOffPlanLine | null {
  // An invoice made by hand has no plan.
  if (!subscription) return null
  switch (subscription.status) {
    case 'canceled': return { text: 'The plan it billed has ended.', openCustomer: false }
    case 'active': return { text: "The customer's plan is still billing.", openCustomer: true }
  }
}

// messageLines splits the message into at most two lines: the cause, and a fact
// that must be seen at once.
export function messageLines(message: string | undefined | null): string[] {
  return (message ?? '').split('\n').map(l => l.trim()).filter(Boolean)
}

// stripePaymentUrl is the address of a payment in the Stripe dashboard. In test
// mode it has /test/.
export function stripePaymentUrl(paymentIntentId: string, livemode: boolean): string {
  return `https://dashboard.stripe.com/${livemode ? '' : 'test/'}payments/${encodeURIComponent(paymentIntentId)}`
}

// finalizeConfirmLines says what finalizing will do: set the tax, issue the
// invoice, and collect it at once. It charges the card or, without one, emails
// the invoice (billing.CollectInvoice).
//
// - hasCard: the customer has a default card. Undefined while it loads.
// - hasEmail: the customer has an address.
// - canSendEmail: the server has SMTP. Promise an email only if this is true.
// - stripeConnected: Stripe is connected in this mode. Without it, no card can
//   be charged and no link to enter one can be sent (409 stripe_not_connected),
//   so promise neither. Undefined while it loads.
export function finalizeConfirmLines(o: {
  stripeConnected: boolean | undefined
  hasCard: boolean | undefined
  hasEmail: boolean
  canSendEmail: boolean | undefined
}): string[] {
  const lines = [
    "The invoice is issued. You can't edit it afterwards, and the only way to cancel it is to void it.",
    'Tax is worked out now, so the total may change.',
  ]
  const canEmail = o.canSendEmail === true
  const collect = 'Hardcount then collects payment right away.'
  if (o.stripeConnected === false) {
    lines.push(`${collect} Stripe isn't connected in this mode, so no card can be charged or added online. Connect Stripe under Settings to collect by card.`)
  } else if (o.stripeConnected === undefined) {
    lines.push(`${collect} It charges their card on file if they have one and if Stripe is connected.`)
  } else if (o.hasCard === true) {
    lines.push(`${collect} It charges their card on file.`)
  } else if (o.hasCard === false) {
    if (!o.hasEmail) {
      lines.push(`${collect} The customer has no card on file and no email address, so nothing is charged.`)
    } else if (canEmail) {
      lines.push(`${collect} The customer has no card on file, so Hardcount emails them the invoice.`)
    } else {
      lines.push(`${collect} The customer has no card on file and this server can't send email, so send them the invoice yourself.`)
    }
  } else if (canEmail) {
    lines.push(`${collect} It charges their card on file, or emails them the invoice.`)
  } else {
    lines.push(`${collect} It charges their card on file if they have one.`)
  }
  return lines
}

// sendConfirm is the button and the question for Save & send. It promises an
// email only if the customer has an address and the server can send one.
// Otherwise it says that the invoice is only finalized.
export function sendConfirm(o: {
  email: string | undefined
  canSendEmail: boolean | undefined
  stripeConnected: boolean | undefined
  hasCard: boolean | undefined
}): { button: string; title: string; action: string; lines: string[] } {
  const lines = finalizeConfirmLines({
    stripeConnected: o.stripeConnected, hasCard: o.hasCard, hasEmail: !!o.email, canSendEmail: o.canSendEmail,
  })
  const finalizeOnly = (emailLine: string | null) => ({
    button: 'Save & finalize', title: 'Finalize this invoice without emailing it?', action: 'Finalize',
    lines: emailLine ? [...lines, emailLine] : lines,
  })
  if (!o.email) return finalizeOnly('The customer has no email address, so the invoice is not emailed.')
  if (o.canSendEmail === false) {
    // finalizeConfirmLines already says so in this case.
    const said = o.stripeConnected === true && o.hasCard === false
    return finalizeOnly(said ? null : "Email isn't set up on this server, so the invoice is not emailed.")
  }
  return {
    button: 'Save & send', title: 'Finalize and send this invoice?', action: 'Finalize and send',
    lines: [...lines, `Then the invoice is emailed to ${o.email}.`],
  }
}

// genericActions leaves out record_stripe_refund, which has its own buttons
// (StripeRefundActions). Otherwise it would be there twice.

export function genericActions<T extends { code: string }>(actions: readonly T[] | undefined | null): T[] {
  return (actions ?? []).filter(a => a.code !== 'record_stripe_refund')
}

// dueByShown says whether to show "Due by". Not for an open dispute, because
// its message has the date.
export function dueByShown(att: { reason: string; due_by?: string | null }): boolean {
  return !!att.due_by && att.reason !== 'dispute_open'
}

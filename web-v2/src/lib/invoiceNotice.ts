// What the invoice page shows above the invoice, and the lines inside the
// written-off notice that depend on real state. Plain data in, plain data
// out, so the unit tests can check every branch without rendering.

import type { SubscriptionStatus } from '@/lib/gen/schemas/subscriptionStatus'

// The page shows at most one notice above the invoice (the most urgent one).
// Two can apply:
//   - the server's attention notice (invoice.attention), and
//   - the written-off notice, drawn by the page for status uncollectible.
//
// On a written-off invoice the server raises attention only in three cases,
// and each one outranks the plain "Written off" explanation:
//   - a payment anomaly (money that doesn't reconcile, critical),
//   - prepaid credit still spendable from the unpaid invoice (money at risk),
//   - a payment still being confirmed, whose sentence already says the
//     invoice is written off and warns against charging it again (offering
//     Record payment beside it would invite recording money twice).
// So attention wins whenever it is present.
export type InvoiceNotice = 'attention' | 'written_off' | null

export function pickInvoiceNotice(invoice: { status: string; attention?: unknown | null }): InvoiceNotice {
  if (invoice.attention) return 'attention'
  if (invoice.status === 'uncollectible') return 'written_off'
  return null
}

// The written-off notice's plan line. Writing an invoice off does not end
// the plan it billed (ADR-112), so the page says whether it still bills.
export interface WrittenOffPlanLine {
  text: string
  // Whether the line offers [Open customer]: only while the plan still
  // bills, because that is the case where the operator may want to change
  // it, on the customer's page.
  openCustomer: boolean
}

export function writtenOffPlanLine(
  subscription: { status: SubscriptionStatus } | null | undefined,
): WrittenOffPlanLine | null {
  // A one-off invoice billed no plan, so there is nothing to say.
  if (!subscription) return null
  switch (subscription.status) {
    case 'canceled': return { text: 'The plan it billed has ended.', openCustomer: false }
    case 'active': return { text: "The customer's plan is still billing.", openCustomer: true }
  }
}

// The message is one sentence per line, up to two lines split on "\n": the
// cause, then a fact that must show up front (such as the invoice email).
export function messageLines(message: string | undefined | null): string[] {
  return (message ?? '').split('\n').map(l => l.trim()).filter(Boolean)
}

// Where "Open in Stripe" goes for a payment: the payment in the account's
// Stripe dashboard, under /test/ for test-mode data.
export function stripePaymentUrl(paymentIntentId: string, livemode: boolean): string {
  return `https://dashboard.stripe.com/${livemode ? '' : 'test/'}payments/${encodeURIComponent(paymentIntentId)}`
}

// What finalizing a draft does, for the confirmation before it (#1109). It
// follows the server: invoice.Service.Finalize issues the invoice (a manual
// one gets its tax worked out first), and the finalize route then collects it
// at once through billing.CollectInvoice: the card on file, or with no card
// the invoice by email. A usage invoice is paid from the customer's credit
// instead (domain.Invoice.PaidFromCreditOnly).
//   - hasCard: whether the customer has a default card; undefined while the
//     page has not loaded it.
//   - hasEmail: whether the customer has an email address.
//   - canSendEmail: whoami.smtp_configured. Without SMTP the no-card
//     invoice email is not sent, so only true promises one.
//   - taxAtFinalize: a manual invoice, whose tax is worked out at finalize.
//   - paidFromCredit: a usage invoice, which no card is charged for: what
//     credit does not cover is taken from the customer's next credit
//     purchase, and they are emailed the invoice once.
//   - stripeConnected: whether Stripe is connected in this mode (GET
//     /settings/stripe has a row for it, the same test as the server's
//     StripeClients.HasFor); undefined while not known. Without it no card
//     can be charged and a setup link is refused (409 stripe_not_connected),
//     so the confirmation promises neither.
export function finalizeConfirmLines(o: {
  stripeConnected: boolean | undefined
  hasCard: boolean | undefined
  hasEmail: boolean
  canSendEmail: boolean | undefined
  taxAtFinalize: boolean
  paidFromCredit?: boolean
}): string[] {
  const lines = ["The invoice is issued. You can't edit it afterwards, and the only way to cancel it is to void it."]
  if (o.taxAtFinalize) lines.push('Tax is worked out now, so the total may change.')
  const canEmail = o.canSendEmail === true
  if (o.paidFromCredit) {
    const email = o.hasEmail && canEmail ? ', and Hardcount emails them the invoice' : ''
    lines.push(`Hardcount then applies the customer's credit balance right away. No card is charged for a usage invoice: if anything is left to pay, it is taken from their next credit purchase${email}.`)
    return lines
  }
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

// sendConfirm: the New invoice dialog's Save & send button and its
// confirmation. It promises an email only when the customer has an address
// and the server can send (canSendEmail: whoami.smtp_configured; undefined
// while loading). Otherwise the button finalizes only, and says so.
export function sendConfirm(o: {
  email: string | undefined
  canSendEmail: boolean | undefined
  stripeConnected: boolean | undefined
  hasCard: boolean | undefined
}): { button: string; title: string; action: string; lines: string[] } {
  const lines = finalizeConfirmLines({
    stripeConnected: o.stripeConnected, hasCard: o.hasCard, hasEmail: !!o.email, canSendEmail: o.canSendEmail, taxAtFinalize: true,
  })
  const finalizeOnly = (emailLine: string | null) => ({
    button: 'Save & finalize', title: 'Finalize this invoice without emailing it?', action: 'Finalize',
    lines: emailLine ? [...lines, emailLine] : lines,
  })
  if (!o.email) return finalizeOnly('The customer has no email address, so the invoice is not emailed.')
  if (o.canSendEmail === false) {
    // finalizeConfirmLines already says the server can't send email for a
    // card-less customer with Stripe connected; say it once.
    const said = o.stripeConnected === true && o.hasCard === false
    return finalizeOnly(said ? null : "Email isn't set up on this server, so the invoice is not emailed.")
  }
  return {
    button: 'Save & send', title: 'Finalize and send this invoice?', action: 'Finalize and send',
    lines: [...lines, `Then the invoice is emailed to ${o.email}.`],
  }
}

// The record actions name a refund made in Stripe or a lost dispute that the
// notice's own buttons act on (StripeRefundActions draws the refunds'). The
// generic action row leaves them out, so no button shows twice or disabled.
const OWN_BUTTON_ACTIONS = new Set(['record_stripe_refund', 'record_dispute_loss'])

export function genericActions<T extends { code: string }>(actions: readonly T[] | undefined | null): T[] {
  return (actions ?? []).filter(a => !OWN_BUTTON_ACTIONS.has(a.code))
}

// dueByShown: the notice's "Due by" line, except on an open chargeback,
// whose message already names the date and time to respond by.
export function dueByShown(att: { reason: string; due_by?: string | null }): boolean {
  return !!att.due_by && att.reason !== 'dispute_open'
}

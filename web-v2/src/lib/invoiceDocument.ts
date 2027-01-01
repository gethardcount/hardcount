// What an invoice shows about its seller and its dates, the same as in the PDF
// and on the customer's page.
//
// - Never make up a seller. Without a company name show nothing, and remind the
//   operator with a link to Settings.
// - Never show a draft's dates, because finalizing sets the real ones. Say
//   "Draft — not issued", and for a draft that was voided "Never issued".
import { formatInvoiceDate } from './dates'
import type { EffectiveNow } from './effectiveNow'


export interface SupplierFields {
  name?: string
  email?: string
  phone?: string
  address_line1?: string
  address_line2?: string
  city?: string
  state?: string
  postal_code?: string
  country?: string
}

export interface CompanySettingsFields {
  company_name?: string
  company_email?: string
  company_phone?: string
  company_address_line1?: string
  company_address_line2?: string
  company_city?: string
  company_state?: string
  company_postal_code?: string
  company_country?: string
}

export interface SellerBlock {
  name: string
  email?: string
  phone?: string
  addressLines: string[]
}

export function formatAddressLines(a: {
  line1?: string; line2?: string; city?: string; state?: string; postal?: string; country?: string
}): string[] {
  const lines: string[] = []
  if (a.line1) lines.push(a.line1)
  if (a.line2) lines.push(a.line2)
  const cityStatePostal = ([a.city, a.state].filter(Boolean).join(', ') + (a.postal ? ` ${a.postal}` : '')).trim()
  if (cityStatePostal) lines.push(cityStatePostal)
  if (a.country) lines.push(a.country)
  return lines
}

// sellerBlock returns the seller. An issued invoice has a copy of the company
// details from that day, so a later change does not reach it (ADR-109). A
// draft, and an old invoice without a copy, shows the current settings. Without
// a company name, name is "". Do not show another name in its place, because an
// invoice must not have a made-up seller.
export function sellerBlock(
  invoice: { supplier_snapshot?: SupplierFields | null },
  settings?: CompanySettingsFields | null,
): SellerBlock {
  const snap = invoice.supplier_snapshot
  if (snap) {
    return {
      name: (snap.name ?? '').trim(), email: snap.email, phone: snap.phone,
      addressLines: formatAddressLines({
        line1: snap.address_line1, line2: snap.address_line2, city: snap.city,
        state: snap.state, postal: snap.postal_code, country: snap.country,
      }),
    }
  }
  if (!settings) return { name: '', addressLines: [] }
  return {
    name: (settings.company_name ?? '').trim(), email: settings.company_email, phone: settings.company_phone,
    addressLines: formatAddressLines({
      line1: settings.company_address_line1, line2: settings.company_address_line2, city: settings.company_city,
      state: settings.company_state, postal: settings.company_postal_code, country: settings.company_country,
    }),
  }
}

// sellerMissing says whether the invoice has no seller's name. It is false
// until the settings have loaded, so that the reminder does not appear for a
// moment.
export function sellerMissing(
  invoice: { supplier_snapshot?: SupplierFields | null },
  settings: CompanySettingsFields | null | undefined,
  settingsLoaded: boolean,
): boolean {
  if (!invoice.supplier_snapshot && !settingsLoaded) return false
  return sellerBlock(invoice, settings).name === ''
}

// Where the company name and address are entered.
export const SELLER_SETTINGS_PATH = '/settings'

export interface IssueDates {
  issued: string
  due: string
  // The text under the due date when there is none yet.
  dueHint?: string
}

// issueDates returns the texts for Issued and Due. fmt formats a date. The PDF
// has the same words (issueDateRows).
//
// A draft's dates are not final, so say that it is due N days after finalizing.
// A top-up has no due date. A voided invoice without a bill_to_snapshot was
// never issued, because issuing writes that. A few old invoices, from before
// migration 0177, look the same.
export function issueDates(
  inv: {
    status: string
    issued_at?: string | null
    created_at?: string
    due_at?: string | null
    billing_reason?: string
    net_payment_term_days?: number | null
    bill_to_snapshot?: object | null
  },
  fmt: (iso: string) => string,
): IssueDates {
  if (inv.billing_reason === 'topup' && !inv.issued_at) {
    return inv.status === 'draft'
      ? { issued: 'Issued when paid', due: '—', dueHint: 'No due date' }
      : { issued: 'Never issued', due: '—' }
  }
  if (inv.status === 'voided' && !inv.bill_to_snapshot) {
    return { issued: 'Never issued', due: '—' }
  }
  if (inv.status === 'draft') {
    const net = inv.net_payment_term_days
    return {
      issued: 'Draft — not issued',
      due: '—',
      dueHint: net == null ? 'Set when finalized' : net === 0 ? 'Due on receipt once finalized' : `Net ${net} from finalizing`,
    }
  }
  const issuedAt = inv.issued_at ?? inv.created_at
  return {
    issued: issuedAt ? fmt(issuedAt) : '—',
    due: inv.due_at ? fmt(inv.due_at) : '—',
  }
}

/**
 * Returns the invoice's number, or "Prepaid credit" for a top-up, which has
 * none until it is paid.
 */
export function invoiceLabel(inv: { invoice_number?: string | null; billing_reason?: string | null }): string {
  if (!inv.invoice_number && inv.billing_reason === 'topup') return 'Prepaid credit'
  return inv.invoice_number ?? ''
}

/** An unpaid top-up is a draft that sells credit. Its payment issues it. */
export function isUnpaidTopup(inv: { status?: string | null; billing_reason?: string | null }): boolean {
  return inv.status === 'draft' && inv.billing_reason === 'topup'
}

/**
 * Returns the words for the link and the payment. For an unpaid top-up, the
 * link is how the customer pays, so it is called the payment link, as in the
 * server's notice.
 */
export function invoiceActionWords(inv: { status?: string | null; billing_reason?: string | null }) {
  return isUnpaidTopup(inv)
    ? { link: 'payment link', Link: 'Payment link', copyLink: 'Copy payment link', rotateLink: 'Rotate payment link', emailLink: 'Email payment link', recordPayment: 'Record a payment' }
    : { link: 'public link', Link: 'Public link', copyLink: 'Copy public link', rotateLink: 'Rotate public link', emailLink: 'Email invoice', recordPayment: 'Record offline payment' }
}

/**
 * Says whether the menu offers the payment link. For an unpaid top-up it does
 * so only if the server's notice does. The server knows whether the page can
 * take a card and whether email works. For any other invoice it is true.
 */
export function menuOffersLink(
  inv: { status?: string | null; billing_reason?: string | null; attention?: { actions?: { code: string }[] | null } | null },
  code: string,
): boolean {
  if (!isUnpaidTopup(inv)) return true
  return (inv.attention?.actions ?? []).some(a => a.code === code)
}

/**
 * Says whether the invoice has a PDF. Only a top-up that was never paid has
 * none, and the server refuses it too.
 */
export function hasDocument(inv: { status?: string | null; billing_reason?: string | null }): boolean {
  return !(inv.billing_reason === 'topup' && (inv.status === 'draft' || inv.status === 'voided'))
}

/**
 * Says whether to show the activity. A draft has none, except an unpaid
 * top-up: its link is sent, and its card charged, before it is issued.
 */
export function showsActivity(inv: { status?: string | null; billing_reason?: string | null }): boolean {
  return inv.status !== 'draft' || isUnpaidTopup(inv)
}

/**
 * Returns the credit that a top-up sells: the amount, and validDays, the days
 * that it is valid after the payment. validDays is null if the credit never
 * expires. If no line sells credit, the function returns null.
 */
export function topupCredit(
  items: ReadonlyArray<{ line_type: string; commit_granted_cents?: number | null; credit_valid_days?: number | null }>,
): { creditCents: number; validDays: number | null } | null {
  const line = items.find(i => (i.commit_granted_cents ?? 0) > 0)
  if (!line || line.commit_granted_cents == null) return null
  return { creditCents: line.commit_granted_cents, validDays: line.credit_valid_days ?? null }
}

/** Says how long the credit of a top-up is valid. */
export function creditLastsText(validDays: number | null): string {
  if (validDays == null) return 'Never expires'
  return validDays === 1 ? 'Lasts 1 day after payment' : `Lasts ${validDays} days after payment`
}

/**
 * Says how long the credit of a paid top-up is valid, from the credit itself
 * (credit_grant.expires_at, where null means for ever). The days on the line
 * are only what was offered, and old top-ups have none. Without the current
 * time it gives only the date.
 */
export function paidCreditLastsText(expiresAt: string | null, billingTimezone: string | null | undefined, now: EffectiveNow | undefined): string {
  if (expiresAt == null) return 'Never expires'
  const day = formatInvoiceDate(expiresAt, billingTimezone)
  if (now === undefined) return `Expiry ${day}`
  return Date.parse(expiresAt) < now ? `Expired ${day}` : `Expires ${day}`
}

// What the invoice document shows about its seller and its issue state, in
// one place, so the detail page agrees with the PDF and the hosted page.
//
// Two rules:
// - Never print a made-up seller. The page used to show "VELOX" and "Your
//   Company" when the company name was unset, while the PDF printed "Velox"
//   (Hardcount's old name).
//   Now an unset name shows nothing on the document and the page says the
//   seller details are missing, with a link to Settings.
// - A draft is not issued. Its issue (and, for a composed invoice, due) date
//   is set when it is finalized, so the page says "Draft — not issued"
//   instead of a date the customer will never see. A draft voided before
//   it was issued says "Never issued", for the same reason.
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

// sellerBlock is the "From" content. An issued invoice shows the company
// details it was issued with (ADR-109), so a later settings edit does not
// change it. A draft, or an invoice issued before the copy existed, shows the
// current settings. `name` is "" when unset; callers never substitute a
// placeholder.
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

// sellerMissing: the document would go out with no seller name. Only
// decided once settings have loaded (or the invoice carries its own copy),
// so the warning never flashes while the page loads.
export function sellerMissing(
  invoice: { supplier_snapshot?: SupplierFields | null },
  settings: CompanySettingsFields | null | undefined,
  settingsLoaded: boolean,
): boolean {
  if (!invoice.supplier_snapshot && !settingsLoaded) return false
  return sellerBlock(invoice, settings).name === ''
}

// SELLER_SETTINGS_PATH is where the company name and address are set.
export const SELLER_SETTINGS_PATH = '/settings?tab=business'

export interface IssueDates {
  issued: string
  due: string
  // Shown under the due value when it is not a date yet.
  dueHint?: string
}

// issueDates is what the document shows for Issued and Due. `fmt` formats a
// timestamp as a date (the page passes its own, timezone-aware formatter).
// A composed (manual) draft gets its dates at finalize: due is Net N from
// then. A cycle draft (one an earlier release left) keeps the due date it
// was built with, so that date is shown. "Composed" matches
// the server's isOperatorComposed: billing_reason 'manual', or none at all
// (drafts written before the reason was stamped). A top-up has no due date
// and is issued by its payment; one withdrawn unpaid was never issued.
// A voided invoice with no bill_to_snapshot (written only on issue) was
// voided as a draft, and shows "Never issued", not the dates a draft has
// from creation. One issued before migration 0177 shows the same. The PDF
// prints the same words (issueDateRows).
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
    const composed = !inv.billing_reason || inv.billing_reason === 'manual'
    if (composed || !inv.due_at) {
      return {
        issued: 'Draft — not issued',
        due: '—',
        dueHint: net == null ? 'Set when finalized' : net === 0 ? 'Due on receipt once finalized' : `Net ${net} from finalizing`,
      }
    }
    return { issued: 'Draft — not issued', due: fmt(inv.due_at) }
  }
  const issuedAt = inv.issued_at ?? inv.created_at
  return {
    issued: issuedAt ? fmt(issuedAt) : '—',
    due: inv.due_at ? fmt(inv.due_at) : '—',
  }
}

/**
 * The name an invoice goes by: its number, or "Prepaid credit" for a top-up
 * not yet numbered (an unpaid one, or one withdrawn before it was paid).
 */
export function invoiceLabel(inv: { invoice_number?: string | null; billing_reason?: string | null }): string {
  if (!inv.invoice_number && inv.billing_reason === 'topup') return 'Prepaid credit'
  return inv.invoice_number ?? ''
}

/** An unpaid top-up: a draft that sells prepaid credit, issued when it is paid. */
export function isUnpaidTopup(inv: { status?: string | null; billing_reason?: string | null }): boolean {
  return inv.status === 'draft' && inv.billing_reason === 'topup'
}

/**
 * The invoice page's words for its link and payment actions. An unpaid
 * top-up's link is how the customer pays, so it is the payment link, and
 * its menu uses the words of its notice (the server's topup_awaiting_payment
 * actions), which call the same page actions.
 */
export function invoiceActionWords(inv: { status?: string | null; billing_reason?: string | null }) {
  return isUnpaidTopup(inv)
    ? { link: 'payment link', Link: 'Payment link', copyLink: 'Copy payment link', rotateLink: 'Rotate payment link', emailLink: 'Email payment link', recordPayment: 'Record a payment' }
    : { link: 'public link', Link: 'Public link', copyLink: 'Copy public link', rotateLink: 'Rotate public link', emailLink: 'Email invoice', recordPayment: 'Record offline payment' }
}

/**
 * Whether the invoice page's menu offers the payment link's action (code
 * copy_payment_link or send_reminder). On an unpaid top-up, only when its
 * server notice does: the notice knows whether the payment page can take a
 * card and whether email works, and the menu must not contradict it. Any
 * other invoice keeps the page's own rules (true here).
 */
export function menuOffersLink(
  inv: { status?: string | null; billing_reason?: string | null; attention?: { actions?: { code: string }[] | null } | null },
  code: string,
): boolean {
  if (!isUnpaidTopup(inv)) return true
  return (inv.attention?.actions ?? []).some(a => a.code === code)
}

/**
 * Whether the invoice has a PDF: every invoice but a top-up its payment never
 * issued, an unpaid one or one withdrawn. The server refuses that PDF too.
 */
export function hasDocument(inv: { status?: string | null; billing_reason?: string | null }): boolean {
  return !(inv.billing_reason === 'topup' && (inv.status === 'draft' || inv.status === 'voided'))
}

/**
 * Whether the invoice page shows the Activity card: an issued invoice, or an
 * unpaid top-up, whose link is sent and card charged before it is issued.
 * Any other draft has no activity yet.
 */
export function showsActivity(inv: { status?: string | null; billing_reason?: string | null }): boolean {
  return inv.status !== 'draft' || isUnpaidTopup(inv)
}

/**
 * The credit a top-up sells, from its one commit line: the amount and the
 * days it lasts after payment (null: it never expires). Null when no line
 * sells credit.
 */
export function topupCredit(
  items: ReadonlyArray<{ line_type: string; commit_granted_cents?: number | null; credit_valid_days?: number | null }>,
): { creditCents: number; validDays: number | null } | null {
  const line = items.find(i => (i.commit_granted_cents ?? 0) > 0)
  if (!line || line.commit_granted_cents == null) return null
  return { creditCents: line.commit_granted_cents, validDays: line.credit_valid_days ?? null }
}

/** How long a top-up's credit lasts, in the operator's words. */
export function creditLastsText(validDays: number | null): string {
  if (validDays == null) return 'Never expires'
  return validDays === 1 ? 'Lasts 1 day after payment' : `Lasts ${validDays} days after payment`
}

/**
 * How long a paid top-up's credit lasts: as long as the grant its payment
 * funded (`credit_grant.expires_at`, null: never). The line's days are only
 * the offer, and a top-up from before them has none. While now is not known
 * it gives the date alone.
 */
export function paidCreditLastsText(expiresAt: string | null, billingTimezone: string | null | undefined, now: EffectiveNow | undefined): string {
  if (expiresAt == null) return 'Never expires'
  const day = formatInvoiceDate(expiresAt, billingTimezone)
  if (now === undefined) return `Expiry ${day}`
  return Date.parse(expiresAt) < now ? `Expired ${day}` : `Expires ${day}`
}

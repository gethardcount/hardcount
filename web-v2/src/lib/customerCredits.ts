// Explains a customer's credit: the totals, the used grants, and why less is
// due on an invoice than its total. Without that, credit that has paid an
// invoice would leave no trace on the page.
import { formatCents } from './money.ts'

export interface CreditTotals {
  balance_cents: number
  total_granted: number
  total_used: number
  total_expired: number
  // Credit taken back with a refunded invoice, and credit that an operator
  // deducted.
  total_revoked?: number
  total_deducted?: number
}

// creditTotalsLine is "Granted $500.00 · Used by invoices $500.00", with
// Expired, Removed and Deducted if there are any. These and the balance add up
// to what was granted. Usage counts here only when its invoice is issued. Null
// if nothing was ever granted.
export function creditTotalsLine(t: CreditTotals, currency: string): string | null {
  if (t.total_granted <= 0) return null
  const parts = [`Granted ${formatCents(t.total_granted, currency)}`, `Used by invoices ${formatCents(t.total_used, currency)}`]
  if (t.total_expired > 0) parts.push(`Expired ${formatCents(t.total_expired, currency)}`)
  if ((t.total_revoked ?? 0) > 0) parts.push(`Removed ${formatCents(t.total_revoked ?? 0, currency)}`)
  if ((t.total_deducted ?? 0) > 0) parts.push(`Deducted ${formatCents(t.total_deducted ?? 0, currency)}`)
  return parts.join(' · ')
}

export interface GrantRow {
  amount_cents: number
  consumed_cents: number
  remaining_cents: number
  // Parts of consumed_cents that paid for nothing: credit that expired, credit
  // that a credit note took back (a refunded top-up or a lost dispute), and
  // credit that an operator deducted.
  expired_cents?: number
  revoked_cents?: number
  deducted_cents?: number
  expires_at?: string
}

export type GrantState = 'active' | 'used_up' | 'expired' | 'revoked' | 'deducted'

// grantState says what became of a grant. With nothing left it is:
//
// - "expired" if a part was lost to time, also when other parts were taken back
// - "revoked" if a credit note took the rest (a refunded top-up or a lost
//   dispute)
// - "deducted" if an operator deducted all of it
// - "used up" if invoices used some of it
//
// A grant with credit left is "expired" after expires_at, even if the server
// has not written it off yet. At that very moment it still counts, as on the
// server. Without the current time it is "active".
export function grantState(g: GrantRow, nowMs: number | undefined): GrantState {
  if (g.remaining_cents > 0) {
    return nowMs !== undefined && g.expires_at && Date.parse(g.expires_at) < nowMs ? 'expired' : 'active'
  }
  if ((g.expired_cents ?? 0) > 0) return 'expired'
  if ((g.revoked_cents ?? 0) > 0) return 'revoked'
  if ((g.deducted_cents ?? 0) > 0 && grantUsedCents(g) <= 0) return 'deducted'
  return 'used_up'
}

// grantUsedCents is what invoices really used.
export function grantUsedCents(g: GrantRow): number {
  return g.consumed_cents - (g.expired_cents ?? 0) - (g.revoked_cents ?? 0) - (g.deducted_cents ?? 0)
}

// grantRevokedLine is the line for a part that a credit note took back:
// "Removed $60.00". It is null if there is none, or if it was all, which the
// badge says.
export function grantRevokedLine(g: GrantRow & { currency: string }): string | null {
  const revoked = g.revoked_cents ?? 0
  if (revoked <= 0 || grantState(g, undefined) === 'revoked') return null
  return `Removed ${formatCents(revoked, g.currency)}`
}

// splitGrants puts grants with credit left apart from the others, which are
// behind a button. Each list keeps the server's order.
export function splitGrants<T extends GrantRow>(grants: readonly T[], nowMs: number | undefined): { active: T[]; finished: T[] } {
  const active: T[] = []
  const finished: T[] = []
  for (const g of grants) (grantState(g, nowMs) === 'active' ? active : finished).push(g)
  return { active, finished }
}

// invoiceCreditNote says why less is due than the total: "$500.00 credit
// applied · $4,160.00 due". Null if no credit was used.
export function invoiceCreditNote(inv: {
  credits_applied_cents?: number
  amount_due_cents: number
  currency: string
}): string | null {
  const applied = inv.credits_applied_cents ?? 0
  if (applied <= 0) return null
  return `${formatCents(applied, inv.currency)} credit applied · ${formatCents(inv.amount_due_cents, inv.currency)} due`
}

// ledgerEntryLabel names the kind of an entry. "usage" means credit that paid
// an invoice.
export function ledgerEntryLabel(entryType: string): string {
  switch (entryType) {
    case 'grant': return 'Grant'
    case 'usage': return 'Applied'
    case 'expiry': return 'Expired'
    case 'adjustment': return 'Adjustment'
    default: return entryType ? entryType[0].toUpperCase() + entryType.slice(1).replace(/_/g, ' ') : ''
  }
}

// ledgerEntryTitle is the text of an entry. For expired and used credit the
// server writes a long text with IDs, so show only the kind. The Credits page
// shows the whole text. What an operator wrote is always shown.
export function ledgerEntryTitle(e: { entry_type: string; description?: string }): string {
  if (e.entry_type === 'expiry' || e.entry_type === 'usage') return ledgerEntryLabel(e.entry_type)
  return e.description || ledgerEntryLabel(e.entry_type)
}

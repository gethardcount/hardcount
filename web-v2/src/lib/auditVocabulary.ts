import { formatRate, formatRateBare, type AuditEntry } from './api'
import { formatCents, formatCentsBare } from './money'

// Audit-log display vocabulary — the frontend half of the ADR-090 contract.
//
// The backend's action / resource_type wire strings are FROZEN (ADR-090 §2):
// historical rows, the /audit-logs filter dropdowns and these maps all key on
// them. That makes this file a MIRROR of what the Go writers emit, and a
// mirror can drift: before this sweep, every ADR-081 membership and auth event
// (member.joined, login, mode_changed, …) fell through to the default arm and
// rendered as a raw dotted string like "member.joined sagar@example.com", and
// member.removed, which signs the member out of that workspace, got no destructive
// styling at all.
//
// The list below was swept from the actual .Log / .LogInTx call sites. When you
// add a writer, add its action here. Kept separate from AuditLog.tsx so it is
// unit-testable without mounting React.

/**
 * describeAction renders one audit row's headline. The actor is rendered
 * separately by the page, so these strings describe the ACTION, not who did it.
 */
// Bulk data egress (action=export, ADR-090) names the resource that LEFT, so the
// row reads "Exported customers (CSV)" rather than a raw wire string. The row
// carries no resource_id — a bulk export has no single subject — so the
// resource_type is the whole story.
const EXPORTED_RESOURCE_LABELS: Record<string, string> = {
  customer: 'customers',
  invoice: 'invoices',
  subscription: 'subscriptions',
  usage_event: 'usage events',
  audit_log: 'the audit log',
}

function isTopupRow(entry: AuditEntry): boolean {
  return entry.resource_type === 'invoice' && entry.metadata?.billing_reason === 'topup'
}

export function describeAction(entry: AuditEntry): string {
  const label = entry.resource_label || ''
  // Some audit rows carry the meaningful discriminator in metadata.action
  // (a scheduled plan change's item_plan_changed) — surface it cleanly
  // instead of dumping the raw dotted action.
  const metaAction = (entry.metadata?.action as string) || ''
  switch (entry.action) {
    case 'export':
      return `Exported ${EXPORTED_RESOURCE_LABELS[entry.resource_type] ?? entry.resource_type} (CSV)`
    case 'create':
      if (entry.resource_type === 'payment_method') return `Added ${label || 'card'}`
      if (entry.resource_type === 'api_key') return `Created API key${label ? ` "${label}"` : ''}`
      if (entry.resource_type === 'webhook_endpoint') return `Created webhook endpoint${label ? ` ${label}` : ''}`
      if (entry.resource_type === 'stripe_credentials') return `Connected Stripe (${(entry.metadata?.livemode as boolean) ? 'live' : 'test'})`
      return `Created ${label || entry.resource_type}`
    case 'update':
      // Sub-action discriminator for the update bucket: surface a
      // descriptive label per metadata.action when the bucket carries
      // a known transition. Falls through to generic "Updated X" for
      // anything not enumerated.
      if (entry.resource_type === 'invoice' && metaAction === 'marked_uncollectible') return `Marked ${label || 'invoice'} uncollectible`
      if (entry.resource_type === 'invoice' && metaAction === 'payment_recorded') return `Recorded offline payment on ${label || 'invoice'}`
      if (entry.resource_type === 'invoice' && metaAction === 'portal_pay_attempted') return `Customer paid ${label || 'invoice'} via portal`
      if (entry.resource_type === 'customer' && metaAction === 'profile_updated') return `Updated profile${label ? ` for ${label}` : ''}`
      if (entry.resource_type === 'customer' && metaAction === 'billing_profile_upserted') return `Updated billing profile${label ? ` for ${label}` : ''}`
      // The operator-driven "send a payment-setup link" row lands in the
      // update/customer bucket (paymentmethods.Handler). The engine-fired one
      // (trigger finalize_no_pm) is written only by earlier releases and kept
      // so those rows still read. Neither carries the recipient address —
      // customer PII must not enter the append-only log (TestAudit_NoCustomerPIIInMetadata);
      // the email outbox is the delivery record.
      if (entry.resource_type === 'customer' && metaAction === 'setup_link_sent') {
        return entry.metadata?.trigger === 'finalize_no_pm'
          ? `Emailed a payment-method setup link${label ? ` to ${label}` : ''} (invoice finalized with no card on file)`
          : `Sent a payment-method setup link${label ? ` to ${label}` : ''}`
      }
      if (entry.resource_type === 'payment_method' && metaAction === 'default_changed') return `Set ${label || 'card'} as default`
      // Written only by earlier releases, which could schedule a cancel for
      // the period's end and change a subscription's items at once. Kept so
      // those rows still read.
      if (entry.resource_type === 'subscription' && metaAction === 'cancel_cleared') return `Cleared scheduled cancellation${label ? ` on ${label}` : ''}`
      if (entry.resource_type === 'subscription' && metaAction === 'item_added') return `Added item${label ? ` to ${label}` : ''}`
      if (entry.resource_type === 'subscription' && metaAction === 'item_removed') return `Removed item${label ? ` from ${label}` : ''}`
      if (entry.resource_type === 'setting' && metaAction === 'settings_updated') {
        const n = entry.metadata?.changed ? Object.keys(entry.metadata.changed as Record<string, unknown>).length : 0
        return n > 0 ? `Updated settings (${n} field${n === 1 ? '' : 's'})` : 'Updated settings'
      }
      if (entry.resource_type === 'dunning_run' && metaAction === 'resolved') return `Resolved payment retries (${entry.metadata?.resolution})`
      if (entry.resource_type === 'webhook_event' && metaAction === 'replayed') return `Replayed webhook event`
      if (entry.resource_type === 'stripe_credentials' && metaAction === 'webhook_secret_set') return `Set Stripe webhook secret (${(entry.metadata?.livemode as boolean) ? 'live' : 'test'})`
      return `Updated ${label || entry.resource_type}`
    case 'delete':
      if (entry.resource_type === 'payment_method') return `Removed ${label || 'card'}`
      if (entry.resource_type === 'webhook_endpoint') return `Deleted webhook endpoint`
      if (entry.resource_type === 'stripe_credentials') return `Disconnected Stripe (${(entry.metadata?.livemode as boolean) ? 'live' : 'test'})`
      return `Deleted ${label || entry.resource_type}`
    // Written only by earlier releases, when a draft subscription was
    // activated. Kept so those rows still read.
    case 'activate': return `Activated ${label || 'subscription'}`
    case 'cancel': return `Canceled ${label || 'subscription'}`
    case 'finalize': return `Finalized ${label || 'invoice'}`
    // A top-up's row says so (metadata.billing_reason): it has no number, its
    // email is its payment link, and voiding it withdraws it.
    case 'void': return isTopupRow(entry) ? 'Withdrew a top-up' : `Voided ${label || 'invoice'}`
    case 'collect': return `Collected payment on ${label || 'invoice'}`
    case 'send': return isTopupRow(entry) ? 'Emailed a top-up link' : `Emailed ${label || 'invoice'}`
    case 'refund': return `Refunded ${label || 'invoice'}`
    case 'retry_tax': return `Retried tax on ${label || 'invoice'}`
    case 'issue': return `Issued ${label || 'credit note'}`
    case 'resolve': return `Resolved ${label || 'payment retries'}`
    case 'grant': return `Granted credit${label ? ` to ${label}` : ''}`
    case 'adjust': return `Adjusted credits${label ? ` for ${label}` : ''}`
    case 'credit.adjustment': return `Adjusted credits${label ? ` for ${label}` : ''}`
    case 'credit.deduction': return `Deducted credit${label ? ` from ${label}` : ''}`
    case 'credit_note.issued': return `Issued credit note ${label}`
    case 'subscription.item_updated':
      // A plan change is scheduled for the period's end. A row with
      // immediate, and a quantity change, were written only by earlier
      // releases, which changed items at once; kept so those rows still
      // read, without the plan or quantity they carry.
      if (metaAction === 'item_plan_changed' && entry.metadata?.immediate === true) return `Changed plan${label ? ` for ${label}` : ''}`
      if (metaAction === 'item_plan_changed') return `Scheduled plan change${label ? ` for ${label}` : ''}`
      if (metaAction === 'item_quantity_changed') return `Changed quantity${label ? ` for ${label}` : ''}`
      return `Updated item${label ? ` on ${label}` : ''}`
    case 'subscription.proration_failed': return `Proration failed${label ? ` on ${label}` : ''}`
    case 'subscription.pending_change_applied': return `Applied scheduled change${label ? ` to ${label}` : ''}`
    case 'subscription.threshold_crossed': return `Billing threshold crossed${label ? ` on ${label}` : ''}`
    case 'subscription.threshold_deferred': return `Billing threshold deferred${label ? ` on ${label}` : ''}`
    case 'subscription.net_negative_usage': return `Usage below zero billed as zero${label ? ` on ${label}` : ''}`
    case 'revoke': return `Revoked API key${label ? ` "${label}"` : ''}`
    case 'rotate':
      if (entry.resource_type === 'api_key') return `Rotated API key${label ? ` "${label}"` : ''}`
      if (entry.resource_type === 'webhook_endpoint') return `Rotated webhook secret`
      if (entry.resource_type === 'stripe_credentials') return `Rotated Stripe webhook secret`
      if (entry.resource_type === 'invoice') return `Rotated hosted-invoice link${label ? ` for ${label}` : ''}`
      return `Rotated ${label || entry.resource_type}`
    case 'run': return 'Billing cycle executed'
    case 'change_plan': return `Changed plan${label ? ` for ${label}` : ''}`

    // Team membership (ADR-081). resource_type is 'user'; resource_label is the
    // invitee/member email where one is known, '' on revoke/remove.
    case 'member.invited': return `Invited ${label || 'a team member'}`
    case 'member.joined': return `Joined the team${label ? ` (${label})` : ''}`
    case 'member.invite_revoked': return 'Revoked a team invitation'
    case 'member.removed': return 'Removed a team member'

    // Dashboard auth events (ADR-011). Actor is the operator (or 'system' for a
    // reset request, which any unauthenticated party can trigger).
    case 'login': return 'Signed in'
    case 'logout': return 'Signed out'
    case 'mode_changed': return `Switched to ${(entry.metadata?.livemode as boolean) ? 'live' : 'test'} mode`
    case 'password_reset_requested': return `Requested a password reset${label ? ` for ${label}` : ''}`
    case 'password_reset_completed': return 'Completed a password reset'

    default: return `${entry.action.replace(/_/g, ' ')} ${label || entry.resource_type}`
  }
}

// Destructive or irreversible actions — rendered with the danger accent.
// member.removed belongs here: it strips a person's access and signs them out
// of that workspace, which is as consequential as revoking an API key.
export const HIGH_SEVERITY = new Set([
  'void', 'cancel', 'delete', 'revoke', 'credit.deduction', 'refund',
  'member.removed',
])

// Money-moving or security-relevant, but not destructive.
export const MEDIUM_SEVERITY = new Set([
  'finalize', 'grant', 'issue', 'credit_note.issued', 'change_plan',
  'subscription.item_updated', 'collect',
  'member.invite_revoked', 'password_reset_completed',
  // A bulk export copies an entire tenant's customer PII / invoices / usage out
  // of the system. It is the only READ Hardcount records at all (ADR-090 §7), and it
  // is the row an auditor scans for — it must not render as an unaccented,
  // routine-looking line.
  'export',
])

/**
 * resourceLink is the "View" target for a row. Returns null when the resource
 * has no detail page — rendering a link to a route that doesn't exist would
 * land the operator on a blank screen.
 */
export function resourceLink(entry: AuditEntry): string | null {
  // Guard the empty-resource_id case — some audit rows (e.g. tenant-scope
  // events, or events written before a child resource exists) carry an
  // empty resource_id, and rendering "View" → /customers/ would land the
  // user on a broken page.
  if (!entry.resource_id) return null
  switch (entry.resource_type) {
    case 'invoice': return `/invoices/${entry.resource_id}`
    case 'customer': return `/customers/${entry.resource_id}`
    // A subscription has no page of its own: its customer's page shows the
    // plan. Its audit rows name the customer in metadata.
    case 'subscription': return typeof entry.metadata?.customer_id === 'string' && entry.metadata.customer_id ? `/customers/${entry.metadata.customer_id}` : null
    case 'plan': return `/plans/${entry.resource_id}`
    case 'meter': return `/meters/${entry.resource_id}`
    default: return null
  }
}

// Fallbacks for an empty tenant: without any audit rows the /filters endpoint
// returns [], leaving the dropdowns blank. These lists give a new tenant the
// common vocabulary (it's a hint, not a contract — the server list REPLACES
// them wholesale as soon as it is non-empty), so they mirror what the writers
// actually emit rather than an arbitrary subset.
export const DEFAULT_RESOURCE_TYPES = [
  'customer', 'subscription', 'invoice', 'plan', 'meter',
  'credit', 'credit_note', 'api_key', 'billing', 'billing_profile',
  'payment_method',
  'webhook_endpoint', 'webhook_event', 'stripe_credentials',
  'plan_price',
  // Emitted by the ADR-090 in-tx writers. (The dropdown normally comes from
  // /filters — these only matter as the empty-log fallback.) Historical rows
  // from the retired catch-all used the hyphenated 'provider-cost'; the
  // snake_case form is the one every writer emits now.
  'provider_cost', 'recipe', 'tenant', 'user',
  // 'setting' — tenant settings saves (tenant/settings.go).
  // 'usage_event' — operator usage backfill (usage/service.go).
  'setting', 'usage_event',
  // Only ever appears on export rows.
  'audit_log',
]

// The filter's fallback while the account's log is empty or its actions have
// not loaded. Otherwise the filter lists the actions the account has recorded
// (GET /v1/audit-log/filters), a retired one such as 'activate' among them.
export const DEFAULT_ACTIONS = [
  'create', 'update', 'delete', 'cancel',
  'finalize', 'void', 'run', 'grant', 'revoke',
  // Read egress — the CSV exports. The only action that records a READ, and the
  // one an auditor asks for by name.
  'export',
  // The rest of the emitted vocabulary. The old list stopped at 'revoke', so a
  // fresh tenant's dropdown silently omitted every invoice money action, the
  // credit ledger, membership and auth.
  'refund', 'collect', 'send', 'retry_tax', 'rotate',
  'credit.adjustment', 'credit.deduction', 'credit_note.issued',
  'subscription.item_updated', 'subscription.pending_change_applied',
  'subscription.proration_failed', 'subscription.net_negative_usage',
  'member.invited', 'member.joined', 'member.invite_revoked', 'member.removed',
  'login', 'logout', 'mode_changed',
  'password_reset_requested', 'password_reset_completed',
]

// auditAmount renders one *_cents metadata value. Invoice, payment, credit
// note and credit rows record their currency beside the amount, so the amount
// is shown in it (credit rows since ADR-129). A row that records none, such
// as a credit row written before, is shown without a symbol, never with the
// workspace's. A string value is a decimal per-unit rate ("0.0003" cents),
// shown at full precision.
export function auditAmount(value: number | string, currency: unknown): string {
  const c = typeof currency === 'string' && currency !== '' ? currency : null
  if (typeof value === 'string') return c ? formatRate(value, c) : formatRateBare(value)
  return c ? formatCents(value, c) : formatCentsBare(value)
}

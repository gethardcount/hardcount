import { formatRate, formatRateBare, type AuditEntry } from './api'
import { formatCents, formatCentsBare } from './money'

// The words for the audit log. The server's names for actions and things never
// change, because old rows have them (ADR-090). If the server gets a new
// action, add it here, or its row shows the bare name. This is not in
// AuditLog.tsx so that it can be tested without React.

// Names for what was exported, so that the row says "Exported customers (CSV)".
// Such a row has no single record.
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

// What only older releases wrote about a subscription, as an action or as the
// metadata action of an update. Such a row says "Recorded in an earlier
// release", and opening it shows its facts.
// TestSubscriptionAuditWriters_UseDomainConstants fails if the server writes
// one of these again.
export const EARLIER_RELEASE_SUBSCRIPTION_ACTIONS = new Set([
  'activate', 'subscription.item_updated', 'subscription.net_negative_usage', 'subscription.pending_change_applied',
  'subscription.proration_failed', 'subscription.threshold_crossed', 'subscription.threshold_deferred',
])
export const EARLIER_RELEASE_SUBSCRIPTION_UPDATES = new Set([
  'billing_retried', 'billing_thresholds_cleared', 'billing_thresholds_set', 'cancel_cleared',
  'cancel_pending_item_plan_change', 'cancel_scheduled', 'collection_paused',
  'collection_resumed', 'item_added', 'item_removed', 'trial_ended', 'trial_extended',
])

// describeAction returns the title of a row: what was done. The page shows who
// did it.
export function describeAction(entry: AuditEntry): string {
  const label = entry.resource_label || ''
  // Some rows say what really happened in metadata.action, such as
  // payment_recorded.
  const metaAction = (entry.metadata?.action as string) || ''
  if (EARLIER_RELEASE_SUBSCRIPTION_ACTIONS.has(entry.action)
    || (entry.action === 'update' && entry.resource_type === 'subscription' && EARLIER_RELEASE_SUBSCRIPTION_UPDATES.has(metaAction))) {
    return `Recorded in an earlier release${label ? ` for ${label}` : ''}`
  }
  switch (entry.action) {
    case 'export':
      return `Exported ${EXPORTED_RESOURCE_LABELS[entry.resource_type] ?? entry.resource_type} (CSV)`
    case 'create':
      if (entry.resource_type === 'payment_method') return `Added ${label || 'card'}`
      if (entry.resource_type === 'api_key') return `Created API key${label ? ` "${label}"` : ''}`
      if (entry.resource_type === 'webhook_endpoint') return `Created webhook endpoint${label ? ` ${label}` : ''}`
      if (entry.resource_type === 'stripe_credentials') return `Connected Stripe (${(entry.metadata?.livemode as boolean) ? 'live' : 'test'})`
      if (entry.resource_type === 'subscription') return `Started a customer's plan${label ? `: ${label}` : ''}`
      return `Created ${label || entry.resource_type}`
    case 'update':
      // Words for a known metadata.action. Any other update says only "Updated
      // X".
      if (entry.resource_type === 'invoice' && metaAction === 'marked_uncollectible') return `Marked ${label || 'invoice'} uncollectible`
      if (entry.resource_type === 'invoice' && metaAction === 'payment_recorded') return `Recorded offline payment on ${label || 'invoice'}`
      if (entry.resource_type === 'invoice' && metaAction === 'portal_pay_attempted') return `Customer paid ${label || 'invoice'} via portal`
      if (entry.resource_type === 'customer' && metaAction === 'profile_updated') return `Updated profile${label ? ` for ${label}` : ''}`
      if (entry.resource_type === 'customer' && metaAction === 'billing_profile_upserted') return `Updated billing profile${label ? ` for ${label}` : ''}`
      // Someone sent the customer a link to enter a card. Rows with the trigger
      // finalize_no_pm are from older releases, where Hardcount sent it by
      // itself. Neither kind of row has the email address, because nothing can
      // be deleted from this log and it must hold no personal data
      // (TestAudit_NoCustomerPIIInMetadata). The address is with the sent
      // emails.
      if (entry.resource_type === 'customer' && metaAction === 'setup_link_sent') {
        return entry.metadata?.trigger === 'finalize_no_pm'
          ? `Emailed a payment-method setup link${label ? ` to ${label}` : ''} (invoice finalized with no card on file)`
          : `Sent a payment-method setup link${label ? ` to ${label}` : ''}`
      }
      if (entry.resource_type === 'payment_method' && metaAction === 'default_changed') return `Set ${label || 'card'} as default`
      if (entry.resource_type === 'setting' && metaAction === 'settings_updated') {
        const n = entry.metadata?.changed ? Object.keys(entry.metadata.changed as Record<string, unknown>).length : 0
        return n > 0 ? `Updated settings (${n} field${n === 1 ? '' : 's'})` : 'Updated settings'
      }
      if (entry.resource_type === 'dunning_run' && metaAction === 'resolved') return `Resolved payment retries (${entry.metadata?.resolution})`
      if (entry.resource_type === 'webhook_event' && metaAction === 'replayed') return 'Resent a webhook event'
      if (entry.resource_type === 'webhook_delivery' && metaAction === 'replayed_to_endpoint') return 'Resent a webhook delivery'
      if (entry.resource_type === 'stripe_credentials' && metaAction === 'webhook_secret_set') return `Set Stripe webhook secret (${(entry.metadata?.livemode as boolean) ? 'live' : 'test'})`
      return `Updated ${label || entry.resource_type}`
    case 'delete':
      if (entry.resource_type === 'payment_method') return `Removed ${label || 'card'}`
      if (entry.resource_type === 'webhook_endpoint') return `Deleted webhook endpoint`
      if (entry.resource_type === 'stripe_credentials') return `Disconnected Stripe (${(entry.metadata?.livemode as boolean) ? 'live' : 'test'})`
      return `Deleted ${label || entry.resource_type}`
    // Only a subscription can be canceled. The label is its plan's name, or its
    // ID in rows from v0.16.1 or older.
    case 'cancel': return `Ended a customer's plan${label ? `: ${label}` : ''}`
    case 'finalize': return `Finalized ${label || 'invoice'}`
    // The row of a top-up says so in metadata.billing_reason. It has no number,
    // and voiding it withdraws it.
    case 'void': return isTopupRow(entry) ? 'Withdrew a top-up' : `Voided ${label || 'invoice'}`
    case 'collect': return `Collected payment on ${label || 'invoice'}`
    case 'send': return isTopupRow(entry) ? 'Emailed a top-up link' : `Emailed ${label || 'invoice'}`
    case 'refund': return `Refunded ${label || 'invoice'}`
    // Only from older releases, which had a Retry tax button.
    case 'retry_tax': return `Retried tax on ${label || 'invoice'}`
    case 'issue': return `Issued ${label || 'credit note'}`
    case 'resolve': return `Resolved ${label || 'payment retries'}`
    case 'grant': return `Granted credit${label ? ` to ${label}` : ''}`
    case 'adjust': return `Adjusted credits${label ? ` for ${label}` : ''}`
    case 'credit.adjustment': return `Adjusted credits${label ? ` for ${label}` : ''}`
    case 'credit.deduction': return `Deducted credit${label ? ` from ${label}` : ''}`
    case 'credit_note.issued': return `Issued credit note ${label}`
    case 'revoke': return `Revoked API key${label ? ` "${label}"` : ''}`
    case 'rotate':
      if (entry.resource_type === 'api_key') return `Rotated API key${label ? ` "${label}"` : ''}`
      if (entry.resource_type === 'webhook_endpoint') return `Rotated webhook secret`
      if (entry.resource_type === 'stripe_credentials') return `Rotated Stripe webhook secret`
      if (entry.resource_type === 'invoice') return `Rotated hosted-invoice link${label ? ` for ${label}` : ''}`
      return `Rotated ${label || entry.resource_type}`
    case 'run': return 'Billing cycle executed'
    case 'change_plan': return `Changed plan${label ? ` for ${label}` : ''}`

    // Team members (ADR-081). The label is the person's email, if it is known.
    // The two about invites are only from an older release.
    case 'member.invited': return `Invited ${label || 'a team member'}`
    case 'member.joined':
      if (entry.metadata?.via === 'command') return `Added ${label || 'a team member'} on the server`
      return `Joined the team${label ? ` (${label})` : ''}`
    case 'member.invite_revoked': return 'Revoked a team invitation'
    case 'member.removed': return 'Removed a team member'

    // Signing in and out (ADR-011). Anyone can ask for a password reset, so
    // there the actor is 'system'.
    case 'login': return 'Signed in'
    case 'logout': return 'Signed out'
    case 'mode_changed': return `Switched to ${(entry.metadata?.livemode as boolean) ? 'live' : 'test'} mode`
    case 'password_reset_requested':
      if (entry.metadata?.via === 'command') return `Made a password link on the server${label ? ` for ${label}` : ''}`
      return `Requested a password reset${label ? ` for ${label}` : ''}`
    case 'password_reset_completed': return 'Completed a password reset'

    default: return `${entry.action.replace(/_/g, ' ')} ${label || entry.resource_type}`
  }
}

// Actions that destroy something or cannot be undone, shown in red. Removing a
// member is one, because it signs the person out at once.
export const HIGH_SEVERITY = new Set([
  'void', 'cancel', 'delete', 'revoke', 'credit.deduction', 'refund',
  'member.removed',
])

// Actions about money or security that destroy nothing
export const MEDIUM_SEVERITY = new Set([
  'finalize', 'grant', 'issue', 'credit_note.issued', 'change_plan', 'collect',
  'member.invite_revoked', 'password_reset_completed',
  // An export takes the data of all customers out of the system. It is the one
  // kind of reading that is recorded, and must be easy to see (ADR-090).
  'export',
])

/** resourceLink returns the page for a row, or null if there is none. */
export function resourceLink(entry: AuditEntry): string | null {
  // Some rows have no ID. A link without one would go to the wrong page.
  if (!entry.resource_id) return null
  switch (entry.resource_type) {
    case 'invoice': return `/invoices/${entry.resource_id}`
    case 'customer': return `/customers/${entry.resource_id}`
    // A subscription has no page, so go to its customer, whose ID is in the
    // metadata.
    case 'subscription': return typeof entry.metadata?.customer_id === 'string' && entry.metadata.customer_id ? `/customers/${entry.metadata.customer_id}` : null
    case 'plan': return `/plans/${entry.resource_id}`
    case 'meter': return `/meters/${entry.resource_id}`
    default: return null
  }
}

// The choices of the two filters.
// TestAuditFilterLists_HoldEveryValueTheCodeWrites (internal/arch) fails if one
// is missing that the server writes. Values from older releases are not
// offered, but their rows are shown.
export const AUDIT_RESOURCE_TYPES = [
  'customer', 'subscription', 'invoice', 'plan', 'plan_price', 'meter',
  'credit', 'credit_note', 'billing', 'payment_method',
  'api_key', 'webhook_endpoint', 'webhook_event', 'webhook_delivery',
  'stripe_credentials', 'provider_cost', 'tenant', 'user', 'setting',
  // Only for exports.
  'usage_event', 'audit_log',
]

export const AUDIT_ACTIONS = [
  'create', 'update', 'delete', 'cancel',
  'finalize', 'void', 'run', 'grant', 'revoke',
  'export', 'collect', 'send', 'rotate',
  'credit.adjustment', 'credit.deduction', 'credit_note.issued',
  'member.joined', 'member.removed',
  'login', 'logout', 'mode_changed',
  'password_reset_requested', 'password_reset_completed',
]

// auditAmount shows an amount from the metadata. Most rows have the currency
// beside it. Without one, as in old rows about credit, show no currency and
// never guess. Text is a price of one unit, such as "0.0003" cents, and is
// shown with every digit.
export function auditAmount(value: number | string, currency: unknown): string {
  const c = typeof currency === 'string' && currency !== '' ? currency : null
  if (typeof value === 'string') return c ? formatRate(value, c) : formatRateBare(value)
  return c ? formatCents(value, c) : formatCentsBare(value)
}

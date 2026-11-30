import { useState, type ReactNode } from 'react'
import { invoiceLabel } from '@/lib/invoiceDocument'
import { useQuery } from '@tanstack/react-query'
import { Link } from 'react-router-dom'
import { AlertTriangle, AlertCircle, Info, ExternalLink, Calendar } from 'lucide-react'
import { api, formatCents, type Invoice } from '@/lib/api'
import { SendSetupLinkDialog } from '@/components/SendSetupLinkDialog'
import type { AttentionAction } from '@/lib/gen/schemas/attentionAction'
import { formatDate, formatDateTime } from '@/lib/api'
import { timeAgo, isOlderThan, type EffectiveNow } from '@/lib/effectiveNow'
import { Callout } from '@/components/Callout'
import { toneForSeverity } from '@/lib/calloutTone'
import { attentionReasonLabel, supportCodeLine } from '@/lib/attentionLabels'
import { dueByShown, genericActions, messageLines, stripePaymentUrl } from '@/lib/invoiceNotice'
import { useAuth } from '@/contexts/AuthContext'
import { Button } from '@/components/ui/button'
import { invoiceDueCents, openForPayment } from '@/lib/invoiceTerminal'

// InvoiceAttention is the unified "this invoice needs operator
// attention" notice, drawn with the shared Callout. Reads server-derived
// invoice.attention and renders nothing when absent (healthy or
// terminal-state): reason label as the title, the server's sentence (plus
// up to two more lines), prescribed actions, and a collapsed Details
// holding the server's explanation and the support code.
//
// Stays purely presentational: the typed reason / action / severity
// codes come from the server via ADR-009. Adding a new code on the
// server doesn't require touching this component (the default action
// renderer covers any AttentionAction).
export function InvoiceAttention({
  invoice,
  onRetryTax,
  onChargeNow,
  onSendReminder,
  onVoidInvoice,
  onCopyPaymentLink,
  onRecordPayment,
  acting,
  retrying,
  charging,
  sending,
  now,
  extraActions,
  className = 'mb-6',
}: {
  invoice: Invoice
  onRetryTax?: () => void
  onChargeNow?: () => void
  onSendReminder?: () => void
  // Opens the invoice's existing void confirmation. Surfaced only on an
  // amount below Stripe's minimum charge, which Stripe will never charge.
  onVoidInvoice?: () => void
  // The page's own copy-link and record-payment actions, the ones its menu
  // calls (offered on an unpaid top-up).
  onCopyPaymentLink?: () => void
  onRecordPayment?: () => void
  // True while the page runs an action: the notice's buttons wait, as the
  // menu's do.
  acting?: boolean
  retrying?: boolean
  charging?: boolean
  sending?: boolean
  // The invoice's now, from useNowResolver()(invoice), for "since X ago".
  // While it is not known (undefined), "since" is not drawn.
  now: EffectiveNow | undefined
  // Buttons the page draws after the server's own generic ones: the record
  // actions the notice names (record_stripe_refund, record_dispute_loss),
  // and the refunds made in Stripe that Hardcount flagged (ADR-134), which
  // can ride on another reason's notice (a payment anomaly). Rendered only
  // when the page passes something.
  extraActions?: ReactNode
  className?: string
}) {
  const att = invoice.attention
  if (!att) return null

  const tone = toneForSeverity(att.severity)
  const Icon = severityIcons[att.severity] ?? Info
  const supportCode = supportCodeLine(att.code)

  return (
    <Callout
      tone={tone}
      icon={Icon}
      className={className}
      title={
        <span className="flex flex-wrap items-center gap-2">
          {attentionReasonLabel(att.reason, att.code)}
          {/* `since` reads as duration but is sourced from
              inv.UpdatedAt — for fresh invoices that's the
              finalize moment. Hide for the first 24h to avoid the
              misleading "since 5m ago" copy on a just-finalized
              invoice; surface only when the state has actually
              persisted long enough to matter. */}
          {att.since && now !== undefined && isOlderThan(att.since, 24 * 60 * 60 * 1000, now) && (
            <span className="text-xs font-normal text-muted-foreground">
              · since {timeAgo(att.since, now)}
            </span>
          )}
        </span>
      }
      actions={genericActions(att.actions).length > 0 || extraActions ? (
        // A disabled fieldset disables every button inside it.
        <fieldset disabled={acting} className="contents">
          {genericActions(att.actions).map((action, idx) => (
            <ActionButton
              key={action.code}
              action={action.code}
              label={action.label}
              primary={idx === 0}
              invoice={invoice}
              onRetryTax={onRetryTax}
              onChargeNow={onChargeNow}
              onSendReminder={onSendReminder}
              onVoidInvoice={onVoidInvoice}
              onCopyPaymentLink={onCopyPaymentLink}
              onRecordPayment={onRecordPayment}
              retrying={retrying}
              charging={charging}
              sending={sending}
            />
          ))}
          {extraActions}
          {/* att.doc_url is not rendered: the pages it points at are not
              published yet, so a "Learn more" button would open a dead
              link. Restore the button when they exist. */}
        </fieldset>
      ) : undefined}
      // Details (ADR-025): Hardcount's own framing (att.detail) as plain text,
      // then the support code. The code used to sit on screen in grey mono
      // under the buttons; it only helps support, so it lives here, where a
      // screenshot of the opened notice still carries it.
      details={att.detail || supportCode ? (
        <>
          {att.detail && <p className="whitespace-pre-wrap break-words">{att.detail}</p>}
          {supportCode && <p>{supportCode}</p>}
        </>
      ) : undefined}
      // "Provider response" is the literal upstream payload from a third
      // party (Stripe etc.), kept in its own disclosure so an operator never
      // wonders "is this Hardcount talking or Stripe?". Populated only when we
      // actually called the provider.
      footer={att.provider_response ? (
        <details className="pt-1 text-xs text-muted-foreground">
          <summary className="cursor-pointer hover:text-foreground">
            Provider response
          </summary>
          <pre className="mt-2 p-2 bg-muted/50 rounded text-[10px] font-mono overflow-x-auto whitespace-pre-wrap break-all max-w-xl">
            {att.provider_response}
          </pre>
        </details>
      ) : undefined}
    >
      {/* The sentence is SERVER-OWNED: a second hardcoded copy here would
          drift from it and repeat the promise twice in one notice. Further
          lines (such as the setup-link email; up to two in all)
          come after newlines and are shown, never folded into Details: they
          carry money or the next step. */}
      {messageLines(att.message).map((line, i) => (
        <p key={i} className={i === 0 ? 'text-foreground' : undefined}>{line}</p>
      ))}
      {att.next_attempt_at && (
        <p className="text-xs text-muted-foreground flex items-center gap-1.5">
          <Calendar size={11} className="shrink-0" />
          Next automatic retry: <span className="text-foreground">{formatDateTime(att.next_attempt_at)}</span>
        </p>
      )}
      {dueByShown(att) && att.due_by && (
        // Date-only on purpose. due_at is computed as
        // finalize_at + net_payment_term_days; that arithmetic
        // carries finalize-time hour precision (e.g. "8:16 PM
        // GMT+5:30") which is meaningless to operators or
        // customers — the deadline is "this calendar date".
        // Stripe's banner uses date-only too.
        <p className="text-xs text-muted-foreground flex items-center gap-1.5">
          <Calendar size={11} className="shrink-0" />
          Due by: <span className="text-foreground">{formatDate(att.due_by)}</span>
        </p>
      )}
    </Callout>
  )
}

// ActionButton dispatches typed action codes to the right UI element.
// edit_billing_profile / review_registration / wait_provider /
// rotate_api_key are link-out actions; retry_tax is server-bound and
// uses the supplied callback. Unknown codes fall through to a labeled
// no-op button so a server-added action doesn't render as broken.
function ActionButton({
  action,
  label,
  primary,
  invoice,
  onRetryTax,
  onChargeNow,
  onSendReminder,
  onVoidInvoice,
  onCopyPaymentLink,
  onRecordPayment,
  retrying,
  charging,
  sending,
}: {
  action: AttentionAction
  label?: string
  primary: boolean
  invoice: Invoice
  onRetryTax?: () => void
  onChargeNow?: () => void
  onSendReminder?: () => void
  onVoidInvoice?: () => void
  onCopyPaymentLink?: () => void
  onRecordPayment?: () => void
  retrying?: boolean
  charging?: boolean
  sending?: boolean
}) {
  const variant = primary ? 'default' : 'outline'
  const display = label ?? defaultLabel(action)

  switch (action) {
    case 'void_invoice':
      // Destructive styling regardless of `primary`: void annuls an invoice,
      // and it is never the primary CTA here (it is appended after whatever
      // the cause banner already recommended). Rendering it in the same
      // neutral outline as "Retry tax" would understate what it does.
      return (
        <Button
          variant="destructive"
          size="sm"
          onClick={onVoidInvoice}
          disabled={!onVoidInvoice}
        >
          {display}
        </Button>
      )
    case 'edit_billing_profile':
    case 'add_payment_method':
      return (
        <Button render={<Link to={`/customers/${invoice.customer_id}`} />} variant={variant} size="sm">
          {display}
        </Button>
      )
    case 'retry_tax':
      return (
        <Button
          variant={variant}
          size="sm"
          onClick={onRetryTax}
          disabled={!onRetryTax || retrying}
        >
          {retrying ? 'Retrying…' : display}
        </Button>
      )
    case 'wait_provider':
      return (
        <Button render={<a href="https://status.stripe.com/" target="_blank" rel="noopener noreferrer" />} variant={variant} size="sm">
          {display}
          <ExternalLink size={12} className="ml-1" />
        </Button>
      )
    case 'rotate_api_key':
      return (
        <Button render={<Link to="/settings" />} variant={variant} size="sm">
          {display}
        </Button>
      )
    case 'review_registration':
      return (
        <Button render={<Link to="/settings" />} variant={variant} size="sm">
          {display}
        </Button>
      )
    case 'connect_tax_provider':
      // Deep-link to Settings → Payments tab. The Payments tab is
      // mode-scoped (see the Settings audit) so landing the operator
      // there in the active mode lets them connect the right
      // credentials without a second mode toggle.
      return (
        <Button render={<Link to="/settings?tab=payments" />} variant={variant} size="sm">
          {display}
        </Button>
      )
    case 'charge_now':
    case 'retry_payment':
      // Same semantic — call the engine to attempt the charge now.
      // retry_payment falls in here because the lower-banner pre-cleanup
      // used the same Collect endpoint; both verbs map to the same
      // `collectMutation` callback the parent owns.
      return (
        <Button
          variant={variant}
          size="sm"
          onClick={onChargeNow}
          disabled={!onChargeNow || charging}
        >
          {charging ? 'Charging…' : display}
        </Button>
      )
    case 'send_reminder':
      return (
        <Button
          variant={variant}
          size="sm"
          onClick={onSendReminder}
          disabled={!onSendReminder || sending}
        >
          {sending ? 'Sending…' : display}
        </Button>
      )
    case 'copy_payment_link':
    case 'record_payment': {
      const onClick = action === 'copy_payment_link' ? onCopyPaymentLink : onRecordPayment
      return (
        <Button variant={variant} size="sm" onClick={onClick} disabled={!onClick}>
          {display}
        </Button>
      )
    }
    case 'update_payment_method':
      return (
        <UpdatePaymentMethodButton
          variant={variant}
          display={display}
          invoice={invoice}
        />
      )
    case 'reconcile_payment':
      // Payment anomaly: the refund or correction is made in Stripe, so the
      // button opens the payment there.
      return <OpenInStripeButton variant={variant} display={display} paymentIntentId={invoice.payment_anomaly_payment_intent_id} />
    default:
      return (
        <Button variant={variant} size="sm" disabled>
          {display}
        </Button>
      )
  }
}

function OpenInStripeButton({ variant, display, paymentIntentId }: { variant: 'default' | 'outline'; display: string; paymentIntentId?: string }) {
  const { user } = useAuth()
  if (!paymentIntentId) {
    return <Button variant={variant} size="sm" disabled>{display}</Button>
  }
  return (
    <Button
      render={<a href={stripePaymentUrl(paymentIntentId, user?.livemode ?? false)} target="_blank" rel="noopener noreferrer" />}
      variant={variant}
      size="sm"
    >
      {display}
      <ExternalLink size={12} className="ml-1" />
    </Button>
  )
}

// UpdatePaymentMethodButton opens the shared SendSetupLinkDialog
// pre-loaded with invoice context — the customer hits an invoice
// they couldn't pay, operator nudges them with an email that
// references the specific invoice + amount due. Migrated from the
// legacy "open Stripe URL in operator's tab" flow (Path B in the
// old triple-flow audit) to the unified Path A backend so all PM
// link sends go through one service + one template + one audit row
// shape.
function UpdatePaymentMethodButton({ variant, display, invoice }: { variant: 'default' | 'outline'; display: string; invoice: Invoice }) {
  const [open, setOpen] = useState(false)
  // Lazy customer fetch: only triggers when the dialog opens, so we
  // don't pay the round-trip for every InvoiceAttention render.
  const { data: customer } = useQuery({
    queryKey: ['customer-for-setup-link', invoice.customer_id],
    queryFn: () => api.getCustomer(invoice.customer_id),
    enabled: open,
  })
  const amountDueLabel = formatCents(invoiceDueCents(invoice), invoice.currency)
  return (
    <>
      <Button variant={variant} size="sm" onClick={() => setOpen(true)}>
        {display}
      </Button>
      <SendSetupLinkDialog
        open={open}
        onOpenChange={setOpen}
        customerId={invoice.customer_id}
        customerEmail={customer?.email}
        // A top-up is not collected automatically once a card is added: the
        // invoice text would promise that, so its email is the plain one.
        invoiceContext={invoice.status === 'draft' && openForPayment(invoice) ? undefined : { invoiceNumber: invoiceLabel(invoice), amountDueLabel }}
      />
    </>
  )
}

// Module-scope lookup (not a function called during render): these are
// references to existing icon components, and a plain index makes that
// visible to both readers and the react-hooks/static-components rule —
// a render-time call assigned to a Capitalized JSX variable reads as
// creating a new component type per render.
const severityIcons: Record<string, typeof Info> = {
  critical: AlertCircle,
  warning: AlertTriangle,
  info: Info,
}

function defaultLabel(action: AttentionAction): string {
  const map: Record<AttentionAction, string> = {
    edit_billing_profile: 'Edit billing profile',
    retry_tax: 'Retry tax',
    retry_payment: 'Retry payment',
    wait_provider: 'Check provider status',
    rotate_api_key: 'Rotate API key',
    reconcile_payment: 'Open in Stripe',
    review_registration: 'Review tax registration',
    charge_now: 'Charge now',
    // send_reminder = server-side email to the customer with a
    // payment link. Verb is "Email" not "Share" — operators
    // mistakenly expected a clipboard action with the older "Share
    // invoice link" copy. The per-reason routing is CLIENT-side:
    // InvoiceDetail's onSendReminder branches on attention.reason
    // (no_payment_method → resend-setup-link endpoint, else → the
    // invoice email dialog); each backend endpoint sends one fixed
    // template.
    send_reminder: 'Email payment link',
    add_payment_method: 'Add payment method',
    update_payment_method: 'Update payment method',
    connect_tax_provider: 'Connect Stripe',
    void_invoice: 'Void invoice',
    // Drawn by the notice's own buttons (genericActions leaves them out).
    record_dispute_loss: 'Record the loss',
    record_stripe_refund: 'Record as credit note',
    copy_payment_link: 'Copy payment link',
    record_payment: 'Record a payment',
  }
  return map[action] ?? action
}


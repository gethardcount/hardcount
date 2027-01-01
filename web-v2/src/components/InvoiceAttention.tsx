import { useState, type ReactNode } from 'react'
import { invoiceLabel } from '@/lib/invoiceDocument'
import { useQuery } from '@tanstack/react-query'
import { Link } from 'react-router-dom'
import { AlertTriangle, AlertCircle, Info, ExternalLink, Calendar } from 'lucide-react'
import { api, formatCents, type Invoice } from '@/lib/api'
import { SendSetupLinkDialog } from '@/components/SendSetupLinkDialog'
import type { AttentionAction } from '@/lib/gen/schemas/attentionAction'
import { formatDate } from '@/lib/api'
import { timeAgo, isOlderThan, type EffectiveNow } from '@/lib/effectiveNow'
import { Callout } from '@/components/Callout'
import { toneForSeverity } from '@/lib/calloutTone'
import { attentionReasonLabel, supportCodeLine } from '@/lib/attentionLabels'
import { dueByShown, genericActions, messageLines, stripePaymentUrl } from '@/lib/invoiceNotice'
import { useAuth } from '@/contexts/AuthContext'
import { Button } from '@/components/ui/button'
import { invoiceDueCents, openForPayment } from '@/lib/invoiceTerminal'

// InvoiceAttention is the notice on an invoice that needs the operator. It
// shows what the server sends in invoice.attention, and nothing without it: the
// reason as the title, the sentence, the actions, and Details with the
// explanation and the support code.
//
// The server decides the reason, the actions and how urgent it is (ADR-009). An
// action that this component does not know still gets a button, so a new one on
// the server does not break it.
export function InvoiceAttention({
  invoice,
  onChargeNow,
  onEmailPaymentLink,
  emailPaymentLinkOff,
  onCopyPaymentLink,
  onRecordPayment,
  acting,
  charging,
  now,
  extraActions,
  className = 'mb-6',
}: {
  invoice: Invoice
  onChargeNow?: () => void
  onEmailPaymentLink?: () => void
  // The note under Email payment link when the server cannot send email. The
  // button is then disabled.
  emailPaymentLinkOff?: string
  // The page's own actions, which its menu has too. They are offered on a
  // top-up that is not paid. Copying the link is also offered when the customer
  // must confirm a payment and the server cannot send email.
  onCopyPaymentLink?: () => void
  onRecordPayment?: () => void
  // True while the page runs an action. All buttons are then disabled, like the
  // menu.
  acting?: boolean
  charging?: boolean
  // The current time (useNowResolver), for "since X ago". Without it, that part
  // is left out.
  now: EffectiveNow | undefined
  // Buttons of the page, after the server's own. They deal with refunds made in
  // Stripe (ADR-134), which can be on an invoice whose notice is about
  // something else.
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
          {/* Show "since" only after 24 hours. It counts from the invoice's
              last change, so on a new invoice it would only say when it was
              issued. */}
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
              onChargeNow={onChargeNow}
              onEmailPaymentLink={onEmailPaymentLink}
              emailPaymentLinkOff={emailPaymentLinkOff}
              onCopyPaymentLink={onCopyPaymentLink}
              onRecordPayment={onRecordPayment}
              charging={charging}
            />
          ))}
          {extraActions}
        </fieldset>
      ) : undefined}
      // Details has Hardcount's explanation and then the support code
      // (ADR-025). Only support needs the code, and a screenshot of the open
      // notice shows it.
      details={att.detail || supportCode ? (
        <>
          {att.detail && <p className="whitespace-pre-wrap break-words">{att.detail}</p>}
          {supportCode && <p>{supportCode}</p>}
        </>
      ) : undefined}
      // What Stripe or another provider answered, in a part of its own, so that
      // nobody takes it for Hardcount's words. It is there only when the
      // provider was called.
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
      {/* The sentence comes from the server. Do not write it here too, because
          the two could differ. More lines can follow it, such as one about the
          invoice email. Show them all and never put them in Details, because
          they are about money or the next step. */}
      {messageLines(att.message).map((line, i) => (
        <p key={i} className={i === 0 ? 'text-foreground' : undefined}>{line}</p>
      ))}
      {dueByShown(att) && att.due_by && (
        // Show only the date. The time in due_at is just the time at which the
        // invoice was issued.
        <p className="text-xs text-muted-foreground flex items-center gap-1.5">
          <Calendar size={11} className="shrink-0" />
          Due by: <span className="text-foreground">{formatDate(att.due_by)}</span>
        </p>
      )}
    </Callout>
  )
}

// ActionButton draws the button or link of an action. An action that it does
// not know gets a button with the server's label that does nothing.
function ActionButton({
  action,
  label,
  primary,
  invoice,
  onChargeNow,
  onEmailPaymentLink,
  emailPaymentLinkOff,
  onCopyPaymentLink,
  onRecordPayment,
  charging,
}: {
  action: AttentionAction
  label?: string
  primary: boolean
  invoice: Invoice
  onChargeNow?: () => void
  onEmailPaymentLink?: () => void
  emailPaymentLinkOff?: string
  onCopyPaymentLink?: () => void
  onRecordPayment?: () => void
  charging?: boolean
}) {
  const variant = primary ? 'default' : 'outline'
  const display = label ?? defaultLabel(action)

  switch (action) {
    case 'add_payment_method':
      return (
        <Button render={<Link to={`/customers/${invoice.customer_id}`} />} variant={variant} size="sm">
          {display}
        </Button>
      )
    case 'connect_stripe':
      // Open Settings on the Payments tab, which shows the keys of the current
      // mode.
      return (
        <Button render={<Link to="/settings?tab=payments" />} variant={variant} size="sm">
          {display}
        </Button>
      )
    case 'charge_now':
    case 'retry_payment':
      // Both charge the invoice now.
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
    case 'email_payment_link':
      return (
        <span className="inline-flex flex-col items-start gap-0.5">
          <Button
            variant={variant}
            size="sm"
            onClick={onEmailPaymentLink}
            disabled={!onEmailPaymentLink || !!emailPaymentLinkOff}
          >
            {display}
          </Button>
          {emailPaymentLinkOff && <span className="text-xs text-muted-foreground">{emailPaymentLinkOff}</span>}
        </span>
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
      // The refund or correction is made in Stripe, so open the payment there.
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

// UpdatePaymentMethodButton opens SendSetupLinkDialog for this invoice. The
// email then names the invoice and the amount.
function UpdatePaymentMethodButton({ variant, display, invoice }: { variant: 'default' | 'outline'; display: string; invoice: Invoice }) {
  const [open, setOpen] = useState(false)
  // Load the customer only when the dialog opens.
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
        // A top-up is not charged by itself once a card is added, and the text
        // about an invoice would promise that. So send the plain email.
        invoiceContext={invoice.status === 'draft' && openForPayment(invoice) ? undefined : { invoiceNumber: invoiceLabel(invoice), amountDueLabel }}
      />
    </>
  )
}

// The icon of each severity. It is a table and not a function, because the
// react-hooks/static-components rule takes a component that a function returns
// during a render for a new one each time.
const severityIcons: Record<string, typeof Info> = {
  critical: AlertCircle,
  warning: AlertTriangle,
  info: Info,
}

function defaultLabel(action: AttentionAction): string {
  const map: Record<AttentionAction, string> = {
    retry_payment: 'Retry payment',
    reconcile_payment: 'Open in Stripe',
    charge_now: 'Charge now',
    // Sends the customer an email with a link. Say "Email" and not "Share",
    // which reads as if it copied the link.
    email_payment_link: 'Email payment link',
    add_payment_method: 'Add payment method',
    update_payment_method: 'Update payment method',
    connect_stripe: 'Connect Stripe',
    // The notice's own buttons show it (genericActions leaves it out).
    record_stripe_refund: 'Record as credit note',
    copy_payment_link: 'Copy payment link',
    record_payment: 'Record a payment',
  }
  return map[action] ?? action
}


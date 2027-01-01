import { useState } from 'react'
import { useMutation } from '@tanstack/react-query'
import { useForm } from 'react-hook-form'
import { ExternalLink, Loader2 } from 'lucide-react'
import { api, formatCents, type CreditNote } from '@/lib/api'
import { attachStripeRefundToCreditNote, dismissInvoiceStripeRefund } from '@/lib/gen/queries.gen'
import type { InvoiceStripeRefund } from '@/lib/gen/schemas/invoiceStripeRefund'
import { formatInvoiceDate } from '@/lib/dates'
import { attachStripeRefundOutcome, recordStripeRefundOutcome } from '@/lib/actionOutcomes'
import { showOutcome } from '@/lib/outcomeToast'
import { applyApiError, showApiError } from '@/lib/formErrors'
import { stripePaymentUrl } from '@/lib/invoiceNotice'
import {
  dismissConsequences,
  dismissNoteError,
  flaggedStripeRefunds,
  primaryRefundId,
  recordConsequences,
  stripeRefundChoices,
} from '@/lib/stripeRefunds'
import { useAuth } from '@/contexts/AuthContext'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Label } from '@/components/ui/label'
import { Textarea } from '@/components/ui/textarea'
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from '@/components/ui/alert-dialog'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'

// The invoice fields these actions read.
interface RefundInvoice {
  id: string
  invoice_number: string
  status: string
  payment_status: string
  billing_reason?: string
  billing_timezone?: string | null
}

// StripeRefundActions has the buttons for refunds that were made in Stripe and
// not here (ADR-134). They are in the invoice's notice, and each asks first:
//
// - Record as credit note.
// - Attach to a credit note, when that note's own refund failed and this one
//   may replace it.
// - Dismiss.
//
// One refund gets plain buttons. Several get a row each, and the one that the
// notice names is first. lib/stripeRefunds decides what is offered.
export function StripeRefundActions({ invoice, refunds, creditNotes, noticeActions, primary, onChanged }: {
  invoice: RefundInvoice
  refunds: InvoiceStripeRefund[] | undefined
  creditNotes: CreditNote[]
  // The notice's own actions. record_stripe_refund names the refund that comes
  // first.
  noticeActions: readonly { code: string; target_id?: string }[]
  // Whether the first button is the notice's main one. It is false if the
  // server's own button comes first.
  primary: boolean
  onChanged: () => void
}) {
  const flagged = flaggedStripeRefunds(refunds)
  // One Idempotency-Key for each opening of the Record dialog. A second try
  // after a lost answer then gets the first credit note back.
  const [recordTarget, setRecordTarget] = useState<{ refund: InvoiceStripeRefund; key: string } | null>(null)
  const [attachTarget, setAttachTarget] = useState<{ refund: InvoiceStripeRefund; note: CreditNote } | null>(null)
  const [dismissTarget, setDismissTarget] = useState<InvoiceStripeRefund | null>(null)

  const recordMutation = useMutation({
    mutationFn: (t: { refund: InvoiceStripeRefund; key: string }) =>
      api.createCreditNote({ invoice_id: invoice.id, stripe_refund_id: t.refund.stripe_refund_id }, t.key),
    onSuccess: (cn) => { setRecordTarget(null); onChanged(); showOutcome(recordStripeRefundOutcome(cn)) },
    onError: (err) => { setRecordTarget(null); onChanged(); showApiError(err, "Couldn't record the refund") },
  })
  const attachMutation = useMutation({
    mutationFn: (t: { refund: InvoiceStripeRefund; note: CreditNote }) =>
      attachStripeRefundToCreditNote(t.note.id, { stripe_refund_id: t.refund.stripe_refund_id }),
    onSuccess: (cn) => { setAttachTarget(null); onChanged(); showOutcome(attachStripeRefundOutcome(cn)) },
    onError: (err) => { setAttachTarget(null); onChanged(); showApiError(err, "Couldn't attach the refund") },
  })

  if (flagged.length === 0) return null
  const several = flagged.length > 1
  const leadId = primaryRefundId(flagged, noticeActions)
  const amount = (r: InvoiceStripeRefund) => formatCents(r.amount_cents, r.currency)
  const day = (r: InvoiceStripeRefund) => formatInvoiceDate(r.refund_created_at, invoice.billing_timezone)

  return (
    <>
      {flagged.map(r => {
        const choices = stripeRefundChoices(r, invoice, creditNotes)
        const buttons = [
          ...choices.attachTo.map(note => ({
            key: `attach-${note.id}`,
            label: `Attach to ${note.credit_note_number}`,
            onClick: () => setAttachTarget({ refund: r, note: note as CreditNote }),
          })),
          ...(choices.record ? [{
            key: 'record',
            label: 'Record as credit note',
            onClick: () => setRecordTarget({ refund: r, key: crypto.randomUUID() }),
          }] : []),
          ...(choices.dismiss ? [{ key: 'dismiss', label: 'Dismiss', onClick: () => setDismissTarget(r) }] : []),
        ]
        return (
          <div
            key={r.stripe_refund_id}
            role="group"
            aria-label={`Refund of ${amount(r)} made in Stripe on ${day(r)}`}
            className={several ? 'flex w-full flex-wrap items-center gap-2' : 'flex flex-wrap items-center gap-2'}
          >
            {several && (
              <span className="text-xs text-muted-foreground">
                {amount(r)} on {day(r)}
              </span>
            )}
            {buttons.map((b, j) => (
              <Button key={b.key} size="sm" variant={primary && r.stripe_refund_id === leadId && j === 0 ? 'default' : 'outline'} onClick={b.onClick}>
                {b.label}
              </Button>
            ))}
          </div>
        )
      })}

      <AlertDialog open={!!recordTarget} onOpenChange={(open) => { if (!open && !recordMutation.isPending) setRecordTarget(null) }}>
        <AlertDialogContent>
          {recordTarget && (
            <>
              <AlertDialogHeader>
                <AlertDialogTitle>Record {amount(recordTarget.refund)} as a credit note?</AlertDialogTitle>
                <AlertDialogDescription>
                  A refund of {amount(recordTarget.refund)} was made in Stripe on {day(recordTarget.refund)}. Hardcount
                  records it on {invoice.invoice_number} as a credit note whose card refund is that refund.
                </AlertDialogDescription>
              </AlertDialogHeader>
              <div className="space-y-2 text-sm text-muted-foreground">
                {recordConsequences(invoice.billing_reason).map(line => <p key={line}>{line}</p>)}
              </div>
              <AlertDialogFooter>
                <AlertDialogCancel disabled={recordMutation.isPending}>Cancel</AlertDialogCancel>
                <AlertDialogAction onClick={() => recordMutation.mutate(recordTarget)} disabled={recordMutation.isPending}>
                  {recordMutation.isPending
                    ? <><Loader2 size={14} className="animate-spin mr-1.5" />Recording…</>
                    : `Record ${amount(recordTarget.refund)}`}
                </AlertDialogAction>
              </AlertDialogFooter>
            </>
          )}
        </AlertDialogContent>
      </AlertDialog>

      <AlertDialog open={!!attachTarget} onOpenChange={(open) => { if (!open && !attachMutation.isPending) setAttachTarget(null) }}>
        <AlertDialogContent>
          {attachTarget && (
            <>
              <AlertDialogHeader>
                <AlertDialogTitle>Attach this refund to {attachTarget.note.credit_note_number}?</AlertDialogTitle>
                <AlertDialogDescription>
                  The card refund of {formatCents(attachTarget.note.refund_amount_cents, attachTarget.refund.currency)} on{' '}
                  {attachTarget.note.credit_note_number} failed. The {amount(attachTarget.refund)} refund made in Stripe
                  on {day(attachTarget.refund)} becomes its card refund.
                </AlertDialogDescription>
              </AlertDialogHeader>
              <div className="space-y-2 text-sm text-muted-foreground">
                <p>No new credit note is made, and the customer is not refunded again.</p>
                <p>Do this only if the refund in Stripe was meant to replace the one that failed.</p>
              </div>
              <AlertDialogFooter>
                <AlertDialogCancel disabled={attachMutation.isPending}>Cancel</AlertDialogCancel>
                <AlertDialogAction onClick={() => attachMutation.mutate(attachTarget)} disabled={attachMutation.isPending}>
                  {attachMutation.isPending
                    ? <><Loader2 size={14} className="animate-spin mr-1.5" />Attaching…</>
                    : `Attach to ${attachTarget.note.credit_note_number}`}
                </AlertDialogAction>
              </AlertDialogFooter>
            </>
          )}
        </AlertDialogContent>
      </AlertDialog>

      {dismissTarget && (
        <DismissStripeRefundDialog
          invoiceId={invoice.id}
          billingReason={invoice.billing_reason}
          refund={dismissTarget}
          amountLabel={amount(dismissTarget)}
          dayLabel={day(dismissTarget)}
          onClose={() => setDismissTarget(null)}
          onDismissed={() => {
            setDismissTarget(null)
            onChanged()
            showOutcome({ tone: 'success', title: 'Refund dismissed', description: 'Your note is kept with the refund and in the audit log.' })
          }}
        />
      )}
    </>
  )
}

// DismissStripeRefundDialog asks how the operator dealt with the refund. The
// note is required, and is saved on the refund and in the audit log. Draw it
// only while it is open, so that it opens empty.
function DismissStripeRefundDialog({ invoiceId, billingReason, refund, amountLabel, dayLabel, onClose, onDismissed }: {
  invoiceId: string
  billingReason?: string
  refund: InvoiceStripeRefund
  amountLabel: string
  dayLabel: string
  onClose: () => void
  onDismissed: () => void
}) {
  const form = useForm<{ note: string }>({ defaultValues: { note: '' } })
  const { register, handleSubmit, setError, formState: { errors, isSubmitting } } = form

  const onSubmit = handleSubmit(async ({ note }) => {
    const problem = dismissNoteError(note)
    if (problem) {
      setError('note', { type: 'client', message: problem }, { shouldFocus: true })
      return
    }
    try {
      await dismissInvoiceStripeRefund(invoiceId, refund.stripe_refund_id, { note: note.trim() })
      onDismissed()
    } catch (err) {
      applyApiError(form, err, ['note'], { toastTitle: "Couldn't dismiss the refund" })
    }
  })

  return (
    <Dialog open onOpenChange={(open) => { if (!open && !isSubmitting) onClose() }}>
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>Dismiss this refund?</DialogTitle>
          <DialogDescription>
            For a refund you handled outside Hardcount: the {amountLabel} refund made in Stripe on {dayLabel}.
            No credit note is made, so this invoice and its PDF still won&apos;t show the refund.
          </DialogDescription>
        </DialogHeader>
        {dismissConsequences(billingReason).map(line => <p key={line} className="text-sm text-muted-foreground">{line}</p>)}
        <form onSubmit={onSubmit} noValidate className="space-y-4">
          <div className="space-y-2">
            <Label htmlFor="dismiss-refund-note">How you handled it</Label>
            <Textarea
              id="dismiss-refund-note"
              placeholder="Recorded in our books"
              aria-invalid={errors.note ? true : undefined}
              {...register('note')}
            />
            {errors.note
              ? <p className="text-xs text-destructive">{errors.note.message}</p>
              : <p className="text-xs text-muted-foreground">Kept with the refund and in the audit log.</p>}
          </div>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose} disabled={isSubmitting}>Cancel</Button>
            <Button type="submit" disabled={isSubmitting}>
              {isSubmitting ? <><Loader2 size={14} className="animate-spin mr-2" />Dismissing…</> : 'Dismiss refund'}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}

// RecordedFromStripeTag marks a credit note whose refund was made in Stripe and
// not here (recorded_from_stripe), and has the refund's ID. Its text is cut off
// when there is too little room.
export function RecordedFromStripeTag({ note, className }: {
  note: Pick<CreditNote, 'recorded_from_stripe' | 'stripe_refund_id'>
  className?: string
}) {
  if (!note.recorded_from_stripe) return null
  return (
    <Badge
      variant="info"
      className={className}
      title={note.stripe_refund_id ? `Recorded from Stripe: refund ${note.stripe_refund_id}` : 'Recorded from Stripe'}
    >
      <span className="truncate">Recorded from Stripe</span>
    </Badge>
  )
}

// StripeRefundLine has the ID of a recorded refund. It links to the payment in
// Stripe, whose page lists its refunds.
export function StripeRefundLine({ refundId, paymentIntentId }: { refundId?: string; paymentIntentId?: string | null }) {
  const { user } = useAuth()
  if (!refundId) return null
  return (
    <span className="flex flex-wrap items-center gap-x-2 gap-y-0.5">
      <span className="font-mono break-all">Stripe refund {refundId}</span>
      {paymentIntentId && (
        <a
          href={stripePaymentUrl(paymentIntentId, user?.livemode ?? false)}
          target="_blank"
          rel="noopener noreferrer"
          className="inline-flex items-center gap-0.5 text-primary hover:underline"
        >
          Open in Stripe <ExternalLink size={10} aria-hidden />
        </a>
      )}
    </span>
  )
}

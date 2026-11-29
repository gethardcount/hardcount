import { useState } from 'react'
import { useMutation } from '@tanstack/react-query'
import { toast } from 'sonner'
import { Loader2 } from 'lucide-react'
import { markCreditNoteReturnedAnotherWay, retryCreditNoteRefund } from '@/lib/gen/queries.gen'
import { isStripeRefundUnresolved } from '@/lib/actionOutcomes'
import { canMarkReturnedAnotherWay, markConfirm, markOutcome, retryRefundOutcome, retryRefundShown, type RefundNote } from '@/lib/creditNoteRefunds'
import { wallClockNow } from '@/lib/effectiveNow'
import { errorSentence } from '@/lib/errorCopy'
import { showApiError } from '@/lib/formErrors'
import { showOutcome } from '@/lib/outcomeToast'
import { Button } from '@/components/ui/button'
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

// useCardRefundActions holds what a credit note whose card refund has not
// succeeded can do: Retry refund, and for a failed refund "Mark as returned
// another way", which asks first (dialog). lib/creditNoteRefunds decides
// which are offered. A refusal shows the server's sentence. The invoice
// page draws them as buttons (CardRefundActions), the Credit notes page as
// items of a row's menu.
export function useCardRefundActions(note: RefundNote & { id: string }, { onChanged, onOpenInvoice }: {
  onChanged: () => void
  // Where a refusal for a refund made in Stripe that is not recorded sends
  // the operator: the invoice, which records it. Absent on the invoice page.
  onOpenInvoice?: () => void
}) {
  const [confirming, setConfirming] = useState(false)

  const retry = useMutation({
    mutationFn: () => retryCreditNoteRefund(note.id),
    onSuccess: (cn) => {
      onChanged()
      showOutcome(retryRefundOutcome(cn))
    },
    onError: (err) => {
      // Refused while the invoice has a refund made in Stripe that is not
      // recorded yet (ADR-134): a retry could refund the customer twice.
      if (isStripeRefundUnresolved(err)) {
        toast.error('Refund not retried', {
          description: errorSentence(err),
          action: onOpenInvoice ? { label: 'Open invoice', onClick: onOpenInvoice } : undefined,
        })
        return
      }
      showApiError(err, 'Failed to retry refund')
    },
  })
  const mark = useMutation({
    mutationFn: () => markCreditNoteReturnedAnotherWay(note.id),
    onSuccess: (cn) => { setConfirming(false); onChanged(); showOutcome(markOutcome(cn)) },
    onError: (err) => { setConfirming(false); onChanged(); showApiError(err, "Couldn't mark the refund") },
  })

  const confirm = markConfirm(note)
  const dialog = (
    <AlertDialog open={confirming} onOpenChange={(open) => { if (!open && !mark.isPending) setConfirming(false) }}>
      <AlertDialogContent>
        <AlertDialogHeader>
          <AlertDialogTitle>{confirm.title}</AlertDialogTitle>
          <AlertDialogDescription>{confirm.lines[0]}</AlertDialogDescription>
        </AlertDialogHeader>
        <div className="space-y-2 text-sm text-muted-foreground">
          {confirm.lines.slice(1).map(line => <p key={line}>{line}</p>)}
        </div>
        <AlertDialogFooter>
          <AlertDialogCancel disabled={mark.isPending}>Cancel</AlertDialogCancel>
          <AlertDialogAction onClick={() => mark.mutate()} disabled={mark.isPending}>
            {mark.isPending ? <><Loader2 size={14} className="animate-spin mr-1.5" />Marking…</> : confirm.action}
          </AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  )

  return {
    showRetry: retryRefundShown(note, wallClockNow()),
    showMark: canMarkReturnedAnotherWay(note),
    retry: () => retry.mutate(),
    retrying: retry.isPending,
    openMark: () => setConfirming(true),
    dialog,
  }
}

// CardRefundActions is those actions as buttons, on the invoice page's
// Post-payment adjustments row.
export function CardRefundActions({ note, onChanged }: {
  note: RefundNote & { id: string }
  onChanged: () => void
}) {
  const actions = useCardRefundActions(note, { onChanged })
  if (!actions.showRetry && !actions.showMark) return null
  return (
    <>
      {actions.showRetry && (
        <Button
          variant="outline"
          size="sm"
          onClick={actions.retry}
          disabled={actions.retrying}
          title={note.refund_status === 'failed' ? 'Retry Stripe refund' : 'Process Stripe refund'}
        >
          Retry refund
        </Button>
      )}
      {actions.showMark && (
        <Button variant="outline" size="sm" onClick={actions.openMark}>
          Mark as returned another way
        </Button>
      )}
      {actions.dialog}
    </>
  )
}

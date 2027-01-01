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

// useCardRefundActions gives what an operator can do about a credit note whose
// card refund has not succeeded: retry it, or, for a refund that failed, mark
// it as returned another way. The second asks first (dialog).
// lib/creditNoteRefunds decides which are offered. If the server refuses, its
// sentence is shown.
//
// The invoice page draws them as buttons (CardRefundActions), and the Credit
// notes page as items of a row's menu.
export function useCardRefundActions(note: RefundNote & { id: string }, { onChanged, onOpenInvoice }: {
  onChanged: () => void
  // Opens the invoice. It is offered when a retry is refused because of a
  // refund made in Stripe, which the operator records on the invoice. Leave it
  // out on the invoice page itself.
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
    onSuccess: () => { setConfirming(false); onChanged(); showOutcome(markOutcome(note)) },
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

// CardRefundActions shows those actions as buttons, on the invoice page under
// Post-payment adjustments.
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

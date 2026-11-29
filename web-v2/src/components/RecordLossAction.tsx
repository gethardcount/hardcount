import { useRef, useState } from 'react'
import { Loader2 } from 'lucide-react'
import { getCreditNote, recordInvoiceDisputeLoss, useListInvoiceDisputes } from '@/lib/gen/queries.gen'
import { recordLossConfirm, recordLossOutcome } from '@/lib/disputeLoss'
import { showOutcome } from '@/lib/outcomeToast'
import { showApiError } from '@/lib/formErrors'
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

// RecordLossAction is "Record the loss", the button on a top-up's lost
// dispute whose credit note is not written yet: the notice's
// record_dispute_loss action names the dispute (target_id). It asks first,
// with the dispute's amount, and holds one Idempotency-Key per opening. The
// toast reads the credit note the server wrote.
export function RecordLossAction({ invoiceId, disputeId, primary, onChanged }: {
  invoiceId: string
  disputeId: string
  primary: boolean
  onChanged: () => void
}) {
  const [open, setOpen] = useState(false)
  const [recording, setRecording] = useState(false)
  const key = useRef('')
  const { data: disputes } = useListInvoiceDisputes(invoiceId)
  const dispute = disputes?.data.find(d => d.id === disputeId)
  if (!dispute) return null
  const confirm = recordLossConfirm(dispute)

  const record = async () => {
    setRecording(true)
    try {
      const recorded = await recordInvoiceDisputeLoss(invoiceId, disputeId, { headers: { 'Idempotency-Key': key.current } })
      setOpen(false)
      onChanged()
      // The loss is recorded; a failed read of its note only loses the toast's details.
      const cn = recorded.credit_note_id ? await getCreditNote(recorded.credit_note_id).catch(() => null) : null
      showOutcome(cn ? recordLossOutcome(cn) : { tone: 'success', title: 'Loss recorded' })
    } catch (err) {
      setOpen(false)
      onChanged()
      showApiError(err, "Couldn't record the loss")
    } finally {
      setRecording(false)
    }
  }

  return (
    <>
      <Button size="sm" variant={primary ? 'default' : 'outline'} onClick={() => { key.current = crypto.randomUUID(); setOpen(true) }}>
        Record the loss
      </Button>
      <AlertDialog open={open} onOpenChange={(o) => { if (!o && !recording) setOpen(false) }}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>{confirm.title}</AlertDialogTitle>
            <AlertDialogDescription>{confirm.body}</AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={recording}>Cancel</AlertDialogCancel>
            <AlertDialogAction onClick={record} disabled={recording}>
              {recording ? <><Loader2 size={14} className="animate-spin mr-1.5" />Recording…</> : confirm.action}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </>
  )
}

import { useEffect, useReducer, useState } from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { Loader2 } from 'lucide-react'
import { getInvoiceUnusedCredit, refundInvoiceUnusedCredit } from '@/lib/gen/queries.gen'
import type { CreditNote } from '@/lib/gen/schemas/creditNote'
import { getCurrencySymbol } from '@/lib/api'
import { NO_ANSWER_TITLE } from '@/lib/errorCopy'
import { invalidateMoneySurfaces } from '@/lib/invalidateMoney'
import { amountInputError, dollarsToWholeCents } from '@/lib/priceInput'
import type { RetryKeys } from '@/lib/retryKeys'
import {
  KEPT_BACK_LINE,
  keepRefundKey,
  partAmountSettled,
  previewRefusal,
  refundButtonLabel,
  refundChoiceStep,
  refundFailure,
  refundLine,
  takesAllLine,
  unusedCreditLine,
  unusedCreditRefundRequest,
  whereItGoes,
  type RefundFailure,
} from '@/lib/topupRefund'
import { useDebouncedValue } from '@/hooks/useDebouncedValue'
import { useSingleFlight } from '@/hooks/useSingleFlight'
import { Callout } from '@/components/Callout'
import { LoadError } from '@/components/LoadError'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Dialog, DialogContent, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'

// RefundUnusedCreditDialog refunds the unused credit of a paid top-up. Every
// amount comes from the server's preview (lib/topupRefund). For a part, the
// preview is read again while the amount is typed. The refund goes where the
// preview says.
//
// The page keeps one Idempotency-Key for each invoice (retryKeys). After a lost
// answer, a second try sends the same key and gets the first refund back, also
// if the dialog was closed in between.
export function RefundUnusedCreditDialog({ invoice, customerName, retryKeys, onClose, onRefunded }: {
  invoice: { id: string; customer_id: string; currency: string }
  customerName: string
  retryKeys: RetryKeys
  onClose: () => void
  onRefunded: (cn: CreditNote) => void
}) {
  const queryClient = useQueryClient()
  const [{ choice, partInput, movedToAll }, step] = useReducer(refundChoiceStep, { choice: 'all', partInput: '', movedToAll: false })
  const [failure, setFailure] = useState<RefundFailure | null>(null)
  const [submitting, setSubmitting] = useState(false)

  // Take an empty box at once, without the delay.
  const partText = useDebouncedValue(partInput.trim(), 400)
  const partCents = partInput.trim() === '' ? 0 : dollarsToWholeCents(partText) ?? 0
  const partError = choice === 'part' && partText !== '' && !(partCents > 0) ? amountInputError(partText, '25.00', true) : null

  // gcTime 0: read the amounts anew each time the dialog opens.
  const all = useQuery({
    queryKey: ['topup-refund-preview', invoice.id, 'all'],
    queryFn: () => getInvoiceUnusedCredit(invoice.id),
    gcTime: 0,
  })
  const part = useQuery({
    queryKey: ['topup-refund-preview', invoice.id, partCents],
    queryFn: () => getInvoiceUnusedCredit(invoice.id, { credit_cents: partCents }),
    enabled: choice === 'part' && partCents > 0,
    gcTime: 0,
  })

  // If the part is all that is left of the payment, choose "All of it", and say
  // why.
  useEffect(() => {
    if (part.data) step({ type: 'partPreview', preview: part.data })
  }, [part.data])
  // Then read the amounts for all again, because they may be older.
  const refetchAll = all.refetch
  useEffect(() => {
    if (movedToAll) void refetchAll()
  }, [movedToAll, refetchAll])

  const preview = choice === 'all' ? all.data : partCents > 0 ? part.data : undefined
  // Refund waits while the amounts are read again, also after a try that
  // failed.
  const loading = choice === 'all' ? all.isFetching : part.isFetching
  const partReadError = choice === 'part' && partCents > 0 ? part.error : null
  const refusal = preview ? previewRefusal(preview, choice) : null
  const canSubmit = !!preview && !refusal && !loading && !partError && !submitting && partAmountSettled(choice, partInput, partText)

  const onSubmit = useSingleFlight(async (e: React.FormEvent) => {
    e.preventDefault()
    if (!canSubmit || !preview) return
    setSubmitting(true)
    setFailure(null)
    try {
      const cn = await refundInvoiceUnusedCredit(invoice.id, unusedCreditRefundRequest(choice, partCents, preview), {
        headers: { 'Idempotency-Key': retryKeys.keyFor(invoice.id) },
      })
      retryKeys.settle(invoice.id)
      invalidateMoneySurfaces(queryClient, { invoiceId: invoice.id, customerId: invoice.customer_id })
      onRefunded(cn)
    } catch (err) {
      // A try that failed may still have made the refund, so read the amounts
      // again.
      invalidateMoneySurfaces(queryClient, { invoiceId: invoice.id, customerId: invoice.customer_id })
      queryClient.invalidateQueries({ queryKey: ['topup-refund-preview', invoice.id] })
      const f = refundFailure(err, retryKeys.unknown(invoice.id))
      keepRefundKey(retryKeys, invoice.id, f)
      setFailure(f)
    } finally {
      setSubmitting(false)
    }
  })

  const wholeRefusal = all.data ? previewRefusal(all.data, 'all') : null

  return (
    <Dialog open onOpenChange={(open) => { if (!open && !submitting) onClose() }}>
      <DialogContent className="sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>Refund unused credit</DialogTitle>
        </DialogHeader>
        {all.error ? (
          <>
            <LoadError what="the unused credit" error={all.error} onRetry={() => all.refetch()} />
            <DialogFooter>
              <Button type="button" variant="outline" onClick={onClose}>Close</Button>
            </DialogFooter>
          </>
        ) : !all.data ? (
          <div className="py-8 flex justify-center">
            <Loader2 className="h-5 w-5 animate-spin text-muted-foreground" aria-label="Loading" />
          </div>
        ) : wholeRefusal?.place === 'dialog' ? (
          // No refund is possible at all: show the reason and Close.
          <>
            <Callout tone="amber" role="status">{wholeRefusal.message}</Callout>
            <DialogFooter>
              <Button type="button" variant="outline" onClick={onClose}>Close</Button>
            </DialogFooter>
          </>
        ) : (
          <form onSubmit={onSubmit} noValidate className="space-y-4">
            <div className="space-y-1">
              <p className="text-sm text-foreground">{unusedCreditLine(customerName, all.data)}</p>
              <p className="text-sm text-muted-foreground">{KEPT_BACK_LINE}</p>
            </div>

            <fieldset className="space-y-2">
              <legend className="sr-only">How much credit to remove</legend>
              <label className="flex items-center gap-2 text-sm cursor-pointer">
                <input
                  type="radio"
                  name="refund-choice"
                  checked={choice === 'all'}
                  onChange={() => { step({ type: 'choose', choice: 'all' }); setFailure(null) }}
                  className="h-4 w-4 accent-primary"
                />
                All of it
              </label>
              <label className="flex items-center gap-2 text-sm cursor-pointer">
                <input
                  type="radio"
                  name="refund-choice"
                  checked={choice === 'part'}
                  onChange={() => { step({ type: 'choose', choice: 'part' }); setFailure(null) }}
                  className="h-4 w-4 accent-primary"
                />
                Part of it
              </label>
              {choice === 'part' && (
                <div className="space-y-1 pl-6">
                  <Label htmlFor="refund-part">Credit to remove ({getCurrencySymbol(invoice.currency)})</Label>
                  <Input
                    id="refund-part"
                    type="text"
                    inputMode="decimal"
                    value={partInput}
                    aria-invalid={partError || refusal?.place === 'field' ? true : undefined}
                    onChange={(e) => step({ type: 'type', partInput: e.target.value })}
                  />
                  {partError && <p className="text-xs text-destructive">{partError}</p>}
                  {!partError && refusal?.place === 'field' && <p className="text-xs text-destructive">{refusal.message}</p>}
                </div>
              )}
              {choice === 'all' && movedToAll && (
                <p className="text-xs text-muted-foreground">{takesAllLine(all.data)}</p>
              )}
            </fieldset>

            {partReadError && (
              <LoadError what="the refund for this amount" error={partReadError} onRetry={() => part.refetch()} />
            )}

            {preview && !refusal && (
              <div className="space-y-1 rounded-md border bg-muted/30 p-3 text-sm" aria-live="polite">
                <p className="font-medium text-foreground">{refundLine(preview, choice, partCents)}</p>
                {whereItGoes(preview).map(line => <p key={line} className="text-muted-foreground">{line}</p>)}
              </div>
            )}

            {failure && (failure.unknown ? (
              <Callout tone="amber" title={NO_ANSWER_TITLE} role="status">{failure.message}</Callout>
            ) : (
              <p className="text-xs text-destructive">{failure.message}</p>
            ))}

            <DialogFooter>
              <Button type="button" variant="outline" onClick={onClose} disabled={submitting}>Cancel</Button>
              <Button type="submit" disabled={!canSubmit}>
                {submitting
                  ? <><Loader2 size={14} className="animate-spin mr-2" />Refunding…</>
                  : preview && !refusal ? refundButtonLabel(preview) : 'Refund'}
              </Button>
            </DialogFooter>
          </form>
        )}
      </DialogContent>
    </Dialog>
  )
}

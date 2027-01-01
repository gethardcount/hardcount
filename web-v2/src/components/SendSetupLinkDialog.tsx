import { useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { toast } from 'sonner'
import { api } from '@/lib/api'
import { showApiError } from '@/lib/formErrors'
import { emailActionState } from '@/lib/emailOffNotices'
import { authApi } from '@/lib/auth'

import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Separator } from '@/components/ui/separator'
import {
  Dialog, DialogContent, DialogFooter, DialogHeader, DialogTitle,
} from '@/components/ui/dialog'

// SendSetupLinkDialog is the "Add a payment method" dialog, on the customer
// page and in an invoice's notice. The customer adds the card on a page at
// Stripe, so the card number never comes here. The link works once, for about
// 24 hours.
//
// - Send email: the server makes the link and sends it. It is not shown here.
// - Copy link: the server makes the link, and the dialog copies and shows it,
//   for a chat or SMS.
//
// The email address comes from the customer. Without one, or when the server
// cannot send email (EMAIL_OFF_NOTE), only Copy link works. The note is then
// disabled too, because only the email has it.

interface Props {
  open: boolean
  onOpenChange: (open: boolean) => void
  customerId: string
  customerEmail: string | undefined
  // Set when the dialog is opened from an invoice. It fills in the note, and
  // the email names the invoice and the amount.
  invoiceContext?: { invoiceNumber: string; amountDueLabel: string }
}

export function SendSetupLinkDialog({ open, onOpenChange, customerId, customerEmail, invoiceContext }: Props) {
  const [note, setNote] = useState(invoiceContext
    ? `Invoice ${invoiceContext.invoiceNumber} (${invoiceContext.amountDueLabel}) is ready. Please add a payment method using the secure link below and we'll collect it automatically.`
    : '')
  const [loading, setLoading] = useState<'send' | 'copy' | null>(null)
  const [setupLinkUrl, setSetupLinkUrl] = useState('')
  const { data: whoami } = useQuery({ queryKey: ['whoami'], queryFn: () => authApi.whoami(), staleTime: Infinity })
  const emailOff = emailActionState(whoami?.smtp_configured)

  const close = () => {
    onOpenChange(false)
    setSetupLinkUrl('')
    setNote(invoiceContext
      ? `Invoice ${invoiceContext.invoiceNumber} (${invoiceContext.amountDueLabel}) is ready. Please add a payment method using the secure link below and we'll collect it automatically.`
      : '')
  }

  const handleSendEmail = async () => {
    setLoading('send')
    try {
      const res = await api.sendCustomerSetupEmail(customerId, note.trim() || undefined)
      toast.success(`Setup link sent to ${res.to}`)
      close()
    } catch (err) {
      showApiError(err, 'Failed to send setup link')
    } finally {
      setLoading(null)
    }
  }

  const handleMintCopyLink = async () => {
    setLoading('copy')
    try {
      const res = await api.createCustomerSetupSession(customerId)
      setSetupLinkUrl(res.url)
      try {
        await navigator.clipboard.writeText(res.url)
        toast.success('Setup link copied')
      } catch {
        // The browser did not let us copy. The link stays on screen.
      }
    } catch (err) {
      showApiError(err, 'Failed to create setup link')
    } finally {
      setLoading(null)
    }
  }

  const copyExisting = async () => {
    try {
      await navigator.clipboard.writeText(setupLinkUrl)
      toast.success('Setup link copied')
    } catch {
      toast.error('Copy failed — select the link manually')
    }
  }

  return (
    <Dialog open={open} onOpenChange={(o) => { if (!o) close() }}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>Add a payment method</DialogTitle>
        </DialogHeader>
        <div className="space-y-4">
          <p className="text-sm text-muted-foreground">
            The customer enters their card details on Stripe's hosted form. No card data touches this dashboard.
          </p>

          <div className="space-y-2">
            <Label className="text-xs">Recipient</Label>
            <Input
              value={customerEmail || ''}
              readOnly
              className="text-sm"
              placeholder="No email on file"
            />
            <Label className="text-xs pt-1">Optional note</Label>
            <textarea
              value={note}
              onChange={(e) => setNote(e.target.value)}
              placeholder="e.g. Your card on file expired last week — here's a link to update it."
              maxLength={2000}
              rows={3}
              disabled={emailOff.disabled}
              className="w-full text-sm px-3 py-2 border border-input rounded-md bg-background resize-none"
            />
            <Button
              className="w-full"
              onClick={() => void handleSendEmail()}
              disabled={loading === 'send' || !customerEmail || emailOff.disabled}
              title={!customerEmail ? 'Add an email on the customer record first' : undefined}
            >
              {loading === 'send' ? 'Sending…' : 'Send email'}
            </Button>
            {emailOff.note && <p className="text-xs text-muted-foreground">{emailOff.note}</p>}
          </div>

          <div className="relative">
            <Separator />
            <span className="absolute left-1/2 -translate-x-1/2 -top-2.5 px-2 bg-background text-xs text-muted-foreground">
              or
            </span>
          </div>

          <div className="space-y-2">
            <p className="text-xs text-muted-foreground">
              Share via Slack, SMS, or another channel.
            </p>
            {setupLinkUrl ? (
              <div className="flex gap-2">
                <Input
                  value={setupLinkUrl}
                  readOnly
                  onClick={(e) => (e.target as HTMLInputElement).select()}
                  className="font-mono text-xs"
                />
                <Button size="sm" variant="outline" onClick={copyExisting}>Copy</Button>
              </div>
            ) : (
              <Button
                className="w-full"
                variant="outline"
                onClick={() => void handleMintCopyLink()}
                disabled={loading === 'copy'}
              >
                {loading === 'copy' ? 'Generating…' : 'Copy link'}
              </Button>
            )}
            <p className="text-xs text-muted-foreground">
              Link is single-use and expires in ~24 hours.
            </p>
          </div>
        </div>
        <DialogFooter>
          <Button variant="ghost" onClick={close}>Close</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

import { useRef, useState, type ReactNode } from 'react'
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
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'

export interface TypedConfirmDialogProps {
  open: boolean
  onOpenChange: (open: boolean) => void
  title: string
  description?: ReactNode
  /**
   * The word to type before the button works. Upper and lower case are the
   * same.
   */
  confirmWord: string
  confirmLabel: string
  /**
   * The text of the button that closes the dialog. Name what is kept, such as
   * "Keep subscription", where "Cancel" could be read as the action.
   */
  cancelLabel?: string
  onConfirm: () => void
  loading?: boolean
  /**
   * More choices between the text and the box, when the action needs a second
   * decision. Writing off an invoice, for example, also asks whether to stop
   * the subscription. Something that needs its own confirmation needs its own
   * dialog.
   */
  children?: ReactNode
  /** Why the last try was refused. It stays on screen. */
  notice?: ReactNode
}

/**
 * Asks the user to type a word before an action that cannot be undone, such as
 * voiding an invoice, ending a plan or deleting a webhook endpoint. For one
 * that can be undone, such as archiving, use an AlertDialog.
 */
export function TypedConfirmDialog({
  open,
  onOpenChange,
  title,
  description,
  confirmWord,
  confirmLabel,
  cancelLabel = 'Cancel',
  onConfirm,
  loading = false,
  children,
  notice,
}: TypedConfirmDialogProps) {
  const [typed, setTyped] = useState('')
  const inputRef = useRef<HTMLInputElement>(null)

  // Clear the typed text when the dialog closes, whatever closed it. This runs
  // during the render and not in an effect. With an effect, the old text would
  // show for a moment.
  const [prevOpen, setPrevOpen] = useState(open)
  if (prevOpen !== open) {
    setPrevOpen(open)
    if (!open) setTyped('')
  }

  const matches = typed.trim().toUpperCase() === confirmWord.toUpperCase()

  return (
    <AlertDialog open={open} onOpenChange={onOpenChange}>
      <AlertDialogContent>
        <AlertDialogHeader>
          <AlertDialogTitle>{title}</AlertDialogTitle>
          {description && <AlertDialogDescription>{description}</AlertDialogDescription>}
        </AlertDialogHeader>

        {notice}

        {children}

        <div className="space-y-2">
          <Label htmlFor="typed-confirm-input" className="text-sm">
            Type{' '}
            <span className="font-mono font-semibold text-foreground">{confirmWord}</span>{' '}
            to confirm
          </Label>
          <Input
            id="typed-confirm-input"
            ref={inputRef}
            value={typed}
            onChange={(e) => setTyped(e.target.value)}
            placeholder={confirmWord}
            autoComplete="off"
            autoCapitalize="characters"
            spellCheck={false}
            disabled={loading}
            onKeyDown={(e) => {
              if (e.key === 'Enter' && matches && !loading) {
                e.preventDefault()
                onConfirm()
              }
            }}
          />
        </div>

        <AlertDialogFooter>
          <AlertDialogCancel disabled={loading}>{cancelLabel}</AlertDialogCancel>
          <AlertDialogAction
            variant="destructive"
            onClick={onConfirm}
            disabled={!matches || loading}
          >
            {confirmLabel}
          </AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  )
}

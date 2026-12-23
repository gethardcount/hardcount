import type { ReactNode } from 'react'
import { AlertCircle } from 'lucide-react'

import { Button } from '@/components/ui/button'
import { CopyButton } from '@/components/CopyButton'
import { errorRequestId, loadErrorSentence, rawErrorDetail } from '@/lib/errorCopy'
import { cn } from '@/lib/utils'

// LoadError is what a page or card shows when its data didn't load. It must
// never look like "nothing here": an empty list after a failed request told
// operators they had no plans, rates or prices when the request had failed.
//
// Title names what didn't load; the sentence comes from lib/errorCopy (the
// same words an error toast would use, except a 429, which says the load
// will try again by itself); Retry runs the load again, and retryLabel
// names the button when onRetry does something else (Reload). The raw
// error and a server fault's request id sit in a collapsed Details, so a
// screenshot sent to support still carries them. Children, when given, are a
// line under the sentence that says what the operator can do meanwhile.
export function LoadError({
  what,
  error,
  onRetry,
  retryLabel = 'Retry',
  className,
  children,
}: {
  // Fills "Couldn't load {what}", e.g. "price lists", "this plan".
  what: string
  error: unknown
  onRetry?: () => void
  retryLabel?: string
  className?: string
  children?: ReactNode
}) {
  const raw = rawErrorDetail(error)
  const requestId = errorRequestId(error)
  return (
    <div role="alert" className={cn('flex flex-col items-center px-6 py-10 text-center', className)}>
      <AlertCircle size={20} className="mb-2 text-destructive" aria-hidden />
      <p className="text-sm font-medium text-foreground">Couldn't load {what}</p>
      <p className="mt-1 max-w-md text-sm text-muted-foreground">{loadErrorSentence(error)}</p>
      {children && <p className="mt-1 max-w-md text-sm text-muted-foreground">{children}</p>}
      {onRetry && (
        <Button variant="outline" size="sm" className="mt-3" onClick={onRetry}>
          {retryLabel}
        </Button>
      )}
      {(raw || requestId) && (
        <details className="mt-3 max-w-md text-xs text-muted-foreground">
          <summary className="cursor-pointer hover:text-foreground">Details</summary>
          <div className="mt-2 space-y-1 text-left">
            {raw && <p className="break-words">{raw}</p>}
            {requestId && (
              <p className="flex items-center gap-1.5">
                Error ID: <span className="font-mono">{requestId}</span>
                <CopyButton text={requestId} title="Copy error ID" />
              </p>
            )}
          </div>
        </details>
      )}
    </div>
  )
}

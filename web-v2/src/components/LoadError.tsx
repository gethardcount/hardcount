import type { ReactNode } from 'react'
import { AlertCircle } from 'lucide-react'

import { Button } from '@/components/ui/button'
import { CopyButton } from '@/components/CopyButton'
import { errorRequestId, loadErrorSentence, rawErrorDetail } from '@/lib/errorCopy'
import { cn } from '@/lib/utils'

// LoadError is what a page or card shows when its data did not load. Never show
// an empty list instead. The operator would think that there is nothing.
//
// The title names what did not load. The sentence is the one that an error
// toast has (lib/errorCopy), except for a 429, which says that it will try
// again by itself. Retry loads again. Set retryLabel when onRetry does
// something else. The raw error and the request ID are in Details, for support.
// children is one line below the sentence that says what the operator can do
// meanwhile.
export function LoadError({
  what,
  error,
  onRetry,
  retryLabel = 'Retry',
  className,
  children,
}: {
  // Completes "Couldn't load …", such as "price lists" or "this plan".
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

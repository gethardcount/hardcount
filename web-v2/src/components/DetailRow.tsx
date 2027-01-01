import type { ReactNode } from 'react'
import { cn } from '@/lib/utils'

// One label and its value in a detail card. On a phone the value is below the
// label, and on a wider screen beside it. Long text without spaces, such as an
// email, wraps and does not run over the label.
export function DetailRow({
  label,
  labelClassName,
  children,
}: {
  label: ReactNode
  labelClassName?: string
  children: ReactNode
}) {
  return (
    <div className="flex flex-col items-start gap-1 px-6 py-3 sm:flex-row sm:items-center sm:justify-between sm:gap-4">
      <span className={cn('text-sm text-muted-foreground sm:shrink-0', labelClassName)}>{label}</span>
      <div className="flex min-w-0 max-w-full flex-wrap items-center gap-x-2 gap-y-1 text-sm text-foreground wrap-anywhere sm:justify-end sm:text-right">
        {children}
      </div>
    </div>
  )
}

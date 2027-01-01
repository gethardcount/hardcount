import type { ReactNode } from 'react'
import { AlertCircle, AlertTriangle, Info, type LucideIcon } from 'lucide-react'

import { CALLOUT_TONE_CLASSES, type CalloutTone } from '@/lib/calloutTone'
import { cn } from '@/lib/utils'

const DEFAULT_ICONS: Record<CalloutTone, LucideIcon> = {
  neutral: Info,
  amber: AlertTriangle,
  red: AlertCircle,
}

// NoticeRow is a notice on one line below the header: an icon, a title, a
// sentence and a button. A page shows only its most urgent notice as a box
// (Callout), and the others like this. The icon keeps the color, so that a
// warning still looks like one.
export function NoticeRow({
  tone = 'neutral',
  icon,
  title,
  children,
  action,
  className,
}: {
  tone?: CalloutTone
  icon?: LucideIcon
  title: ReactNode
  children?: ReactNode
  action?: ReactNode
  className?: string
}) {
  const Icon = icon ?? DEFAULT_ICONS[tone]
  return (
    <div role="status" className={cn('flex flex-wrap items-center gap-x-2 gap-y-1 text-sm text-muted-foreground', className)}>
      {/* Keep the icon beside the first line. Otherwise it would get a line of
          its own on a phone. */}
      <span className="flex min-w-0 items-start gap-2">
        <Icon size={14} aria-hidden className={cn('mt-[3px] shrink-0', CALLOUT_TONE_CLASSES[tone].icon)} />
        <span className="min-w-0">
          <span className="font-medium text-foreground">{title}.</span>
          {children && <> {children}</>}
        </span>
      </span>
      {action}
    </div>
  )
}

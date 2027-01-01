import { ArrowDown, ArrowUp, Minus } from 'lucide-react'
import { cn } from '@/lib/utils'

interface DeltaBadgeProps {
  current: number
  previous: number
  className?: string
}

// DeltaBadge shows the change from the period before in percent. Its label for
// screen readers says the direction too, because color alone is not enough.
export function DeltaBadge({ current, previous, className }: DeltaBadgeProps) {
  // From zero, a percentage cannot be worked out.
  let pct: number | null = null
  if (previous === 0 && current === 0) pct = 0
  else if (previous === 0) pct = null
  else pct = ((current - previous) / Math.abs(previous)) * 100

  const direction = pct === null ? 'n/a' : pct > 0 ? 'up' : pct < 0 ? 'down' : 'flat'
  const color = direction === 'up'
    ? 'text-success-foreground'
    : direction === 'down'
      ? 'text-destructive'
      : 'text-muted-foreground'

  const label = pct === null
    ? 'no prior data'
    : `${Math.abs(pct).toFixed(Math.abs(pct) < 10 ? 1 : 0)}% ${direction === 'up' ? 'higher' : direction === 'down' ? 'lower' : 'unchanged'} than prior period`

  return (
    <span
      className={cn('inline-flex items-center gap-0.5 text-xs font-medium tabular-nums', color, className)}
      aria-label={label}
      title={label}
    >
      {pct === null ? (
        <span className="text-muted-foreground">—</span>
      ) : direction === 'up' ? (
        <ArrowUp size={12} aria-hidden />
      ) : direction === 'down' ? (
        <ArrowDown size={12} aria-hidden />
      ) : (
        <Minus size={12} aria-hidden />
      )}
      {pct !== null && <span>{Math.abs(pct).toFixed(Math.abs(pct) < 10 ? 1 : 0)}%</span>}
    </span>
  )
}

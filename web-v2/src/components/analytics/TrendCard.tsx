import type { ReactNode } from 'react'
import { Card, CardContent } from '@/components/ui/card'
import { DeltaBadge } from './DeltaBadge'

interface TrendCardProps {
  label: string
  value: ReactNode
  // A second line under the value, such as "2,345 invoices paid".
  hint?: ReactNode
  current?: number
  previous?: number
  // If both are given, the card shows the change between them.
  className?: string
  // What the number counts, as small text at the bottom. Never show it only on
  // hover, which a touch screen and a keyboard do not have.
  definition?: string
}

// TrendCard is a card on Home: a label, a value, the change from the period
// before, a second line and what the number counts.
export function TrendCard({
  label,
  value,
  hint,
  current,
  previous,
  className,
  definition,
}: TrendCardProps) {
  const showDelta = typeof current === 'number' && typeof previous === 'number'

  return (
    <Card className={className}>
      <CardContent className="p-5">
        <p className="text-xs uppercase tracking-wider text-muted-foreground">{label}</p>
        <div className="flex items-baseline gap-2 mt-1">
          <p className="text-[28px] font-semibold tabular-nums leading-none text-foreground">{value}</p>
          {showDelta && (
            <DeltaBadge current={current!} previous={previous!} />
          )}
        </div>
        {hint && <p className="text-xs text-muted-foreground mt-1.5">{hint}</p>}
        {definition && <p className="text-xs text-muted-foreground mt-2">{definition}</p>}
      </CardContent>
    </Card>
  )
}

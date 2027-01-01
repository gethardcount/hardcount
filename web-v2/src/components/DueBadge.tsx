import { Badge } from '@/components/ui/badge'
import { calendarDaysUntil } from '@/lib/dates'
import type { EffectiveNow } from '@/lib/effectiveNow'

interface DueBadgeProps {
  dueAt?: string | null
  warningDays?: number
  className?: string
  // The current time (useNowFor or useNowResolver). Without it, no badge is
  // drawn.
  now: EffectiveNow | undefined
}

// DueBadge says when an invoice is due: "Past due", "Due today" or "Due in N
// days". Never say "Expired". An invoice can still be paid, credited or voided
// after its due date.
export function DueBadge({ dueAt, warningDays = 3, className, now }: DueBadgeProps) {
  if (!dueAt || now === undefined) return null

  // Count days in the account's zone, as the date beside the badge does. The
  // badge says "Due today" for the whole day, and "Past due 1d" from the next.
  const days = calendarDaysUntil(dueAt, now)

  if (days < 0) {
    const overdue = Math.abs(days)
    return (
      <Badge variant="destructive" className={className}>
        {overdue === 1 ? 'Past due 1d' : `Past due ${overdue}d`}
      </Badge>
    )
  }
  if (days === 0) {
    return <Badge variant="warning" className={className}>Due today</Badge>
  }
  if (days <= warningDays) {
    return <Badge variant="warning" className={className}>Due in {days}d</Badge>
  }
  if (days <= 30) {
    return (
      <Badge variant="outline" className={`text-muted-foreground ${className ?? ''}`}>
        Due in {days}d
      </Badge>
    )
  }
  return (
    <Badge variant="success" className={className}>
      Due in {days}d
    </Badge>
  )
}

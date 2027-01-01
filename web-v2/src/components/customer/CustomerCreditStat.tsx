import { Link } from 'react-router-dom'
import { formatCents } from '@/lib/api'
import { cn } from '@/lib/utils'
import { useCustomerCreditFigure } from '@/hooks/useCustomerCreditFigure'
import { Button } from '@/components/ui/button'

// CustomerCreditStat is the credit at the top of the customer page: what is
// left, what it is made of, and how far below zero it is (lib/liveCredit). Each
// currency has its own figure, and they are never added. Without credit and
// usage, it shows zero in the customer's billing currency. If it could not be
// read, it shows a dash and Retry, never zero.
export function CustomerCreditStat({ customerId, zeroCurrency }: { customerId: string; zeroCurrency?: string }) {
  const { figure, live, settled } = useCustomerCreditFigure(customerId)
  const cell = 'flex-1 min-w-0 px-6 py-4'

  if (live.isError && settled.isError) {
    return (
      <div className={cell}>
        <p className="text-sm text-muted-foreground">Credit balance</p>
        <div className="flex items-center gap-2 mt-1">
          <p className="text-sm font-medium text-foreground" title="Couldn't load the credit balance">—</p>
          <Button variant="outline" size="xs" onClick={() => { void live.refetch(); void settled.refetch() }}>Retry</Button>
        </div>
      </div>
    )
  }

  const amount = !figure
    ? '—'
    : figure.figures.length === 0
      ? (zeroCurrency ? formatCents(0, zeroCurrency) : '—')
      : figure.figures.map(f => formatCents(f.cents, f.currency)).join(' · ')
  const value = (
    <>
      <p className="text-sm text-muted-foreground">{figure?.label ?? 'Credit left'}</p>
      <p className={cn('text-sm font-medium mt-1', figure?.figures.some(f => f.cents > 0) ? 'text-success-foreground' : 'text-foreground')}>{amount}</p>
      {/* What it is made of, if there is one currency. The Credits section has
          that for each. */}
      {figure?.figures.length === 1 && figure.figures[0].line && (
        <p className="text-xs text-muted-foreground mt-0.5">{figure.figures[0].line}</p>
      )}
      {figure?.figures.length === 1 && figure.figures[0].pastZero && (
        <p className="text-xs text-warning-foreground mt-0.5">{figure.figures[0].pastZero}</p>
      )}
    </>
  )

  // Retry is a button, so it cannot be inside the link to the ledger.
  if (figure?.note) {
    return (
      <div className={cell}>
        {value}
        <div className="flex flex-wrap items-center gap-2 mt-1">
          <p className="text-xs text-muted-foreground">{figure.note}</p>
          <Button variant="outline" size="xs" onClick={() => live.refetch()}>Retry</Button>
        </div>
      </div>
    )
  }
  return (
    <Link to={`/credits?customer=${customerId}`} className={cn(cell, 'hover:bg-accent/50 transition-colors')}>
      {value}
    </Link>
  )
}

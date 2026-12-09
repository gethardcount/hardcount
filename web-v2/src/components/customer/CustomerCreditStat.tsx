import { Link } from 'react-router-dom'
import { formatCents } from '@/lib/api'
import { cn } from '@/lib/utils'
import { useCustomerCreditFigure } from '@/hooks/useCustomerCreditFigure'
import { Button } from '@/components/ui/button'

// CustomerCreditStat is the customer page's top credit figure: what is left,
// with its parts and how far past zero beside it (lib/liveCredit). One figure
// per currency, never added together; a customer with no credit and no usage
// reads zero in its billing currency.
// No zero fallback for a failed read: a dash with Retry.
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
      {/* The parts, when there is one currency; the Credits section has them for each. */}
      {figure?.figures.length === 1 && figure.figures[0].line && (
        <p className="text-xs text-muted-foreground mt-0.5">{figure.figures[0].line}</p>
      )}
      {figure?.figures.length === 1 && figure.figures[0].pastZero && (
        <p className="text-xs text-warning-foreground mt-0.5">{figure.figures[0].pastZero}</p>
      )}
    </>
  )

  // The Retry button cannot sit inside the link to the ledger.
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

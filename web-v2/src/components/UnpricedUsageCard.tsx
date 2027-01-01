import { useState } from 'react'
import { Link } from 'react-router-dom'
import { useQuery } from '@tanstack/react-query'
import { api, formatDate, formatLineQuantity, getCurrencySymbol } from '@/lib/api'
import { UNPRICED_CARD_LINE, UNPRICED_CARD_TITLE, addPriceLink, costText, notTextNote, reasonText, shownLabels } from '@/lib/unpricedList'
import { Labels } from '@/components/PlanPricesCard'
import { Button } from '@/components/ui/button'
import { Card, CardContent } from '@/components/ui/card'

// SHOWN is how many lines are listed before "Show all".
const SHOWN = 5

// usd returns a provider's cost, given in US cents, as the Margin card shows
// it: two places from $0.10, and four below that.
function usd(cents: string): string {
  const d = Number(cents) / 100
  const places = d >= 0.1 ? 2 : 4
  return `${getCurrencySymbol('USD')}${d.toLocaleString('en-US', { minimumFractionDigits: places, maximumFractionDigits: places })}`
}

// UnpricedUsageCard is the list on Home of usage that no price bills. Each line
// has an "Add price" button, which opens the plan's Add price dialog with the
// meter and labels filled in. Without such usage it shows nothing.
export function UnpricedUsageCard() {
  const [all, setAll] = useState(false)
  const { data } = useQuery({ queryKey: ['unpriced-usage'], queryFn: api.listUnpricedUsage })
  const lines = data?.data ?? []
  const named = lines.length > 0
  const { data: meters } = useQuery({ queryKey: ['meters'], queryFn: () => api.listMeters(), enabled: named })
  const { data: plans } = useQuery({ queryKey: ['plans'], queryFn: api.listPlans, enabled: named })
  if (!named) return null
  const meterOf = (id: string) => meters?.data.find(m => m.id === id)
  const planOf = (id: string) => plans?.data.find(p => p.id === id)
  const shown = all ? lines : lines.slice(0, SHOWN)

  return (
    <Card className="mt-6" role="region" aria-label={UNPRICED_CARD_TITLE}>
      <CardContent className="p-0">
        <div className="px-5 py-3 border-b border-border">
          <p className="text-sm font-medium text-foreground">{UNPRICED_CARD_TITLE}</p>
          <p className="text-xs text-muted-foreground mt-0.5">{UNPRICED_CARD_LINE}</p>
        </div>
        <div className="divide-y divide-border">
          {shown.map(l => {
            const meter = meterOf(l.meter_id)
            const labels = shownLabels(l.labels)
            const note = notTextNote(l.labels)
            return (
              <div key={`${l.plan_id} ${l.meter_id} ${JSON.stringify(l.labels)}`} data-testid="unpriced-line"
                className="flex flex-col gap-2 px-5 py-3 sm:flex-row sm:items-start sm:justify-between">
                <div className="min-w-0 space-y-1">
                  <p className="flex flex-wrap items-baseline gap-x-2 text-sm">
                    <Link to={`/plans/${l.plan_id}`} className="font-medium text-foreground hover:text-primary transition-colors">
                      {planOf(l.plan_id)?.name ?? l.plan_id}
                    </Link>
                    <span className="text-muted-foreground">·</span>
                    <span className="text-foreground">{meter?.name ?? l.meter_id}</span>
                  </p>
                  {Object.keys(labels).length > 0
                    ? <Labels match={labels} />
                    : <p className="text-xs text-muted-foreground">No labels</p>}
                  <p className="text-xs text-muted-foreground">{reasonText(l.reason)}</p>
                  {note && <p className="text-xs text-warning-foreground">{note}</p>}
                  <p className="text-sm text-foreground tabular-nums">
                    {formatLineQuantity(l.quantity)}{meter?.unit ? ` ${meter.unit}` : ''}
                    <span className="text-muted-foreground">
                      {' '}· {l.customers.toLocaleString('en-US')} {l.customers === 1 ? 'customer' : 'customers'}
                      {' '}· since {formatDate(l.first_at)}
                    </span>
                  </p>
                  <p className="text-xs text-muted-foreground">{costText(l, usd)}</p>
                </div>
                <Button size="sm" variant="outline" className="shrink-0 self-start" render={<Link to={addPriceLink(l)} />}>
                  Add price
                </Button>
              </div>
            )
          })}
        </div>
        {lines.length > SHOWN && (
          <div className="px-5 py-2 border-t border-border">
            <Button variant="ghost" size="sm" onClick={() => setAll(v => !v)}>
              {all ? 'Show fewer' : `Show all ${lines.length}`}
            </Button>
          </div>
        )}
      </CardContent>
    </Card>
  )
}

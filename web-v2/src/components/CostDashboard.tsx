// A customer's usage, in two parts. UpcomingInvoicesSection shows the current
// period: how far it is, the total so far and the last invoice. ActivitySection
// shows the usage of a chosen time range, by day and by meter.
//
// They are not tabs, because they answer different questions. Just after a new
// period starts, the first shows $0 although the customer used much the day
// before, and only the second shows that.

import { money, unitScale } from '@/lib/priceDisplay'
import { invoiceLabel } from '@/lib/invoiceDocument'
import { useState, useMemo } from 'react'
import { Link } from 'react-router-dom'
import { useQuery } from '@tanstack/react-query'
import { ResponsiveContainer, BarChart, Bar, XAxis, YAxis, Tooltip, CartesianGrid } from 'recharts'
import { api, amountsByCurrencyText, formatCents, formatRate, formatDate } from '@/lib/api'
import { compactAxisTick, utcBucketLabel } from '@/lib/chartLabels'
import type { Customer, CustomerUsage, CustomerUsageMeter, CustomerUsagePrice, Subscription, Invoice, InvoicePreview } from '@/lib/api'
import { cn } from '@/lib/utils'
import { rollingWindow, sinceMs, type EffectiveNow } from '@/lib/effectiveNow'
import { cycleProgress } from '@/lib/dates'
import { useNowFor, useNowResolver } from '@/hooks/useNow'
import { fetchCustomerUsageOrNull, useCurrentCycleUsage, useLatestUsageAt } from '@/hooks/useCustomerUsageWindows'
import { useCustomerSubscriptions } from '@/hooks/useCustomerCurrency'
import { DEFAULT_ACTIVITY_PRESET, isOutsideWindow, rangeIncluding, usageWindowIsEmpty } from '@/lib/usageWindow'

import { Card, CardContent } from '@/components/ui/card'
import { LoadError } from '@/components/LoadError'
import { Callout } from '@/components/Callout'
import { Button } from '@/components/ui/button'
import { activityCyclePeriodLabel, activityTotalLabel, usageNote } from '@/lib/activityPeriod'
import { UNPRICED_SENTENCE, UNPRICED_TITLE, meterQuantityLine, unpricedLine, unpricedMeters } from '@/lib/unpricedUsage'
import { previewView } from '@/lib/invoicePreview'
import { invoicePreviewNotes } from '@/lib/invoicePreviewNotes'
import { Badge } from '@/components/ui/badge'
import { StatusBadge } from '@/components/StatusBadge'
import { invoiceStatus } from '@/lib/statusLabels'
import { invoiceRowAmount } from '@/lib/invoiceTerminal'
import { Tabs, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { ChevronDown, ChevronRight, Activity, Loader2, Receipt } from 'lucide-react'

// ============================================================================
// Top-level wrapper
// ============================================================================

// The sections below take the time from hooks/useNow, and leave out what
// depends on it until it is known.
//
// currency is the customer's currency (useCustomerCurrency). It is used where
// the server sent none, such as the $0 of a range without usage. While it is
// undefined, such an amount shows as "—".
export function CostDashboard({ customer, currency }: { customer: Customer; currency?: string }) {
  return (
    <div className="space-y-6">
      <UpcomingInvoicesSection customerId={customer.id} />
      <ActivitySection customer={customer} currency={currency} />
    </div>
  )
}

// ============================================================================
// Upcoming invoice: the plan's period, its total so far and last invoice
// ============================================================================

function UpcomingInvoicesSection({ customerId }: { customerId: string }) {
  const { data: subsRes, isLoading, isError, error, refetch } = useCustomerSubscriptions(customerId, 'active')

  // The current time, for the days left and the age of an invoice. Undefined
  // until the customer has loaded.
  const resolveNow = useNowResolver()

  // A customer has at most one active subscription.
  const sub: Subscription | undefined = subsRes?.data[0]

  return (
    <section>
      <h2 className="text-base font-semibold text-foreground mb-3">Upcoming invoice</h2>

      {isLoading ? (
        <Card>
          <CardContent className="p-8 flex justify-center">
            <Loader2 size={20} className="animate-spin text-muted-foreground" />
          </CardContent>
        </Card>
      ) : isError && !subsRes ? (
        <Card>
          <CardContent className="p-0">
            <LoadError what="this customer's plan" error={error} onRetry={() => { void refetch() }} />
          </CardContent>
        </Card>
      ) : !sub ? (
        <Card>
          <CardContent className="p-8 text-center">
            <Receipt size={20} className="mx-auto text-muted-foreground mb-3" />
            <p className="text-sm text-muted-foreground">
              Not on a plan. Put the customer on one to see their upcoming invoice.
            </p>
          </CardContent>
        </Card>
      ) : (
        <UpcomingInvoiceCard sub={sub} customerId={customerId} effectiveNow={resolveNow(sub)} />
      )}
    </section>
  )
}

function UpcomingInvoiceCard({ sub, customerId, effectiveNow }: { sub: Subscription; customerId: string; effectiveNow: EffectiveNow | undefined }) {
  // The plan's next invoice, with the usage so far, from create_preview. If
  // that fails, the error is shown with Retry. Without usage it shows $0.00 and
  // the server's notes.
  const { data: preview, error: previewError, refetch: refetchPreview, isFetching: previewFetching } = useQuery({
    queryKey: ['upcoming-preview', customerId, sub.id],
    queryFn: () => api.createInvoicePreview({ customer_id: customerId }),
    retry: false,
  })
  const view = previewView(preview, previewError, preview?.totals[0]?.currency ?? 'USD')
  const notes = preview ? invoicePreviewNotes(preview).notes : []

  // The newest invoice that is not a draft. It is a query of its own, so that
  // the rest of the card does not wait for it.
  const { data: lastInvoice } = useQuery({
    queryKey: ['last-invoice', customerId, sub.id],
    queryFn: async () => {
      try {
        const r = await api.listInvoices(
          `customer_id=${encodeURIComponent(customerId)}&subscription_id=${encodeURIComponent(sub.id)}&limit=${LAST_INVOICE_SCAN}`,
        )
        return r.data?.find(inv => inv.status !== 'draft') ?? null
      } catch {
        return null
      }
    },
  })

  return (
    <Card>
      <CardContent className="p-5 space-y-4">
        {/* Header: the plan's name, the subscription's ID and how far the
            period is */}
        <div className="space-y-2">
          <div className="flex items-baseline justify-between gap-3">
            <p className="text-sm font-medium text-foreground">
              {planNameFromPreview(preview) || 'Subscription'}
            </p>
            <span className="text-[10px] text-muted-foreground font-mono truncate max-w-[180px]" title={sub.id}>
              {sub.id}
            </span>
          </div>
          {sub.current_billing_period_start && sub.current_billing_period_end && (
            <CycleProgress
              start={sub.current_billing_period_start}
              end={sub.current_billing_period_end}
              label={sub.current_billing_period_display}
              now={effectiveNow}
            />
          )}
        </div>

        {view.kind === 'lines' || view.kind === 'empty' ? (
          <div className="flex items-baseline justify-between pt-1">
            <p className="text-xs uppercase tracking-wide text-muted-foreground">Total so far</p>
            <p className="text-2xl font-semibold tabular-nums">{formatCents(view.total, view.currency)}</p>
          </div>
        ) : view.kind === 'none' ? (
          <p className="text-xs text-muted-foreground">{view.message}</p>
        ) : view.kind === 'error' ? (
          <div className="flex items-center justify-between gap-3">
            <p className="text-xs text-muted-foreground">Couldn&apos;t load the total so far.</p>
            <Button size="sm" variant="outline" onClick={() => refetchPreview()} disabled={previewFetching}>Retry</Button>
          </div>
        ) : null}
        {notes.length > 0 && (view.kind === 'lines' || view.kind === 'empty') && (
          <div className="space-y-1 text-xs text-muted-foreground">
            {notes.map((w, i) => <p key={i}>{w}</p>)}
          </div>
        )}

        {/* The last invoice, which shows where the earlier usage went */}
        {lastInvoice && <LastInvoiceLine invoice={lastInvoice} effectiveNow={effectiveNow} />}
      </CardContent>
    </Card>
  )
}

function planNameFromPreview(preview: InvoicePreview | null | undefined): string | undefined {
  return preview?.plan_name
}

// CycleProgress draws the period and a bar that shows how far it is. Without
// now, or with dates that cannot be read, it leaves out the bar and the day
// count.
function CycleProgress({ start, end, label, now }: { start: string; end: string; label?: string; now: EffectiveNow | undefined }) {
  const progress = now === undefined ? undefined : cycleProgress(start, end, now)

  return (
    <div className="space-y-1">
      <div className="flex items-center justify-between text-xs text-muted-foreground tabular-nums">
        <span>
          {label || formatDate(start)}
        </span>
        {progress && (
          <span>
            Day {progress.day} of {progress.totalDays} · {Math.floor(progress.pct)}%
          </span>
        )}
      </div>
      <div className="h-1.5 rounded-full bg-muted overflow-hidden">
        {progress && <div className="h-full bg-primary rounded-full" style={{ width: `${progress.pct}%` }} />}
      </div>
    </div>
  )
}

// How many of the newest invoices are read to find one that is not a draft.
// Only an invoice that an operator added by hand, which v0.15.0 still allowed,
// can be a draft here.
const LAST_INVOICE_SCAN = 10

function LastInvoiceLine({ invoice, effectiveNow }: { invoice: Invoice; effectiveNow: EffectiveNow | undefined }) {
  const finalizedAgo = invoice.created_at && effectiveNow !== undefined ? timeAgo(invoice.created_at, effectiveNow) : ''

  return (
    <Link
      to={`/invoices/${invoice.id}`}
      className="flex items-center justify-between gap-3 pt-3 border-t border-border text-xs hover:bg-muted/30 -mx-5 px-5 -mb-5 pb-3 transition-colors"
    >
      <div className="flex items-center gap-2 min-w-0">
        <span className="text-muted-foreground">Last invoice:</span>
        {/* Show the same badge as the invoice list. payment_status would say
            "pending" for a voided invoice. */}
        <StatusBadge status={invoiceStatus(invoice, effectiveNow)} />
        <span className="font-mono text-foreground truncate">{invoiceLabel(invoice)}</span>
      </div>
      <div className="flex items-center gap-2 shrink-0">
        <span className="font-medium tabular-nums text-foreground">
          {invoiceRowAmount(invoice)}
        </span>
        {finalizedAgo && <span className="text-muted-foreground">· {finalizedAgo}</span>}
      </div>
    </Link>
  )
}

// timeAgo returns "X ago", up to weeks and months, because an invoice can be
// old.
function timeAgo(iso: string, now: EffectiveNow): string {
  const m = Math.floor(sinceMs(iso, now) / 60_000)
  if (m < 1) return 'just now'
  if (m < 60) return `${m}m ago`
  const h = Math.floor(m / 60)
  if (h < 24) return `${h}h ago`
  const d = Math.floor(h / 24)
  if (d < 7) return `${d}d ago`
  const w = Math.floor(d / 7)
  if (w < 5) return `${w}w ago`
  const mo = Math.floor(d / 30)
  return `${mo}mo ago`
}

// ============================================================================
// Activity: the usage of a time range, as a chart and by meter
// ============================================================================

type ActivityPreset = 'cycle' | 'last_7d' | 'last_30d' | 'last_90d'

const ACTIVITY_PRESETS: { value: ActivityPreset; label: string }[] = [
  { value: 'cycle', label: 'Cycle' },
  { value: 'last_7d', label: '7d' },
  { value: 'last_30d', label: '30d' },
  { value: 'last_90d', label: '90d' },
]

// activityPresetToParams returns the time range of a preset, which ends at now.
// For 'cycle' it returns undefined, and the server then takes the current
// period.
function activityPresetToParams(p: ActivityPreset, now: EffectiveNow): { from?: string; to?: string } | undefined {
  if (p === 'cycle') return undefined
  const days = p === 'last_7d' ? 7 : p === 'last_30d' ? 30 : 90
  return rollingWindow(days, now)
}

function ActivitySection({ customer, currency }: { customer: Customer; currency?: string }) {
  const customerId = customer.id
  // Start with the current billing period, like the Upcoming card and the
  // invoice (ADR-121). With the last 30 days, the total would differ from the
  // invoice above it.
  const [preset, setPreset] = useState<ActivityPreset>(DEFAULT_ACTIVITY_PRESET)

  // A range ends at the customer's now. That value stays the same while the
  // page is open (useNowFor), so the query's key does not change. Until it is
  // known, the queries wait and a spinner is shown.
  const now = useNowFor(customer)

  // cycleQuery is the usage of the current period, which the Margin card reads
  // with the same query. A customer without a plan has no current period (422
  // customer_has_no_plan). This card is then empty and shows no error
  // (fetchCustomerUsageOrNull). rollingQuery has 'rolling' in its key, so the
  // two never share an entry.
  const cycleQuery = useCurrentCycleUsage(customer, preset === 'cycle')
  const rollingQuery = useQuery({
    queryKey: ['customer-usage', customerId, 'rolling', preset, now],
    queryFn: () => fetchCustomerUsageOrNull(customerId, activityPresetToParams(preset, now!)),
    enabled: preset !== 'cycle' && now !== undefined,
  })
  const query = preset === 'cycle' ? cycleQuery : rollingQuery
  const { data, error, refetch } = query
  const isLoading = query.isLoading || now === undefined

  // Without usage in the range, link to the customer's newest usage.
  const empty = !!data && usageWindowIsEmpty(data.buckets)
  const latestQuery = useLatestUsageAt(customerId, empty)
  const latestAt = empty && data && latestQuery.data && isOutsideWindow(latestQuery.data, data.period.from, data.period.to)
    ? latestQuery.data
    : null
  const latestHref = latestAt && now !== undefined
    ? (() => {
        const r = rangeIncluding(latestAt, now)
        return `/usage?${new URLSearchParams({ customer: customerId, range: 'custom', from: r.from, to: r.to }).toString()}`
      })()
    : null

  const unpriced = useMemo(() => unpricedMeters(data?.meters ?? []), [data])
  // Show one total for each currency, because amounts in two currencies cannot
  // be added. Do not call total_quantity a number of events. It is the billed
  // quantity, in each meter's own unit.
  const zeroCurrency = data?.totals[0]?.currency ?? currency
  const totalText = data ? (amountsByCurrencyText(data.totals) ?? (zeroCurrency ? formatCents(0, zeroCurrency) : '—')) : ''
  const note = data ? usageNote(data.period) : null

  return (
    <section>
      <div className="flex items-center justify-between gap-4 mb-3">
        <div>
          <h2 className="text-base font-semibold text-foreground">Activity</h2>
          {data?.period && (
            <p className="text-xs text-muted-foreground mt-0.5 tabular-nums">
              {activityCyclePeriodLabel(data.period, undefined) ??
                `${formatDate(data.period.from)} → ${formatDate(data.period.to)}`}
            </p>
          )}
        </div>
        <Tabs value={preset} onValueChange={v => setPreset(v as ActivityPreset)}>
          <TabsList>
            {ACTIVITY_PRESETS.map(p => (
              <TabsTrigger key={p.value} value={p.value} className="text-xs">
                {p.label}
              </TabsTrigger>
            ))}
          </TabsList>
        </Tabs>
      </div>

      {error ? (
        <Card>
          <CardContent className="p-0">
            <LoadError what="activity" error={error} onRetry={() => refetch()} />
          </CardContent>
        </Card>
      ) : isLoading ? (
        <Card>
          <CardContent className="p-8 flex justify-center">
            <Loader2 size={20} className="animate-spin text-muted-foreground" />
          </CardContent>
        </Card>
      ) : !data ? (
        <Card>
          <CardContent className="p-8 text-center">
            <Activity size={20} className="mx-auto text-muted-foreground mb-3" />
            <p className="text-sm text-muted-foreground">
              No usage to show for this period.
              {preset === 'cycle'
                ? " Customer doesn't have an active subscription, or the cycle hasn't started yet."
                : ' Try a different window.'}
            </p>
          </CardContent>
        </Card>
      ) : (
        <div className="space-y-4">
          {/* The total of the range. The period's total is on the Upcoming
              card. */}
          <Card>
            <CardContent className="px-5 py-4">
              <p className="text-xs uppercase tracking-wide text-muted-foreground">{activityTotalLabel(data.period)}</p>
              <p className="text-2xl font-semibold tabular-nums mt-1">{totalText}</p>
              {note && <p className="text-xs text-muted-foreground mt-1">{note}</p>}
              {latestAt && latestHref && (
                <p className="text-xs text-muted-foreground mt-2">
                  No usage in this window. Latest usage: {formatDate(latestAt)}.{' '}
                  <Link to={latestHref} className="underline underline-offset-2 hover:text-foreground">
                    View in Usage events
                  </Link>
                </p>
              )}
            </CardContent>
          </Card>

          {/* The chart by day, left out when there is no usage */}
          {data.buckets.length > 0 && data.meters.length > 0 && <UsageChart usage={data} />}

          {/* Usage that no price bills: the quantity for each meter, with a
              link to it. The server's own warnings go in Details. */}
          {unpriced.length > 0 ? (
            <Callout
              tone="amber"
              title={UNPRICED_TITLE}
              actions={unpriced.length === 1 ? (
                <Button size="sm" variant="outline" render={<Link to={`/meters/${unpriced[0].meterId}`} />}>
                  Open meter
                </Button>
              ) : undefined}
              details={data.warnings.length > 0 ? (
                <ul className="space-y-1">
                  {data.warnings.map((w, i) => <li key={i}>{w}</li>)}
                </ul>
              ) : undefined}
            >
              <p>{UNPRICED_SENTENCE}</p>
              {unpriced.map(m => (
                <p key={m.meterId}>
                  {unpriced.length > 1
                    ? <Link to={`/meters/${m.meterId}`} className="text-primary underline-offset-2 hover:underline">{unpricedLine(m)}</Link>
                    : unpricedLine(m)}
                </p>
              ))}
            </Callout>
          ) : data.warnings.length > 0 && (
            <Callout
              tone="amber"
              title="Usage may be incomplete"
              details={
                <ul className="space-y-1">
                  {data.warnings.map((w, i) => <li key={i}>{w}</li>)}
                </ul>
              }
            >
              The server reported a problem working out this usage; Details has its message.
            </Callout>
          )}

          {/* One card for each meter, with its prices */}
          {data.meters.length === 0 ? (
            <Card>
              <CardContent className="p-8 text-center">
                <p className="text-sm text-muted-foreground">No metered usage in this period.</p>
              </CardContent>
            </Card>
          ) : (
            <div className="space-y-2">
              {data.meters.map(m => (
                <MeterRow key={`${m.meter_id}:${m.currency}`} meter={m} />
              ))}
            </div>
          )}
        </div>
      )}
    </section>
  )
}

// ============================================================================
// UsageChart: one bar for each day, divided by meter
// ============================================================================

function UsageChart({ usage }: { usage: CustomerUsage }) {
  // One series per meter: a meter billed in two currencies comes once per
  // currency, with one daily quantity.
  const meters = useMemo(
    () => usage.meters.filter((m, i, all) => all.findIndex(x => x.meter_id === m.meter_id) === i),
    [usage.meters],
  )
  const data = useMemo(
    () =>
      usage.buckets.map(b => {
        // bucket_start is the UTC midnight at which a day starts. Show it as
        // that day. In the account's zone it would be the day before, anywhere
        // west of UTC.
        const row: Record<string, number | string> = {
          date: b.bucket_start,
          label: utcBucketLabel(b.bucket_start, 'MMM d'),
        }
        for (const m of meters) {
          row[m.meter_id] = Number(b.per_meter[m.meter_id] ?? 0)
        }
        return row
      }),
    [usage.buckets, meters],
  )

  // A meter keeps its color, because it is chosen by its place in the list.
  const palette = ['#6366f1', '#10b981', '#f59e0b', '#ef4444', '#8b5cf6', '#06b6d4', '#ec4899']

  return (
    <Card>
      <CardContent className="p-4">
        <div className="flex items-center justify-between mb-3">
          <p className="text-xs uppercase tracking-wide text-muted-foreground">Daily usage</p>
          <p className="text-xs text-muted-foreground tabular-nums">
            {data.length} day{data.length === 1 ? '' : 's'}
          </p>
        </div>
        <ResponsiveContainer width="100%" height={180}>
          <BarChart data={data} margin={{ top: 4, right: 4, left: 0, bottom: 0 }}>
            <CartesianGrid strokeDasharray="3 3" vertical={false} stroke="rgba(148,163,184,0.2)" />
            <XAxis
              dataKey="label"
              tick={{ fontSize: 10, fill: 'currentColor' }}
              tickLine={false}
              axisLine={false}
              interval="preserveStartEnd"
              minTickGap={20}
            />
            <YAxis
              tick={{ fontSize: 10, fill: 'currentColor' }}
              tickLine={false}
              axisLine={false}
              width="auto"
              tickFormatter={compactAxisTick}
            />
            <Tooltip
              contentStyle={{
                backgroundColor: 'var(--background)',
                border: '1px solid var(--border)',
                borderRadius: 6,
                fontSize: 12,
              }}
              labelFormatter={(label, payload) => {
                if (!payload || !payload[0]) return label
                const date = (payload[0].payload as { date: string }).date
                return utcBucketLabel(date, 'EEE, MMM d')
              }}
              formatter={(value, _name, item) => {
                const meterId = item.dataKey as string
                const meter = meters.find(m => m.meter_id === meterId)
                const label = meter ? meter.meter_name : meterId
                return [`${Number(value).toLocaleString()} ${meter?.unit ?? ''}`, label]
              }}
            />
            {meters.map((m, i) => (
              <Bar
                key={m.meter_id}
                dataKey={m.meter_id}
                stackId="a"
                fill={palette[i % palette.length]}
                radius={i === meters.length - 1 ? [3, 3, 0, 0] : 0}
              />
            ))}
          </BarChart>
        </ResponsiveContainer>
      </CardContent>
    </Card>
  )
}

// ============================================================================
// One card for each meter, with its prices
// ============================================================================

// How many prices a meter shows. The rest are added up in one row, and the CSV
// export has them all.
const RULE_TOP_N = 9

// The ID of the row that adds up the rest
const OTHER = '__other__'

function MeterRow({ meter }: { meter: CustomerUsageMeter }) {
  const [expanded, setExpanded] = useState(false)
  const hasUnmatched = meter.prices.some(r => r.no_price)
  const hasMultipleRules = meter.prices.length > 1 || hasUnmatched

  const visibleRules = useMemo<CustomerUsagePrice[]>(() => {
    // Usage without a price always gets its own rows, at the end. It is not
    // billed, so it must not be hidden among "N more prices".
    const matched = meter.prices.filter(r => !r.no_price)
    const unmatched = meter.prices.filter(r => r.no_price)
    const sorted = [...matched].sort((a, b) => b.amount_cents - a.amount_cents)
    if (sorted.length <= RULE_TOP_N + 1) return [...sorted, ...unmatched]
    const top = sorted.slice(0, RULE_TOP_N)
    const tail = sorted.slice(RULE_TOP_N)
    const otherCents = tail.reduce((sum, r) => sum + r.amount_cents, 0)
    const otherQty = tail.reduce((sum, r) => sum + Number(r.quantity), 0)
    return [
      ...top,
      {
        price_id: OTHER,
        plan_id: '',
        dimension_match: undefined,
        quantity: String(otherQty),
        amount_cents: otherCents,
      },
      ...unmatched,
    ]
  }, [meter.prices])

  return (
    <Card>
      <CardContent className="p-0">
        <button
          type="button"
          className={cn(
            'w-full px-5 py-4 flex items-center gap-4 text-left transition-colors',
            hasMultipleRules && 'hover:bg-muted/30',
          )}
          onClick={() => hasMultipleRules && setExpanded(e => !e)}
          disabled={!hasMultipleRules}
        >
          {hasMultipleRules ? (
            expanded ? (
              <ChevronDown size={14} className="text-muted-foreground shrink-0" />
            ) : (
              <ChevronRight size={14} className="text-muted-foreground shrink-0" />
            )
          ) : (
            <span className="w-3.5" />
          )}
          <div className="flex-1 min-w-0">
            <p className="text-sm font-medium text-foreground truncate">
              {meter.meter_name}
              {hasUnmatched && (
                <span className="ml-2 inline-flex items-center text-[10px] font-medium text-warning-foreground border border-amber-500/40 bg-amber-500/10 px-1.5 py-0.5 rounded">
                  usage with no price
                </span>
              )}
            </p>
            <p className="text-xs text-muted-foreground font-mono">{meterQuantityLine(meter)}</p>
          </div>
          <p className="text-sm font-semibold text-foreground tabular-nums shrink-0">
            {formatCents(meter.total_amount_cents, meter.currency)}
          </p>
        </button>

        {expanded && hasMultipleRules && (
          <div className="border-t border-border bg-muted/20">
            <p className="px-5 pt-3 pb-1 text-[10px] uppercase tracking-wide text-muted-foreground font-medium">
              By price
            </p>
            {visibleRules.map(r => (
              <RuleRow
                key={`${r.plan_id}:${r.price_id ?? 'no_price'}`}
                rule={r}
                otherCount={meter.prices.filter(p => !p.no_price).length - RULE_TOP_N}
                totalCents={meter.total_amount_cents}
                unit={meter.unit}
                currency={meter.currency}
              />
            ))}
          </div>
        )}
      </CardContent>
    </Card>
  )
}

function RuleRow({
  rule,
  otherCount,
  totalCents,
  unit,
  currency,
}: {
  rule: CustomerUsagePrice
  otherCount?: number
  totalCents: number
  unit: string
  currency: string
}) {
  const qty = Number(rule.quantity)
  const pct = totalCents > 0 ? (rule.amount_cents / totalCents) * 100 : 0
  // The rate of the price, as the server sends it (unit_amount_decimal, in
  // cents). The invoice shows the same one. Without it, show no rate. Amount
  // divided by quantity could be a different number, and would hide that the
  // rate is missing. formatRate keeps a rate below one cent from showing as
  // zero.
  const rateCents = rule.unit_amount_decimal ?? null
  const isOther = rule.price_id === OTHER
  const hasDimensions =
    !isOther && rule.dimension_match && Object.keys(rule.dimension_match).length > 0

  if (rule.no_price) {
    // No price of the plan bills this usage. The row is a warning, so it has no
    // rate and no bar.
    return (
      <div className="px-5 py-3 border-b border-border last:border-b-0 space-y-1">
        <div className="flex items-baseline justify-between gap-4">
          <span className="text-xs font-medium text-warning-foreground">
            No price matches this usage
          </span>
          <span className="text-xs font-semibold text-warning-foreground shrink-0">not billed</span>
        </div>
        <div className="text-[10px] text-muted-foreground font-mono">
          {qty.toLocaleString(undefined, { maximumFractionDigits: 4 })} {unit}
        </div>
      </div>
    )
  }

  return (
    <div className="px-5 py-3 border-b border-border last:border-b-0 space-y-1.5">
      <div className="flex items-baseline justify-between gap-4">
        <div className="flex items-center gap-1.5 flex-wrap min-w-0">
          {hasDimensions ? (
            Object.entries(rule.dimension_match!).map(([k, v]) => (
              <span
                key={k}
                className="inline-flex items-center font-mono text-[10px] bg-background border border-border px-1.5 py-0.5 rounded"
              >
                <span className="text-muted-foreground">{k}</span>
                <span className="mx-1 text-muted-foreground/60">=</span>
                <span className="text-foreground">{String(v)}</span>
              </span>
            ))
          ) : isOther ? (
            <span className="text-xs text-muted-foreground italic">({otherCount ?? 0} more prices)</span>
          ) : (
            <Badge variant="secondary" className="font-mono text-[10px] py-0 px-1.5">
              all events
            </Badge>
          )}
        </div>
        <span className="font-semibold text-sm tabular-nums shrink-0">
          {formatCents(rule.amount_cents, currency)}
        </span>
      </div>

      {/* This price's part of the meter's total */}
      <div className="h-1 bg-muted rounded-full overflow-hidden">
        <div
          className="h-full bg-primary/80 rounded-full"
          style={{ width: `${Math.min(100, pct)}%` }}
        />
      </div>

      <div className="flex items-center justify-between text-[10px] text-muted-foreground font-mono">
        <span>
          {qty.toLocaleString(undefined, { maximumFractionDigits: 4 })} {unit}
          {rateCents != null && Number(rateCents) > 0 && !isOther && (
            // Show a token rate for 1M tokens, as the Pricing pages and the
            // invoices do.
            <span className="ml-2">
              @ {unitScale(unit).scale > 0
                ? `${money(String(rateCents), unitScale(unit).scale, currency)} / ${unitScale(unit).per}`
                : `${formatRate(rateCents, currency)}/${unit}`}
            </span>
          )}
        </span>
        <span>{pct.toFixed(pct < 1 ? 1 : 0)}%</span>
      </div>
    </div>
  )
}


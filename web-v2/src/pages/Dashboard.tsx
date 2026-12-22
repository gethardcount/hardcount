import { useMemo, useState } from 'react'
import { invoiceLabel } from '@/lib/invoiceDocument'
import { usePageTitle } from '@/hooks/usePageTitle'
import { Link } from 'react-router-dom'
import { useQuery } from '@tanstack/react-query'
import { api, formatCents } from '@/lib/api'
import { fillRevenueBuckets } from '@/lib/revenueChart'
import { formatCompactCents } from '@/lib/money'
import { ATTENTION_LISTS, homeAttentionLines, type AttentionSeverity } from '@/lib/homeAttention'
import type { Invoice } from '@/lib/api'
import { timeAgo, wallClockNow } from '@/lib/effectiveNow'
import { useNowResolver } from '@/hooks/useNow'
import { CREDIT_HELD_DEFINITION, CREDIT_SOLD_DEFINITION, PAID_DEFINITION, USAGE_BILLED_DEFINITION, amountsCardValue, currencyScopedHint } from '@/lib/homeKpis'
import { LoadError } from '@/components/LoadError'
import { FeedSkeleton } from '@/components/ui/TableSkeleton'
import { cn } from '@/lib/utils'
import { Card, CardContent } from '@/components/ui/card'
import { AlertTriangle, Info, ListChecks } from 'lucide-react'
import { Button } from '@/components/ui/button'
import { useOnboardingSteps } from '@/hooks/useOnboardingSteps'
import { SetupChecklistCard } from '@/components/OnboardingLauncher'
import { UnpricedUsageCard } from '@/components/UnpricedUsageCard'
import {
  Area, AreaChart, CartesianGrid, ResponsiveContainer, Tooltip, XAxis, YAxis,
} from 'recharts'
import { invoiceStatus, type StatusDisplay, type StatusTone } from '@/lib/statusLabels'
import { invoiceRowAmount } from '@/lib/invoiceTerminal'
import { StatusBadge } from '@/components/StatusBadge'
import { TrendCard } from '@/components/analytics/TrendCard'
import { TrendCardSkeleton, ChartCardSkeleton } from '@/components/analytics/CardSkeleton'
import { PeriodTabs } from '@/components/analytics/PeriodTabs'
import { PERIOD_LABELS, type Period } from '@/components/analytics/period'
import { tooltipStyle, useChartTheme } from '@/lib/chartTheme'
import { revenueBucketLabel } from '@/lib/chartLabels'

// The job in one line, for an account that is new.
const WELCOME_LINE = "Hardcount prices your gateway's usage, keeps each customer's credit, and charges cards through your Stripe account."

// The total of a list, for a count that must equal it.
function useListTotal(key: string, read: () => Promise<{ total: number }>) {
  return useQuery({ queryKey: ['home-attention', key], queryFn: async () => (await read()).total })
}

export default function DashboardPage() {
  usePageTitle('Home')
  const [period, setPeriod] = useState<Period>('30d')
  const theme = useChartTheme()

  const { data: overview, isLoading: overviewLoading, error: errorObj, refetch, dataUpdatedAt } = useQuery({
    queryKey: ['dashboard-overview', period],
    queryFn: () => api.getAnalyticsOverview(period),
  })
  const { data: chartRes, isLoading: chartLoading, dataUpdatedAt: chartFetchedAt } = useQuery({
    queryKey: ['dashboard-chart', period],
    queryFn: () => api.getRevenueChart(period),
  })
  const { data: recentInvoices, isLoading: recentInvoicesLoading } = useQuery({
    queryKey: ['dashboard-recent-invoices'],
    queryFn: () => api.listInvoices('limit=5'),
  })

  // Each invoice's now, for the status and "X ago".
  const resolveNow = useNowResolver()

  // The setup list is open in the page while a step is left and the operator
  // has not hidden it. An account with no subscription yet is welcomed above
  // it; once hidden, the welcome card offers to show it again.
  const { newAccount, loaded: setupLoaded, show: setupOpen, setDismissed: setChecklistHidden } = useOnboardingSteps()
  const welcome = (
    <div className="min-w-0 flex-1">
      <p className="text-sm font-semibold text-foreground">Welcome to Hardcount</p>
      <p className="mt-1 text-sm text-muted-foreground">{WELCOME_LINE}</p>
    </div>
  )

  const chartData = useMemo(() => chartRes?.data ?? [], [chartRes])
  // The server returns only buckets with revenue; the chart plots every bucket
  // in the window, zero where nothing was paid, so a gap reads as a gap. The
  // window is anchored on the fetch time, the closest client-side match to the
  // server's time.Now().
  const chartSeries = useMemo(
    () => fillRevenueBuckets(chartData, chartRes?.period ?? period, chartFetchedAt),
    [chartData, chartRes?.period, period, chartFetchedAt],
  )

  // Needs attention: each count is the total of the list its line opens
  // (lib/homeAttention), so the line and the list never disagree.
  const { data: outOfCredit } = useListTotal('outOfCredit', () => api.listBalanceTotal(ATTENTION_LISTS.outOfCredit.query))
  const { data: lowOnCredit } = useListTotal('lowOnCredit', () => api.listBalanceTotal(ATTENTION_LISTS.lowOnCredit.query))
  const { data: disputedTopups } = useListTotal('disputedTopups', () => api.listInvoices(`${ATTENTION_LISTS.disputedTopups.query}&limit=1`))
  const { data: unrecordedReturns } = useListTotal('unrecordedReturns', () => api.listInvoices(`${ATTENTION_LISTS.unrecordedReturns.query}&limit=1`))
  const { data: paymentsToRefund } = useListTotal('paymentsToRefund', () => api.listInvoices(`${ATTENTION_LISTS.paymentsToRefund.query}&limit=1`))
  const { data: failedOpen } = useListTotal('failed', () => api.listInvoices(`${ATTENTION_LISTS.failed.query}&limit=1`))
  const { data: openTotal } = useListTotal('open', () => api.listInvoices(`${ATTENTION_LISTS.open.query}&limit=1`))
  const { data: noPlan } = useListTotal('noPlan', () => api.listCustomers(`${ATTENTION_LISTS.noPlan.query}&limit=1`))
  const { data: billingFailing } = useListTotal('billingFailing', () => api.listCustomers(`${ATTENTION_LISTS.billingFailing.query}&limit=1`))
  const alerts = useMemo(() => homeAttentionLines({
    outOfCredit,
    lowOnCredit,
    disputedTopups,
    unrecordedReturns,
    paymentsToRefund,
    failed: failedOpen,
    open: openTotal,
    noPlan,
    billingFailing,
    refunds: overview?.refunds_needing_attention,
    outstanding: overview?.outstanding_by_currency,
  }), [outOfCredit, lowOnCredit, disputedTopups, unrecordedReturns, paymentsToRefund, failedOpen, openTotal, noPlan, billingFailing, overview])

  return (
    <>
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h1 className="text-2xl font-semibold text-foreground">Home</h1>
          {dataUpdatedAt > 0 && (
            <p className="text-xs text-muted-foreground mt-1" aria-live="polite">
              {/* Query freshness is real time: when this browser last
                  refetched. */}
              Updated {timeAgo(new Date(dataUpdatedAt).toISOString(), wallClockNow())}
            </p>
          )}
        </div>
        <div className="flex items-center gap-2">
          <PeriodTabs value={period} onChange={setPeriod} />
        </div>
      </div>

      {setupOpen ? (
        <SetupChecklistCard className="mt-6" intro={newAccount === true ? welcome : undefined} />
      ) : newAccount === true && setupLoaded && (
        <Card className="mt-6" role="region" aria-label="Welcome">
          <CardContent className="flex flex-col gap-4 p-5 sm:flex-row sm:items-center">
            <div className="hidden h-9 w-9 shrink-0 items-center justify-center rounded-lg bg-primary/10 text-primary sm:flex">
              <ListChecks size={18} aria-hidden />
            </div>
            {welcome}
            <Button
              size="sm"
              className="shrink-0 self-start sm:self-center"
              onClick={() => setChecklistHidden(false)}
            >
              Show setup checklist
            </Button>
          </CardContent>
        </Card>
      )}

      {errorObj ? (
        <Card className="mt-6">
          <CardContent className="p-0">
            <LoadError what="the dashboard" error={errorObj} onRetry={() => refetch()} />
          </CardContent>
        </Card>
      ) : overviewLoading || !overview ? (
        <div className="grid grid-cols-2 lg:grid-cols-4 gap-4 mt-6">
          {[0, 1, 2, 3].map(i => <TrendCardSkeleton key={i} />)}
        </div>
      ) : (
        <>
          {/* Alerts row */}
          {alerts.length > 0 && (
            <div className="mt-6 space-y-2" role="region" aria-label="Attention required">
              {alerts.map((a, i) => (
                <AlertRow key={i} severity={a.severity} text={a.text} to={a.to} />
              ))}
            </div>
          )}
          <UnpricedUsageCard />

          {/* KPI row */}
          <div className="grid grid-cols-2 lg:grid-cols-4 gap-4 mt-6">
            <TrendCard
              label="Credit held"
              definition={CREDIT_HELD_DEFINITION}
              value={amountsCardValue(overview.credit_balance_by_currency, overview.currency)}
            />
            <TrendCard
              label="Credit sold"
              definition={CREDIT_SOLD_DEFINITION}
              value={amountsCardValue(overview.credit_sold_by_currency, overview.currency)}
            />
            <TrendCard
              label="Paid"
              definition={PAID_DEFINITION}
              value={formatCents(overview.revenue, overview.currency)}
              current={overview.revenue}
              previous={overview.revenue_prev}
              hint={currencyScopedHint(`${overview.paid_invoices} ${overview.paid_invoices === 1 ? 'invoice' : 'invoices'} paid`, overview.currency)}
            />
            <TrendCard
              label="Usage billed"
              definition={USAGE_BILLED_DEFINITION}
              value={amountsCardValue(overview.usage_billed_by_currency, overview.currency)}
            />
          </div>

          {/* What customers paid, per day or month */}
          {chartLoading ? (
            <div className="mt-6"><ChartCardSkeleton height={220} /></div>
          ) : (
            <Card className="mt-6">
              <CardContent className="p-5">
                <div className="flex items-center justify-between mb-4">
                  <div>
                    <p className="text-sm font-medium text-foreground">Paid</p>
                    <p className="text-xs text-muted-foreground mt-0.5">Last {PERIOD_LABELS[period].toLowerCase()}</p>
                  </div>
                </div>
                {chartData.length > 0 ? (
                  <div role="img" aria-label={`Paid over the last ${PERIOD_LABELS[period].toLowerCase()}`}>
                  <ResponsiveContainer width="100%" height={220}>
                    <AreaChart data={chartSeries} margin={{ top: 5, right: 5, left: 5, bottom: 5 }}>
                      <defs>
                        <linearGradient id="dashRev" x1="0" y1="0" x2="0" y2="1">
                          <stop offset="0%" stopColor={theme.primary} stopOpacity={0.18} />
                          <stop offset="100%" stopColor={theme.primary} stopOpacity={0} />
                        </linearGradient>
                      </defs>
                      <CartesianGrid strokeDasharray="3 3" vertical={false} stroke={theme.grid} />
                      <XAxis
                        dataKey="date"
                        tickFormatter={revenueBucketLabel}
                        tick={{ fontSize: 11, fill: theme.tick }}
                        axisLine={false}
                        tickLine={false}
                      />
                      <YAxis
                        tickFormatter={(c: number) => formatCompactCents(c, overview.currency)}
                        tick={{ fontSize: 11, fill: theme.tick }}
                        axisLine={false}
                        tickLine={false}
                        width={55}
                      />
                      <Tooltip
                        formatter={(value) => [formatCents(Number(value), overview.currency), 'Paid']}
                        labelFormatter={(label) => revenueBucketLabel(String(label))}
                        contentStyle={tooltipStyle(theme)}
                        itemStyle={{ color: theme.tooltipText }}
                        cursor={{ fill: theme.grid }}
                      />
                      <Area
                        type="monotone"
                        dataKey="revenue_cents"
                        stroke={theme.primary}
                        strokeWidth={2}
                        fill="url(#dashRev)"
                        dot={false}
                        activeDot={{ r: 4, fill: theme.tooltipBg, stroke: theme.primary, strokeWidth: 2 }}
                      />
                    </AreaChart>
                  </ResponsiveContainer>
                  </div>
                ) : (
                  <div className="h-[220px] flex items-center justify-center text-sm text-muted-foreground">
                    {/* The chart sums the workspace currency only, like the
                        Paid card, so the empty text names it. */}
                    No paid {overview.currency?.toUpperCase()} invoices in this period.
                  </div>
                )}
              </CardContent>
            </Card>
          )}

          {/* Recent activity */}
          <Card className="mt-6">
            <CardContent className="p-0">
              <div className="flex items-center justify-between px-5 py-3 border-b border-border">
                <p className="text-sm font-medium text-foreground">Recent Invoices</p>
                <Link to="/invoices" className="text-xs text-muted-foreground hover:text-foreground transition-colors">
                  View all →
                </Link>
              </div>
              {recentInvoicesLoading ? (
                <FeedSkeleton rows={5} />
              ) : recentInvoices?.data && recentInvoices.data.length > 0 ? (
                <div className="divide-y divide-border">
                  {recentInvoices.data.slice(0, 5).map((inv: Invoice) => {
                    const now = resolveNow(inv)
                    return (
                    <Link
                      key={inv.id}
                      to={`/invoices/${inv.id}`}
                      className="flex items-center justify-between gap-3 px-5 py-3 hover:bg-muted/50 transition-colors"
                    >
                      {/* Wraps on a phone, so the badges don't run under
                          the amount. */}
                      <div className="flex flex-wrap items-center gap-x-3 gap-y-1 min-w-0">
                        <StatusDot status={invoiceStatus(inv, now)} />
                        <span className="text-sm font-mono text-foreground">{invoiceLabel(inv)}</span>
                        <StatusBadge
                          status={invoiceStatus(inv, now)}
                          className="text-[10px]"
                        />
                      </div>
                      <div className="flex items-center gap-4 shrink-0">
                        <span className="text-sm tabular-nums text-foreground">
                          {invoiceRowAmount(inv)}
                        </span>
                        <span className="text-xs text-muted-foreground w-16 text-right">
                          {now !== undefined && timeAgo(inv.created_at, now)}
                        </span>
                      </div>
                    </Link>
                    )
                  })}
                </div>
              ) : (
                <div className="px-5 py-8 text-center text-sm text-muted-foreground">
                  No invoices yet. They appear here when a customer's plan bills or you create one.
                </div>
              )}
            </CardContent>
          </Card>

        </>
      )}
    </>
  )
}

type AlertSeverity = AttentionSeverity

function AlertRow({ severity, text, to }: { severity: AlertSeverity; text: string; to?: string }) {
  const bg =
    severity === 'danger' ? 'bg-destructive/5 border-destructive/20'
    : severity === 'warning' ? 'bg-amber-500/5 border-amber-500/20'
    : 'bg-muted/40 border-border'
  const iconColor =
    severity === 'danger' ? 'text-destructive'
    : severity === 'warning' ? 'text-amber-600 dark:text-amber-400'
    : 'text-muted-foreground'
  const Icon = severity === 'info' ? Info : AlertTriangle
  const content = (
    <div className={cn('flex items-center gap-2 px-4 py-2 rounded-md border text-sm', bg)}>
      <Icon size={14} className={iconColor} aria-hidden />
      <span className="text-foreground flex-1">{text}</span>
      {to && <span className="text-xs text-muted-foreground">Open →</span>}
    </div>
  )
  return to ? <Link to={to}>{content}</Link> : content
}

// The dot takes the badge's tone, so the two never disagree: it read a raw
// payment_status, and a voided invoice kept an amber "pending" dot beside its
// Void badge.
const DOT_TONE: Record<StatusTone, string> = {
  neutral: 'bg-muted-foreground/50',
  info: 'bg-blue-500',
  success: 'bg-emerald-500',
  warning: 'bg-amber-500',
  danger: 'bg-destructive',
}

function StatusDot({ status }: { status: StatusDisplay }) {
  return <span className={cn('w-2 h-2 rounded-full shrink-0', DOT_TONE[status.tone])} aria-hidden="true" />
}


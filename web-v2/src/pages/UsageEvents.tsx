import { useState, useMemo, useCallback, useEffect } from 'react'
import { usePageTitle } from '@/hooks/usePageTitle'
import { useQuery } from '@tanstack/react-query'
import { api, formatDateTime } from '@/lib/api'
import { CustomerCombobox } from '@/components/CustomerCombobox'
import { useTenantTimezone, useTenantToday } from '@/hooks/useTenantTimezone'
import { RANGES, RANGE_KEYS, DEFAULT_RANGE, EXPORT_MAX_DAYS, parseDimensionFilter, parseRange, rangeCaption, windowQueryBounds, usageEmptyKind, usageExportWindow, needsAnyEventCheck } from '@/lib/usageRange'
import type { Customer, Meter, UsageEvent, UsageEventsAggregate, UsageMeterTotal } from '@/lib/api'
import { downloadServerCSV } from '@/lib/csv'
import { formatQuantity, quantityWithUnit } from '@/lib/usageQuantity'
import { usageNoneYet } from '@/lib/homeNotices'
import { startOfDayInTZ, endOfDayInTZ } from '@/lib/dates'
import { wallClockNow } from '@/lib/effectiveNow'
import { showApiError } from '@/lib/formErrors'
import { LoadError } from '@/components/LoadError'
import { toast } from 'sonner'
import { cn } from '@/lib/utils'
import { fillDays, sparklinePoints } from '@/lib/usageSummary'
import { KpiStrip } from '@/components/page/KpiStrip'
import { Section } from '@/components/page/Section'
import { Link } from 'react-router-dom'

import { Button } from '@/components/ui/button'
import { DatePicker } from '@/components/ui/date-picker'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from '@/components/ui/table'
import {
  Pagination,
  PaginationContent,
  PaginationItem,
  PaginationLink,
  PaginationNext,
  PaginationPrevious,
} from '@/components/ui/pagination'

import { Download, Activity } from 'lucide-react'
import { EmptyState } from '@/components/EmptyState'
import { TableSkeleton } from '@/components/ui/TableSkeleton'
import { useUrlState } from '@/hooks/useUrlState'
const PAGE_SIZE = 25

export default function UsageEventsPage() {
  usePageTitle('Usage events')
  const [urlState, setUrlState] = useUrlState({
    customer: '',
    meter: '',
    range: DEFAULT_RANGE as string,
    from: '',
    to: '',
    dim: '',
    page: '1',
  })
  const { customer: filterCustomer, meter: filterMeter, from: filterFrom, to: filterTo, dim: filterDim } = urlState
  const range = parseRange(urlState.range)
  // Keep the same function between renders. Otherwise the 400ms wait of the
  // label box would start again each time that data comes in.
  const commitDim = useCallback((v: string) => setUrlState({ dim: v, page: '1' }), [setUrlState])

  // The dates are days in the account's zone. So operators in different zones
  // get the same events for "from May 5" (ADR-010). tz is among the
  // dependencies of useMemo below, so a new zone in Settings changes the times.
  //
  // Do not call it window, which is the browser's own.
  const tz = useTenantTimezone()
  // Without an end date, the small charts and the file end today, in the
  // account's zone. "Last N days" moves on with it.
  const today = useTenantToday()
  const bounds = useMemo(
    () => windowQueryBounds(range, { from: filterFrom, to: filterTo }, tz),
    // eslint-disable-next-line react-hooks/exhaustive-deps -- today moves a "Last N days" window to the new day
    [range, filterFrom, filterTo, tz, today],
  )
  const activeWindow = bounds.window
  const { from: fromInstant, to: toInstant } = bounds
  const page = Math.max(1, parseInt(urlState.page) || 1)
  const [events, setEvents] = useState<UsageEvent[]>([])
  const [total, setTotal] = useState(0)
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState<unknown>(null)
  const [exporting, setExporting] = useState(false)

  // Load only the customers that these events name. A list of all customers
  // comes in pages, and those on later pages would show as unknown.
  const customerIdsForEvents = useMemo(() => {
    const set = new Set<string>()
    events.forEach(ev => { if (ev.customer_id) set.add(ev.customer_id) })
    return Array.from(set)
  }, [events])
  // The key starts with 'customers', so a change to a customer loads the names
  // again.
  const { data: customersData } = useQuery({
    queryKey: ['customers', 'by-ids', customerIdsForEvents],
    queryFn: () => api.listCustomers(customerIdsForEvents.length > 0 ? `ids=${customerIdsForEvents.join(',')}&limit=${customerIdsForEvents.length}` : ''),
    enabled: customerIdsForEvents.length > 0,
  })


  const { data: metersData } = useQuery({
    queryKey: ['meters-ref'],
    queryFn: () => api.listMeters(),
  })

  const customers = customersData?.data ?? []
  const meters = metersData?.data ?? []

  const customerMap = useMemo(() => {
    const cMap: Record<string, Customer> = {}
    customers.forEach(c => { cMap[c.id] = c })
    return cMap
  }, [customers])

  const meterMap = useMemo(() => {
    const mMap: Record<string, Meter> = {}
    meters.forEach(m => { mMap[m.id] = m })
    return mMap
  }, [meters])

  // One filter for the list and the totals, so that the cards always count the
  // events of the table.
  const filterQs = useMemo(() => {
    const parts: string[] = []
    if (filterCustomer) parts.push(`customer_id=${filterCustomer}`)
    if (filterMeter) parts.push(`meter_id=${filterMeter}`)
    if (fromInstant) parts.push(`from=${fromInstant}`)
    if (toInstant) parts.push(`to=${toInstant}`)
    if (filterDim) parts.push(`dimensions=${encodeURIComponent(filterDim)}`)
    return parts.join('&')
  }, [filterCustomer, filterMeter, fromInstant, toInstant, filterDim])

  // One page from the server
  const loadEvents = useCallback(() => {
    setLoading(true)
    setError(null)
    const parts: string[] = [
      `limit=${PAGE_SIZE}`,
      `offset=${(page - 1) * PAGE_SIZE}`,
    ]
    if (filterQs) parts.push(filterQs)
    const params = parts.join('&')
    api.listUsageEvents(params)
      .then(res => { setEvents(res.data || []); setTotal(res.total || 0); setLoading(false) })
      .catch(err => { setError(err ?? new Error('Failed to load usage events')); setEvents([]); setTotal(0); setLoading(false) })
  }, [page, filterQs])

  useEffect(() => { loadEvents() }, [loadEvents])

  // The totals for the cards and "Usage by Meter". They have the filter of the
  // table but no page, so going to the next page does not change them.
  // Quantities are text, which keeps every digit. tz gives the small charts the
  // days of the account's zone.
  const { data: aggregate } = useQuery<UsageEventsAggregate>({
    queryKey: ['usage-events-aggregate', filterQs, tz],
    queryFn: () => api.aggregateUsageEvents([filterQs, `tz=${encodeURIComponent(tz)}`].filter(Boolean).join('&')),
  })

  // If the page is empty, ask whether there ever was an event. It decides
  // between "No usage events yet" and "No events match these filters". Ask only
  // when the list is empty and has no filter but the time, so an account with
  // many events never needs this request.
  const filtersForEmpty = { customer: filterCustomer, meter: filterMeter, dim: filterDim }
  const checkAnyEver = !loading && !error && total === 0 && needsAnyEventCheck(range, filtersForEmpty)
  const { data: anyEver = null, isPending: anyEverPending } = useQuery({
    queryKey: ['usage-events-any-ever'],
    queryFn: async () => ((await api.listUsageEvents('limit=1')).data ?? []).length > 0,
    enabled: checkAnyEver,
    retry: false,
  })
  const emptyKind = usageEmptyKind(range, filtersForEmpty, anyEver)
  const noneYet = usageNoneYet(metersData ? meters.length : null)

  // The quantity is text, to keep every digit. Use a number only to show it.
  // The server works out all money.
  const eventQuantity = (e: UsageEvent): number => {
    const n = Number(e.quantity)
    return Number.isNaN(n) ? 0 : n
  }

  // Show the column and the filter for labels only if an event on this page has
  // some, or the filter is set. Who does not use labels never sees them.
  const hasDimensions = useMemo(
    () => events.some(e => e.dimensions && Object.keys(e.dimensions).length > 0) || !!filterDim,
    [events, filterDim],
  )

  // A row for each meter, in its own unit. Sort by name, because different
  // units cannot be compared.
  const meterRows = useMemo(() => {
    const rows = aggregate?.by_meter ?? []
    return rows
      .map(r => ({ ...r, meter: meterMap[r.meter_id] as Meter | undefined }))
      .sort((a, b) => (a.meter?.name ?? a.meter_id).localeCompare(b.meter?.name ?? b.meter_id))
  }, [aggregate, meterMap])

  const totalPages = Math.ceil(total / PAGE_SIZE)

  // The server writes the file (GET /v1/exports/usage-events.csv) with the
  // page's filters. It has every event, with IDs and exact times. A file covers
  // at most 365 days. For a longer time it has the last 365, and a message says
  // so.
  const handleExport = async () => {
    setExporting(true)
    try {
      const win = usageExportWindow(activeWindow, today)
      const parts = [`from=${encodeURIComponent(startOfDayInTZ(win.from, tz))}`, `to=${encodeURIComponent(endOfDayInTZ(win.to, tz))}`]
      if (filterCustomer) parts.push(`customer_id=${encodeURIComponent(filterCustomer)}`)
      if (filterMeter) parts.push(`meter_id=${encodeURIComponent(filterMeter)}`)
      if (filterDim) parts.push(`dimensions=${encodeURIComponent(filterDim)}`)
      await downloadServerCSV(`/v1/exports/usage-events.csv?${parts.join('&')}`, 'usage-events.csv')
      if (win.clamped) {
        toast.info(`Exported ${win.from} to ${win.to}`, {
          description: `One export covers up to ${EXPORT_MAX_DAYS} days. Pick a custom range to export earlier events.`,
        })
      }
    } catch (err) {
      showApiError(err, 'Export failed')
    } finally {
      setExporting(false)
    }
  }

  // The numbers count all events that match, and not only this page. Never add
  // up different meters, because tokens and calls and GB are not the same
  // thing.
  const totalEvents = aggregate?.total_events ?? total
  const activeMeters = aggregate?.active_meters ?? 0
  const activeCustomers = aggregate?.active_customers ?? 0

  const scopeCaption = rangeCaption(range, activeWindow)

  return (
    <>
      {/* Header */}
      <div className="flex flex-wrap justify-between items-center gap-3">
        <div className="min-w-0 flex-1 basis-72">
          <h1 className="text-2xl font-semibold text-foreground">Usage</h1>
          <p className="text-sm text-muted-foreground mt-1">What each customer used, as your app reported it. Hardcount adds it up and prices it on their invoices.</p>
        </div>
        {total > 0 && (
          <Button variant="outline" size="sm" onClick={handleExport} disabled={exporting}>
            <Download size={16} className="mr-2" />
            {exporting ? 'Exporting…' : 'Export CSV'}
          </Button>
        )}
      </div>

      {/* Filter bar */}
      {/* Wraps, because 'custom' adds two dates, and all of it is too wide for
          many screens. */}
      {/* items-start keeps the other filters in place when the hint appears
          under the labels. */}
      <div className="flex flex-wrap items-start gap-3 mt-6">
        <div className="w-52">
          <CustomerCombobox
            value={filterCustomer}
            onChange={(v) => setUrlState({ customer: v, page: '1' })}
            placeholder="All customers"
            clearable
          />
        </div>
        <select
          value={filterMeter}
          title={meters.find(m => m.id === filterMeter)?.name}
          onChange={(e) => setUrlState({ meter: e.target.value, page: '1' })}
          className="flex h-9 w-52 rounded-md border border-input bg-transparent px-3 py-1 text-sm shadow-xs transition-colors focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring"
        >
          <option value="">All meters</option>
          {meters.map(m => (
            <option key={m.id} value={m.id}>{m.name}</option>
          ))}
        </select>
        <select
          value={range}
          onChange={(e) => setUrlState({ range: e.target.value, page: '1' })}
          className="flex h-9 w-40 rounded-md border border-input bg-transparent px-3 py-1 text-sm shadow-xs transition-colors focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring"
        >
          {RANGE_KEYS.map(k => (
            <option key={k} value={k}>{RANGES[k].label}</option>
          ))}
        </select>
        {/* Show the dates only for 'custom'. Beside another choice, it would
            not be clear which of the two counts. */}
        {range === 'custom' && (
          <>
            <DatePicker
              value={filterFrom}
              onChange={v => setUrlState({ from: v, page: '1' })}
              placeholder="From date"
              className="w-44"
              timeZone={tz}
              now={wallClockNow()}
            />
            <DatePicker
              value={filterTo}
              onChange={v => setUrlState({ to: v, page: '1' })}
              placeholder="To date"
              className="w-44"
              timeZone={tz}
              now={wallClockNow()}
              min={filterFrom || undefined}
            />
          </>
        )}
        <DimensionFilter value={filterDim} onCommit={commitDim} />
      </div>

      {error ? (
        <Card className="mt-6">
          <CardContent className="p-0">
            <LoadError what="usage events" error={error} onRetry={loadEvents} />
          </CardContent>
        </Card>
      ) : loading || (checkAnyEver && anyEverPending) ? (
        <Card className="mt-6">
          <CardContent className="p-0">
            <TableSkeleton columns={4} />
          </CardContent>
        </Card>
      ) : events.length === 0 && total > 0 ? (
        // The address names a page after the last one, for example from an old
        // bookmark.
        <Card className="mt-6">
          <CardContent className="px-6 py-8 text-center">
            <p className="text-sm text-muted-foreground mb-3">This page is out of range for the current filters</p>
            <Button variant="outline" size="sm" onClick={() => setUrlState({ page: '1' })}>
              Back to first page
            </Button>
          </CardContent>
        </Card>
      ) : events.length === 0 ? (
        <Card className="mt-6">
          <CardContent className="p-0">
            {emptyKind === 'none-yet' ? (
              <EmptyState
                icon={Activity}
                title="No usage events yet"
                description={noneYet.description}
                action={noneYet.setUpMeter ? { label: 'Set up a meter', to: '/pricing?tab=meters' } : undefined}
              />
            ) : (
              <EmptyState
                icon={Activity}
                title="No events match these filters"
                description="Try a longer date range or clear the filters."
                action={{
                  label: 'Clear filters',
                  variant: 'outline',
                  onClick: () => setUrlState({ customer: '', meter: '', dim: '', from: '', to: '', range: 'all', page: '1' }),
                }}
              />
            )}
          </CardContent>
        </Card>
      ) : (
        <>
          {/* Say which time the cards are for. At first it is the last 30 days,
              and someone could miss older events. */}
          <p className="text-xs text-muted-foreground mt-6">{scopeCaption}</p>

          <KpiStrip
            className="mt-2"
            items={[
              { label: 'Events', value: totalEvents.toLocaleString() },
              { label: 'Meters with usage', value: activeMeters.toLocaleString() },
              { label: 'Customers with usage', value: activeCustomers.toLocaleString() },
            ]}
          />

          {meterRows.length > 0 && (
            <Section
              className="mt-6"
              title="Usage by meter"
              description="Each meter's total in its own unit."
              flush
            >
              <ul className="divide-y divide-border">
                {meterRows.map(r => (
                  <MeterSummaryRow key={r.meter_id} row={r} meter={r.meter} from={activeWindow.from} to={activeWindow.to} today={today} />
                ))}
              </ul>
            </Section>
          )}

          {/* Events table */}
          <Card className="mt-6">
            <CardHeader className="pb-3">
              <CardTitle className="text-sm">Event log</CardTitle>
            </CardHeader>
            <CardContent className="p-0">
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead className="text-xs font-medium">Timestamp</TableHead>
                    <TableHead className="text-xs font-medium">Customer</TableHead>
                    <TableHead className="text-xs font-medium">Meter</TableHead>
                    {hasDimensions && <TableHead className="text-xs font-medium">Dimensions</TableHead>}
                    <TableHead className="text-xs font-medium text-right">Value</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {events.map(ev => {
                    const v = eventQuantity(ev)
                    // Shown from the text, so that every digit stays. Only
                    // separators are added.
                    const display = formatQuantity(ev.quantity)
                    const dims = ev.dimensions && Object.keys(ev.dimensions).length > 0 ? ev.dimensions : null
                    return (
                      <TableRow key={ev.id}>
                        <TableCell className="text-sm text-foreground">
                          <span className="inline-flex items-center gap-2">
                            {formatDateTime(ev.timestamp)}
                          </span>
                        </TableCell>
                        <TableCell className="text-sm text-muted-foreground">
                          {customerMap[ev.customer_id]?.display_name || ev.customer_id.slice(0, 8) + '...'}
                        </TableCell>
                        <TableCell className="text-sm text-muted-foreground">
                          {meterMap[ev.meter_id]?.name || ev.meter_id.slice(0, 8) + '...'}
                        </TableCell>
                        {hasDimensions && (
                          <TableCell>
                            {dims ? (
                              <div className="flex flex-wrap gap-1">
                                {Object.entries(dims).map(([k, val]) => (
                                  <span key={k} className="inline-flex items-center text-xs font-mono bg-muted px-1.5 py-0.5 rounded">
                                    {k}=<span className="text-foreground">{String(val)}</span>
                                  </span>
                                ))}
                              </div>
                            ) : (
                              <span className="text-xs text-muted-foreground">—</span>
                            )}
                          </TableCell>
                        )}
                        <TableCell className={cn('text-sm font-medium text-right tabular-nums', v < 0 ? 'text-destructive' : 'text-foreground')}>
                          {v < 0 ? '' : '+'}{display}
                        </TableCell>
                      </TableRow>
                    )
                  })}
                </TableBody>
              </Table>

              {/* Pagination */}
              {totalPages > 1 && (
                <div className="border-t border-border px-4 py-3 flex items-center justify-between">
                  <p className="text-xs text-muted-foreground lg:shrink-0 lg:whitespace-nowrap">
                    Showing {(page - 1) * PAGE_SIZE + 1}
                    {'\u2013'}
                    {Math.min(page * PAGE_SIZE, total)} of {total}
                  </p>
                  <Pagination>
                    <PaginationContent>
                      <PaginationItem>
                        <PaginationPrevious
                          onClick={() => setUrlState({ page: String(Math.max(1, page - 1)) })}
                          className={cn(page <= 1 && 'pointer-events-none opacity-50')}
                        />
                      </PaginationItem>
                      {Array.from({ length: Math.min(totalPages, 5) }, (_, i) => {
                        let pageNum: number
                        if (totalPages <= 5) {
                          pageNum = i + 1
                        } else if (page <= 3) {
                          pageNum = i + 1
                        } else if (page >= totalPages - 2) {
                          pageNum = totalPages - 4 + i
                        } else {
                          pageNum = page - 2 + i
                        }
                        return (
                          <PaginationItem key={pageNum}>
                            <PaginationLink
                              onClick={() => setUrlState({ page: String(pageNum) })}
                              isActive={page === pageNum}
                            >
                              {pageNum}
                            </PaginationLink>
                          </PaginationItem>
                        )
                      })}
                      <PaginationItem>
                        <PaginationNext
                          onClick={() => setUrlState({ page: String(Math.min(totalPages, page + 1)) })}
                          className={cn(page >= totalPages && 'pointer-events-none opacity-50')}
                        />
                      </PaginationItem>
                    </PaginationContent>
                  </Pagination>
                </div>
              )}
            </CardContent>
          </Card>
        </>
      )}
    </>
  )
}

// MeterSummaryRow is one meter: its name, its total in its own unit, and a
// small chart by day.
function MeterSummaryRow({ row, meter, from, to, today }: { row: UsageMeterTotal; meter?: Meter; from?: string; to?: string; today: string }) {
  const name = meter?.name ?? row.meter_id
  const unit = meter?.unit ?? ''
  const values = fillDays(row.daily ?? [], from || undefined, to || undefined, today)
  const W = 160
  const H = 32
  // A single day makes no line.
  const points = values.length > 1 ? sparklinePoints(values, W, H) : ''
  return (
    <li className="flex flex-col gap-3 px-5 py-4 sm:flex-row sm:items-center">
      <div className="min-w-0 sm:w-56 sm:shrink-0">
        {/* The full name wraps, because it is shown nowhere else. */}
        <div>
          {meter ? (
            <Link to={`/meters/${meter.id}`} className="min-w-0 break-words text-sm font-medium text-foreground hover:underline">{name}</Link>
          ) : (
            <span className="min-w-0 break-words text-sm font-medium text-foreground">{name}</span>
          )}
        </div>
        <p className="mt-0.5 text-xs text-muted-foreground">
          {row.events.toLocaleString()} {row.events === 1 ? 'event' : 'events'} · {row.customers.toLocaleString()} {row.customers === 1 ? 'customer' : 'customers'}
        </p>
      </div>
      <div className="min-w-0 flex-1">
        <p className="text-lg font-semibold tabular-nums text-foreground">{quantityWithUnit(row.total, unit)}</p>
      </div>
      {points && (
        <svg
          width={W}
          height={H}
          viewBox={`-1 -2 ${W + 2} ${H + 4}`}
          className="shrink-0 text-primary"
          role="img"
          aria-label={`${name}: daily usage, ${values.length} days`}
        >
          <polyline points={points} fill="none" stroke="currentColor" strokeWidth={1.5} strokeLinejoin="round" strokeLinecap="round" />
        </svg>
      )}
    </li>
  )
}

// DimensionFilter takes labels like key=value. It sends them only after a pause
// in the typing, and only if they are complete. For half a label, such as
// "model", it shows a hint. The server would answer with an error.
function DimensionFilter({ value, onCommit }: { value: string; onCommit: (v: string) => void }) {
  const [draft, setDraft] = useState(value)
  const [error, setError] = useState('')
  // The filter was changed elsewhere, by Clear filters or the Back button. Take
  // the new value.
  const [seen, setSeen] = useState(value)
  if (seen !== value) {
    setSeen(value)
    setDraft(value)
    setError('')
  }
  useEffect(() => {
    if (draft === value) return
    const t = setTimeout(() => {
      const parsed = parseDimensionFilter(draft)
      if (parsed.ok) {
        setError('')
        if (parsed.value !== value) onCommit(parsed.value)
      } else {
        setError(parsed.error)
      }
    }, 400)
    return () => clearTimeout(t)
  }, [draft, value, onCommit])
  return (
    <div className="w-64">
      <label htmlFor="usage-dimension-filter" className="sr-only">Dimension filter</label>
      <input
        id="usage-dimension-filter"
        type="text"
        value={draft}
        onChange={e => setDraft(e.target.value)}
        placeholder="Dimension, e.g. model=gpt-4o"
        aria-invalid={!!error}
        aria-describedby={error ? 'usage-dimension-error' : undefined}
        className={cn(
          'flex h-9 w-full rounded-md border border-input bg-transparent px-3 py-1 text-sm font-mono shadow-xs transition-colors focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring placeholder:text-muted-foreground placeholder:font-sans',
          error && 'border-danger focus-visible:ring-danger',
        )}
      />
      {error && <p id="usage-dimension-error" className="mt-1 text-xs text-danger-foreground">{error}</p>}
    </div>
  )
}

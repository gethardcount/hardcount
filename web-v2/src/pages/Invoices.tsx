import { useMemo } from 'react'
import { usePageTitle } from '@/hooks/usePageTitle'
import { Link, useNavigate } from 'react-router-dom'
import { useQuery } from '@tanstack/react-query'
import { api, downloadPDF, formatCents } from '@/lib/api'
import { startOfDayInTZ, endOfDayInTZ } from '@/lib/dates'
import { useTenantTimezone } from '@/hooks/useTenantTimezone'
import type { Customer, Invoice } from '@/lib/api'
import { invoiceLabel } from '@/lib/invoiceDocument'
import { showApiError } from '@/lib/formErrors'
import { downloadServerCSV } from '@/lib/csv'
import { useSortable, type SortDir } from '@/hooks/useSortable'
import { useUrlState } from '@/hooks/useUrlState'
import { useDebouncedValue } from '@/hooks/useDebouncedValue'
import { cn } from '@/lib/utils'
import { paymentStatusLabel } from '@/lib/status'
import { humanizeStatus, invoicePaymentChip, invoiceStatus } from '@/lib/statusLabels'
import { invoiceAmountCents } from '@/lib/invoiceTerminal'
import { StatusBadge } from '@/components/StatusBadge'
import { attentionFilterLabel, attentionReasonLabel } from '@/lib/attentionLabels'
import { InitialsAvatar } from '@/components/InitialsAvatar'
import { DueBadge } from '@/components/DueBadge'
import { wallClockNow } from '@/lib/effectiveNow'
import { useNowResolver } from '@/hooks/useNow'

import { Button } from '@/components/ui/button'
import { LoadError } from '@/components/LoadError'
import { Input } from '@/components/ui/input'
import { DatePicker } from '@/components/ui/date-picker'
import { Badge } from '@/components/ui/badge'
import { Card, CardContent } from '@/components/ui/card'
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
import { TableSkeleton } from '@/components/ui/TableSkeleton'

import { Search, Download, ArrowUpDown, ArrowUp, ArrowDown, Receipt } from 'lucide-react'
import { EmptyState } from '@/components/EmptyState'
import { CustomerCombobox } from '@/components/CustomerCombobox'
import { useIsPhone } from '@/hooks/useIsPhone'

const PAGE_SIZE = 25

function SortableHead({
  label, sortKey: key, activeSortKey, sortDir, onSort, className,
}: {
  label: string; sortKey: string; activeSortKey: string; sortDir: 'asc' | 'desc'; onSort: (key: string) => void; className?: string
}) {
  const active = key === activeSortKey
  return (
    <TableHead className={className}>
      <button
        onClick={() => onSort(key)}
        className="flex items-center gap-1.5 text-xs font-medium hover:text-foreground transition-colors"
      >
        {label}
        {active ? (
          sortDir === 'asc' ? <ArrowUp size={14} /> : <ArrowDown size={14} />
        ) : (
          <ArrowUpDown size={14} className="opacity-40" />
        )}
      </button>
    </TableHead>
  )
}

// The tabs have the names of the badges (lib/statusLabels).
const STATUS_TABS = [
  { value: '', label: 'All', overdue: false },
  { value: 'draft', label: 'Draft', overdue: false },
  { value: 'finalized', label: 'Open', overdue: false },
  { value: '', label: 'Past due', overdue: true },
  { value: 'paid', label: 'Paid', overdue: false },
  { value: 'voided', label: 'Void', overdue: false },
]

function statusTabLabel(status: string): string {
  return STATUS_TABS.find(t => t.value === status && !t.overdue)?.label ?? humanizeStatus(status)
}

export default function InvoicesPage() {
  usePageTitle('Invoices')
  const [urlState, setUrlState] = useUrlState({
    search: '',
    status: '',
    payment_status: '',
    customer: '',
    overdue: '',
    // Home links to the list with one kind of attention.
    attention: '',
    dateFrom: '',
    dateTo: '',
    page: '1',
    sort: 'created_at',
    dir: 'desc',
  })
  const {
    // eslint-disable-next-line no-restricted-syntax -- the URL's filter value, not an invoice's field
    search, status: statusFilter, payment_status: paymentStatusFilter,
    customer: customerFilter, overdue: overdueFilter, attention: attentionFilter, dateFrom, dateTo, sort: sortKey,
  } = urlState
  const sortDir = urlState.dir as SortDir
  const page = Math.max(1, parseInt(urlState.page) || 1)
  const navigate = useNavigate()
  const phone = useIsPhone()

  // Send one request for each pause in the typing. The box itself changes at
  // once.
  const debouncedSearch = useDebouncedValue(search.trim(), 300)
  // The dates are days in the account's zone. Listing it here works them out
  // again when Settings changes it.
  const tz = useTenantTimezone()

  const queryParams = useMemo(() => {
    const params = new URLSearchParams()
    params.set('limit', String(PAGE_SIZE))
    params.set('offset', String((page - 1) * PAGE_SIZE))
    if (statusFilter) params.set('status', statusFilter)
    if (paymentStatusFilter) params.set('payment_status', paymentStatusFilter)
    if (customerFilter) params.set('customer_id', customerFilter)
    if (overdueFilter) params.set('overdue', 'true')
    if (attentionFilterLabel(attentionFilter)) params.set('attention', attentionFilter)
    // The server searches and filters, because here we have only one page. The
    // dates become times in UTC. Both days count (ADR-010).
    if (debouncedSearch) params.set('search', debouncedSearch)
    if (dateFrom) params.set('from', startOfDayInTZ(dateFrom, tz))
    if (dateTo) params.set('to', endOfDayInTZ(dateTo, tz))
    // The server sorts, and invoices that are equal are sorted by ID. It knows
    // a fixed list of columns and uses the default for any other.
    if (sortKey) params.set('sort', sortKey)
    if (sortDir) params.set('dir', sortDir)
    return params.toString()
  }, [page, statusFilter, paymentStatusFilter, customerFilter, overdueFilter, attentionFilter, debouncedSearch, dateFrom, dateTo, tz, sortKey, sortDir])

  const { data: invoicesData, isLoading: loading, error: loadErrorObj, refetch } = useQuery({
    queryKey: ['invoices', queryParams],
    queryFn: () => api.listInvoices(queryParams),
    placeholderData: (prev) => prev,
  })

  // The name for the ?customer= filter. The customer's page links here with it.
  const { data: filterCustomer } = useQuery({
    queryKey: ['customer', customerFilter],
    queryFn: () => api.getCustomer(customerFilter),
    enabled: !!customerFilter,
  })

  // Load only the customers that these invoices name. A list of all customers
  // comes in pages, and those on later pages would show as unknown.
  const customerIds = useMemo(() => {
    const set = new Set<string>()
    ;(invoicesData?.data ?? []).forEach(inv => { if (inv.customer_id) set.add(inv.customer_id) })
    return Array.from(set)
  }, [invoicesData])
  // The key starts with 'customers', so a change to a customer loads the names
  // again.
  const { data: customersData } = useQuery({
    queryKey: ['customers', 'by-ids', customerIds],
    queryFn: () => api.listCustomers(customerIds.length > 0 ? `ids=${customerIds.join(',')}&limit=${customerIds.length}` : ''),
    enabled: customerIds.length > 0,
  })

  // The current time for each row, for Due in N days.
  const resolveNow = useNowResolver()

  const invoices = invoicesData?.data ?? []
  const total = invoicesData?.total ?? 0

  const customerMap = useMemo(() => {
    const cMap: Record<string, Customer> = {}
    ;(customersData?.data ?? []).forEach(c => { cMap[c.id] = c })
    return cMap
  }, [customersData])
  // While the names load, show "…". Say "Unknown" only if the names came
  // without this one.
  const unknownCustomer = customersData ? 'Unknown customer' : '…'

  // The server searches, filters and sorts the whole list. useSortable only
  // keeps the column and the direction. Do not use its sorted rows. They would
  // put just this page in order.
  const { onSort } = useSortable(
    invoices,
    sortKey,
    sortDir,
    (key, dir) => setUrlState({ sort: key, dir }),
  )
  const sorted = invoices

  const totalPages = Math.ceil(total / PAGE_SIZE)

  // The file has every invoice. The server does not use the filters here, so
  // the button says "all".
  const handleExport = async () => {
    try {
      await downloadServerCSV('/v1/exports/invoices.csv', 'invoices.csv')
    } catch (err) {
      showApiError(err, 'Export failed')
    }
  }

  return (
    <>
      {/* Wraps on a phone, so that the buttons stay on the screen. */}
      <div className="flex flex-wrap justify-between items-center gap-3">
        <div className="min-w-0 flex-1 basis-72">
          <h1 className="text-2xl font-semibold text-foreground">Invoices</h1>
          <p className="text-sm text-muted-foreground mt-1 flex items-center gap-2">
            <span>
              The bills Hardcount makes for your customers, with what each one owes and whether it's paid
              {statusFilter ? ` · Showing ${statusTabLabel(statusFilter).toLowerCase()}` : overdueFilter ? ' · Showing past due' : !paymentStatusFilter && !customerFilter && !attentionFilter && total > 0 ? ` · ${total} total` : ''}
            </span>
            {paymentStatusFilter && (
              <Badge variant="secondary" className="gap-1">
                {paymentStatusLabel(paymentStatusFilter)}
                <button
                  type="button"
                  onClick={() => setUrlState({ payment_status: '', page: '1' })}
                  className="ml-0.5 hover:text-foreground"
                  aria-label="Clear payment status filter"
                >
                  ×
                </button>
              </Badge>
            )}
            {attentionFilterLabel(attentionFilter) && (
              <Badge variant="secondary" className="gap-1">
                {attentionFilterLabel(attentionFilter)}
                <button
                  type="button"
                  onClick={() => setUrlState({ attention: '', page: '1' })}
                  className="ml-0.5 hover:text-foreground"
                  aria-label="Clear attention filter"
                >
                  ×
                </button>
              </Badge>
            )}
            {/* The customer filter, set by a link from the customer's page. It
                can be removed here. */}
            {customerFilter && (
              <Badge variant="secondary" className="gap-1">
                customer: {filterCustomer?.display_name || customerFilter}
                <button
                  type="button"
                  onClick={() => setUrlState({ customer: '', page: '1' })}
                  className="ml-0.5 hover:text-foreground"
                  aria-label="Clear customer filter"
                >
                  ×
                </button>
              </Badge>
            )}
          </p>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          {total > 0 && (
            <Button variant="outline" size="sm" onClick={handleExport}>
              <Download size={16} className="mr-2" />
              Export all as CSV
            </Button>
          )}
          <div className="flex flex-wrap gap-1 bg-muted rounded-lg p-1">
            {/* "Past due" is not a status. The server works it out (finalized,
                not paid, and after the due date), so it has its own ?overdue=. */}
            {STATUS_TABS.map(f => {
              const active = f.overdue ? !!overdueFilter : !overdueFilter && statusFilter === f.value
              return (
                <button
                  key={f.label}
                  onClick={() => setUrlState({ status: f.value, overdue: f.overdue ? '1' : '', page: '1' })}
                  className={cn(
                    'px-3 py-1.5 rounded-md text-xs font-medium transition-colors',
                    active
                      ? 'bg-background text-foreground shadow-sm'
                      : 'text-muted-foreground hover:text-foreground'
                  )}
                >
                  {f.label}
                </button>
              )
            })}
          </div>
        </div>
      </div>

      {/* The search and the dates. They stay when nothing is found, so that
          they can be changed. */}
      {(total > 0 || search || customerFilter || dateFrom || dateTo) && (
        <div className="flex flex-wrap items-center gap-3 mt-6">
          <div className="relative w-full sm:w-auto sm:flex-1">
            <Search size={16} className="absolute left-3 top-2.5 text-muted-foreground" />
            <Input
              value={search}
              onChange={e => setUrlState({ search: e.target.value, page: '1' })}
              placeholder="Search by number, customer or email"
              aria-label="Search invoices by number, customer name or email"
              className="pl-9"
            />
          </div>
          <CustomerCombobox
            value={customerFilter}
            onChange={(id) => setUrlState({ customer: id, page: '1' })}
            placeholder="All customers"
            clearable
            className="min-w-0 w-full sm:w-56"
          />
          <span className="w-full sm:w-auto text-sm text-muted-foreground">Created</span>
          <DatePicker
            value={dateFrom}
            onChange={(v) => setUrlState({ dateFrom: v, page: '1' })}
            placeholder="From date"
            className="min-w-0 flex-1 sm:flex-none sm:w-44"
            timeZone={tz}
            now={wallClockNow()}
          />
          <DatePicker
            value={dateTo}
            onChange={(v) => setUrlState({ dateTo: v, page: '1' })}
            placeholder="To date"
            className="min-w-0 flex-1 sm:flex-none sm:w-44"
            timeZone={tz}
            now={wallClockNow()}
            min={dateFrom || undefined}
          />
        </div>
      )}

      {/* Table */}
      <Card className="mt-4">
        <CardContent className="p-0">
          {loadErrorObj ? (
            <LoadError what="invoices" error={loadErrorObj} onRetry={() => refetch()} />
          ) : loading ? (
            <TableSkeleton columns={7} />
          ) : total === 0 ? (
            statusFilter || paymentStatusFilter || overdueFilter || customerFilter || attentionFilterLabel(attentionFilter) || debouncedSearch || dateFrom || dateTo ? (
              <EmptyState
                title={
                  debouncedSearch
                    ? `No invoices match “${debouncedSearch}”`
                    : overdueFilter
                    ? 'No past-due invoices'
                    : statusFilter && paymentStatusFilter
                    ? `No ${statusTabLabel(statusFilter).toLowerCase()} invoices match “${paymentStatusLabel(paymentStatusFilter)}”`
                    : statusFilter
                    ? `No ${statusTabLabel(statusFilter).toLowerCase()} invoices`
                    : paymentStatusFilter
                    ? `No invoices match “${paymentStatusLabel(paymentStatusFilter)}”`
                    : attentionFilterLabel(attentionFilter)
                    ? `No invoices match “${attentionFilterLabel(attentionFilter)}”`
                    : 'No invoices match the current filters'
                }
                description="Try a different filter to see more results."
                action={{
                  label: 'Clear filters',
                  variant: 'outline',
                  onClick: () => setUrlState({ status: '', payment_status: '', overdue: '', customer: '', attention: '', search: '', dateFrom: '', dateTo: '', page: '1' }),
                }}
              />
            ) : (
              <EmptyState
                icon={Receipt}
                title="No invoices yet"
                description="A customer's plan makes an invoice when its month ends, and when it ends or moves."
                action={{
                  label: 'View customers',
                  to: '/customers',
                  variant: 'outline',
                }}
              />
            )
          ) : sorted.length === 0 ? (
            // The address names a page after the last one, for example from an
            // old bookmark.
            <div className="px-6 py-8 text-center">
              <p className="text-sm text-muted-foreground mb-3">This page is out of range for the current filters</p>
              <Button variant="outline" size="sm" onClick={() => setUrlState({ page: '1' })}>
                Back to first page
              </Button>
            </div>
          ) : (
            <>
              <Table>
                <TableHeader>
                  <TableRow>
                    <SortableHead label="Invoice" sortKey="invoice_number" activeSortKey={sortKey} sortDir={sortDir} onSort={onSort} />
                    {/* On a phone the first cell has the whole row, and the
                        other columns are hidden. */}
                    <TableHead className="text-xs font-medium hidden sm:table-cell">Customer</TableHead>
                    <SortableHead label="Status" sortKey="status" activeSortKey={sortKey} sortDir={sortDir} onSort={onSort} className="hidden sm:table-cell" />
                    <SortableHead label="Payment" sortKey="payment_status" activeSortKey={sortKey} sortDir={sortDir} onSort={onSort} className="hidden sm:table-cell" />
                    <SortableHead label="Period" sortKey="billing_period_start" activeSortKey={sortKey} sortDir={sortDir} onSort={onSort} className="hidden sm:table-cell" />
                    <SortableHead label="Amount" sortKey="amount_due_cents" activeSortKey={sortKey} sortDir={sortDir} onSort={onSort} className="hidden sm:table-cell text-right" />
                    <TableHead className="text-xs font-medium text-right hidden sm:table-cell">PDF</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {sorted.map((inv: Invoice) => {
                    const now = resolveNow(inv)
                    // A top-up gets its number when it is paid. Without a
                    // payment it never has one.
                    const name = invoiceLabel(inv)
                    const badge = invoiceStatus(inv, now)
                    const chip = invoicePaymentChip(inv)
                    const customerName = customerMap[inv.customer_id]?.display_name || unknownCustomer
                    const amount = formatCents(invoiceAmountCents(inv), inv.currency)
                    // Only a finalized invoice is due. A draft is not issued
                    // yet, and a paid or voided one is no longer due.
                    const due = inv.due_at && inv.status === 'finalized'
                      ? <DueBadge dueAt={inv.due_at} warningDays={3} now={now} />
                      : null
                    return (
                    <TableRow
                      key={inv.id}
                      className="cursor-pointer hover:bg-muted/50 transition-colors"
                      onClick={(e) => {
                        const target = e.target as HTMLElement
                        if (target.closest('button, a, input, select')) return
                        navigate(`/invoices/${inv.id}`)
                      }}
                    >
                      <TableCell>
                        {/* On a phone each row has two lines: the number, the
                            customer and the amount, and below them the status
                            and the due date. A tap opens the invoice. */}
                        {phone && <div className="space-y-1.5">
                          <div className="flex items-baseline justify-between gap-3">
                            <div className="min-w-0 truncate text-sm">
                              <Link to={`/invoices/${inv.id}`} className="font-medium text-foreground hover:text-primary">{name}</Link>
                              <span className="text-muted-foreground"> · {customerName}</span>
                            </div>
                            <span className="shrink-0 tabular-nums font-mono text-sm">{amount}</span>
                          </div>
                          <div className="flex flex-wrap items-center justify-between gap-2">
                            <div className="flex flex-wrap items-center gap-1.5">
                              <StatusBadge status={badge} />
                              {chip && <StatusBadge status={chip} />}
                            </div>
                            {due}
                          </div>
                        </div>}
                        {!phone && <div className="flex items-center gap-1.5">
                          <Link
                            to={`/invoices/${inv.id}`}
                            className="text-sm font-medium text-foreground hover:text-primary transition-colors whitespace-nowrap"
                            title={name}
                          >
                            {name}
                          </Link>
                          <AttentionDot attention={inv.attention} />
                        </div>}
                      </TableCell>
                      <TableCell className="text-sm hidden sm:table-cell">
                        <div className="flex items-center gap-2.5">
                          <InitialsAvatar name={customerName} size="xs" />
                          <Link
                            to={`/customers/${inv.customer_id}`}
                            onClick={e => e.stopPropagation()}
                            className="text-sm font-medium text-foreground hover:text-primary truncate block max-w-[160px]"
                            title={customerName}
                          >
                            {customerName}
                          </Link>
                        </div>
                      </TableCell>
                      <TableCell className="hidden sm:table-cell">
                        <StatusBadge status={badge} />
                      </TableCell>
                      <TableCell className="hidden sm:table-cell">
                        <div className="flex items-center gap-2">
                          {/* Not on a draft. Its payment status is "pending",
                              but there is no payment yet, and it would look
                              stuck. */}
                          {/* Show the payment status only if it says more than
                              the badge beside it, so never "Payment failed"
                              beside "Failed". */}
                          {chip && <StatusBadge status={chip} />}
                          {due}
                          {inv.status === 'draft' && (
                            <span className="text-xs text-muted-foreground">—</span>
                          )}
                        </div>
                      </TableCell>
                      <TableCell className="text-sm text-muted-foreground hidden sm:table-cell">
                        {inv.billing_period_display || '\u2014'}
                      </TableCell>
                      <TableCell className="text-right tabular-nums font-mono text-sm hidden sm:table-cell">
                        {/* The amount by which the list is sorted: for a voided
                            invoice what it was for, and for a paid one what was
                            paid. */}
                        {amount}
                      </TableCell>
                      <TableCell className="text-right hidden sm:table-cell">
                        <Button
                          variant="outline"
                          size="sm"
                          aria-label={`Download PDF for ${name}`}
                          title="Download PDF"
                          onClick={async (e) => {
                            e.stopPropagation()
                            try {
                              await downloadPDF(inv.id, name)
                            } catch (err) {
                              showApiError(err, 'Failed to download PDF')
                            }
                          }}
                        >
                          <Download size={14} />
                        </Button>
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
            </>
          )}
        </CardContent>
      </Card>
    </>
  )
}

// AttentionDot marks an invoice that needs someone to act. The color says how
// urgent it is, and the tooltip has the reason in a few words. Keep the name
// for screen readers short too, because they read it for every row. The full
// text is on the invoice's page.
function AttentionDot({ attention }: { attention: Invoice['attention'] }) {
  if (!attention) return null
  const color =
    attention.severity === 'critical'
      ? 'bg-destructive'
      : attention.severity === 'warning'
        ? 'bg-amber-500'
        : 'bg-blue-500'
  return (
    <span
      className={cn('inline-block w-1.5 h-1.5 rounded-full shrink-0', color)}
      title={attentionReasonLabel(attention.reason, attention.code)}
      aria-label={`Needs attention: ${attentionReasonLabel(attention.reason, attention.code)}`}
    />
  )
}

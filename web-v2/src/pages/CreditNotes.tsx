import { useState, useMemo } from 'react'
import { genericStatus } from '@/lib/statusLabels'
import { StatusBadge } from '@/components/StatusBadge'
import { usePageTitle } from '@/hooks/usePageTitle'
import { Link, useNavigate } from 'react-router-dom'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { toast } from 'sonner'
import { invalidateMoneySurfaces } from '@/lib/invalidateMoney'
import { api, downloadCreditNotePDF, formatCents, formatDate, formatDateTime } from '@/lib/api'
import type { CreditNote, Invoice, Customer } from '@/lib/api'
import { wallClockNow } from '@/lib/effectiveNow'
import { creditNoteChannelLabel, refundUnconfirmed, returnedAnotherWayBadge } from '@/lib/creditNoteRefunds'
import { showApiError } from '@/lib/formErrors'
import { emailActionState } from '@/lib/emailOffNotices'
import { authApi } from '@/lib/auth'
import { RecordedFromStripeTag } from '@/components/StripeRefundActions'
import { useCardRefundActions } from '@/components/CardRefundActions'
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from '@/components/ui/dropdown-menu'
import { downloadCSV } from '@/lib/csv'
import { CREDIT_NOTE_CSV_HEADERS, creditNoteCsvRow, creditNoteMatchesSearch } from '@/lib/creditNoteCsv'
import { creditNoteStatFigures, creditNotesListView } from '@/lib/creditNoteStats'
import { useSortable, type SortDir } from '@/hooks/useSortable'
import { useUrlState } from '@/hooks/useUrlState'
import { cn } from '@/lib/utils'
import { creditNoteReasonLabel } from '@/lib/status'

import { Button } from '@/components/ui/button'
import { LoadError } from '@/components/LoadError'
import { Input } from '@/components/ui/input'
import { Badge } from '@/components/ui/badge'
import { Card, CardContent } from '@/components/ui/card'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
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

import { Search, Download, Loader2, ArrowUpDown, ArrowUp, ArrowDown, FileMinus, Mail, MoreHorizontal, RotateCw, HandCoins } from 'lucide-react'
import { EmptyState } from '@/components/EmptyState'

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

export default function CreditNotesPage() {
  usePageTitle('Credit notes')
  const [sendTarget, setSendTarget] = useState<CreditNote | null>(null)
  const [urlState, setUrlState] = useUrlState({
    search: '',
    status: '',
    refund_status: '',
    page: '1',
    sort: 'created_at',
    dir: 'desc',
  })
  const { search, status: filterStatus, refund_status: refundStatusFilter, sort: sortKey } = urlState
  const sortDir = urlState.dir as SortDir
  const page = Math.max(1, parseInt(urlState.page) || 1)
  const queryClient = useQueryClient()

  // Server-side sort: pass sort/dir; backend tie-breaks on id.
  const notesQueryParams = useMemo(() => {
    const params = new URLSearchParams()
    // Explicit page-size ceiling (server clamps at 100; the implicit
    // default was 25, silently truncating the list under the client-side
    // pagination). Search here spans joined customer/invoice fields, so
    // rows stay client-paginated; the notice below surfaces truncation.
    params.set('limit', '100')
    if (filterStatus) params.set('status', filterStatus)
    if (refundStatusFilter) params.set('refund_status', refundStatusFilter)
    if (sortKey) params.set('sort', sortKey)
    if (sortDir) params.set('dir', sortDir)
    return params.toString()
  }, [filterStatus, refundStatusFilter, sortKey, sortDir])
  const { data: notesData, isLoading: notesLoading, error: notesErrorObj, refetch: refetchNotes } = useQuery({
    queryKey: ['credit-notes', filterStatus, refundStatusFilter, sortKey, sortDir],
    queryFn: () => api.listCreditNotes(notesQueryParams),
  })

  // Fetch only the customers + invoices referenced by visible credit
  // notes (avoids the "Unknown" / truncated-ID pagination bug — see
  // Invoices.tsx for full rationale). Both lookups re-fetch when the
  // visible credit-note page changes.
  const refIds = useMemo(() => {
    const cSet = new Set<string>()
    const iSet = new Set<string>()
    ;(notesData?.data ?? []).forEach(n => {
      if (n.customer_id) cSet.add(n.customer_id)
      if (n.invoice_id) iSet.add(n.invoice_id)
    })
    return { customers: Array.from(cSet), invoices: Array.from(iSet) }
  }, [notesData])
  const { data: invoicesData } = useQuery({
    queryKey: ['invoices-by-ids-for-cn', refIds.invoices],
    queryFn: () => api.listInvoices(refIds.invoices.length > 0 ? `ids=${refIds.invoices.join(',')}&limit=${refIds.invoices.length}` : ''),
    enabled: refIds.invoices.length > 0,
  })

  // Under ['customers'], so a customer edit refreshes the names.
  const { data: customersData } = useQuery({
    queryKey: ['customers', 'by-ids', refIds.customers],
    queryFn: () => api.listCustomers(refIds.customers.length > 0 ? `ids=${refIds.customers.join(',')}&limit=${refIds.customers.length}` : ''),
    enabled: refIds.customers.length > 0,
  })

  const notes = useMemo(() => notesData?.data ?? [], [notesData])
  const loading = notesLoading

  const invoiceMap = useMemo(() => {
    const iMap: Record<string, Invoice> = {}
    ;(invoicesData?.data ?? []).forEach(inv => { iMap[inv.id] = inv })
    return iMap
  }, [invoicesData])

  const customerMap = useMemo(() => {
    const cMap: Record<string, Customer> = {}
    ;(customersData?.data ?? []).forEach(c => { cMap[c.id] = c })
    return cMap
  }, [customersData])
  // While the names load a row reads "…", not "Unknown": a customer is
  // unknown only once the names arrived without it (W-17).
  const unknownCustomer = customersData ? 'Unknown customer' : '…'

  const navigate = useNavigate()
  const [exporting, setExporting] = useState(false)

  // Header, tabs and stat cards come from the server, which counts every note
  // and sums money per currency. The list below is a page of at most 100 rows
  // filtered to the open tab, so it cannot be their source (E12).
  const { data: statsData } = useQuery({
    queryKey: ['credit-notes', 'stats'],
    queryFn: () => api.getCreditNoteStats(),
  })
  const stats = statsData ? creditNoteStatFigures(statsData) : null
  const counts = stats?.counts

  // Filter + search
  const filtered = useMemo(() => notes.filter(n => {
    if (filterStatus && n.status !== filterStatus) return false
    return creditNoteMatchesSearch(n, search, customerMap[n.customer_id]?.display_name, invoiceMap[n.invoice_id]?.invoice_number)
  }), [notes, filterStatus, search, customerMap, invoiceMap])

  // Server-side sort end-to-end. Client-side re-sort would only sort
  // the current page, breaking pagination semantics.
  const { onSort } = useSortable(
    filtered,
    sortKey,
    sortDir,
    (key, dir) => setUrlState({ sort: key, dir }),
  )
  const sorted = filtered

  // The list is the 100 newest notes that match the server-side filters;
  // total counts them all.
  const listTotal = notesData?.total ?? 0
  const truncated = listTotal > notes.length
  // Tab counts, the open tab's total and the empty list's words for the open
  // filters. The server counts by status only, so under the refund filter the
  // tabs show no counts.
  const { tabCounts, empty } = creditNotesListView(counts, filterStatus, refundStatusFilter)
  const totalPages = Math.ceil(sorted.length / PAGE_SIZE)
  const currentPage = Math.min(page, totalPages || 1)
  const paginated = sorted.slice((currentPage - 1) * PAGE_SIZE, currentPage * PAGE_SIZE)

  // The file holds every credit note that matches the filters and the
  // search. The page loads at most 100, so the export reads them all again.
  const handleExport = async () => {
    setExporting(true)
    try {
      const query: Record<string, string> = { sort: sortKey, dir: sortDir }
      if (filterStatus) query.status = filterStatus
      if (refundStatusFilter) query.refund_status = refundStatusFilter
      const all = (await api.listAllCreditNotes(query)).data
      const [customers, invoices] = await Promise.all([
        api.listCustomersByIds([...new Set(all.map(n => n.customer_id).filter(Boolean))]),
        api.listInvoicesByIds([...new Set(all.map(n => n.invoice_id).filter(Boolean))]),
      ])
      const names = new Map(customers.data.map(c => [c.id, c.display_name]))
      const numbers = new Map(invoices.data.map(i => [i.id, i.invoice_number]))
      const rows = all
        .filter(n => creditNoteMatchesSearch(n, search, names.get(n.customer_id), numbers.get(n.invoice_id)))
        .map(n => creditNoteCsvRow(n, names.get(n.customer_id) || '', numbers.get(n.invoice_id) || ''))
      downloadCSV('credit-notes.csv', CREDIT_NOTE_CSV_HEADERS, rows)
    } catch (err) {
      showApiError(err, 'Export failed')
    } finally {
      setExporting(false)
    }
  }

  return (
    <>
      {/* Header */}
      <div className="flex flex-wrap justify-between items-center gap-3">
        <div className="min-w-0 flex-1 basis-72">
          <h1 className="text-2xl font-semibold text-foreground">Credit notes</h1>
          <p className="text-sm text-muted-foreground mt-1">A credit note records money given back on a paid invoice: a refund made in Stripe, or a top-up's unused credit refunded{counts && counts.all > 0 ? ` · ${counts.all} total` : ''}</p>
        </div>
        <div className="flex items-center gap-2">
          {notes.length > 0 && (
            <Button variant="outline" size="sm" onClick={handleExport} disabled={exporting}>
              <Download size={16} className="mr-2" /> {exporting ? 'Exporting…' : 'Export CSV'}
            </Button>
          )}
        </div>
      </div>

      {/* Summary cards */}
      {stats && stats.counts.all > 0 && (
        <div className="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-4 gap-4 mt-6">
          <Card>
            <CardContent className="px-5 py-4">
              <p className="text-xs font-medium text-muted-foreground">Total credited</p>
              <p className="text-xl font-semibold text-foreground mt-1 tabular-nums">{stats.total}</p>
              {stats.credited && <p className="text-xs mt-0.5 text-muted-foreground">{stats.credited} added to balances</p>}
            </CardContent>
          </Card>
          <Card>
            <CardContent className="px-5 py-4">
              <p className="text-xs font-medium text-muted-foreground">Refunded to Card</p>
              <p className="text-xl font-semibold text-primary mt-1 tabular-nums">{stats.refunded}</p>
              {(stats.refundPending || stats.refundFailed) && (
                <p className="text-xs mt-0.5">
                  {stats.refundPending && <span className="text-warning-foreground">{stats.refundPending} not confirmed yet</span>}
                  {stats.refundPending && stats.refundFailed && <span className="text-muted-foreground"> · </span>}
                  {stats.refundFailed && <span className="text-danger-foreground">{stats.refundFailed} failed — not returned</span>}
                </p>
              )}
            </CardContent>
          </Card>
          <Card>
            <CardContent className="px-5 py-4">
              <p className="text-xs font-medium text-muted-foreground">Returned another way</p>
              <p className="text-xl font-semibold text-foreground mt-1 tabular-nums">{stats.returnedAnotherWay}</p>
            </CardContent>
          </Card>
          <Card>
            <CardContent className="px-5 py-4">
              <p className="text-xs font-medium text-muted-foreground">Issued</p>
              <p className="text-xl font-semibold text-foreground mt-1">{stats.counts.issued}</p>
            </CardContent>
          </Card>
        </div>
      )}

      {/* Filter tabs + search */}
      {(notes.length > 0 || filterStatus) && (
        <div className="flex items-center gap-3 mt-6">
          <div className="flex gap-1 bg-muted rounded-lg p-1">
            {[
              { value: '', label: 'All', count: tabCounts?.all ?? 0 },
              { value: 'issued', label: 'Issued', count: tabCounts?.issued ?? 0 },
              { value: 'voided', label: 'Voided', count: tabCounts?.voided ?? 0 },
            ].map(f => (
              <button
                key={f.value}
                onClick={() => setUrlState({ status: f.value, page: '1' })}
                className={cn(
                  'px-3 py-1.5 rounded-md text-xs font-medium transition-colors',
                  filterStatus === f.value
                    ? 'bg-background text-foreground shadow-sm'
                    : 'text-muted-foreground hover:text-foreground'
                )}
              >
                {f.label}
                {f.count > 0 && <span className="ml-1 text-muted-foreground">{f.count}</span>}
              </button>
            ))}
          </div>
          <div className="relative flex-1">
            <Search size={16} className="absolute left-3 top-2.5 text-muted-foreground" />
            <Input
              value={search}
              onChange={e => setUrlState({ search: e.target.value, page: '1' })}
              placeholder="Search by number, customer, invoice, or reason..."
              className="pl-9"
            />
          </div>
        </div>
      )}

      {refundStatusFilter === 'needs_attention' && (
        <div className="mt-3 flex items-center gap-2 text-xs">
          <span className="inline-flex items-center gap-1.5 rounded-full bg-destructive/10 px-2.5 py-1 font-medium text-destructive">
            Showing refunds needing attention (failed, unconfirmed, or pending &gt; 72h)
            <button
              onClick={() => setUrlState({ refund_status: '', page: '1' })}
              className="hover:text-foreground"
              aria-label="Clear refund filter"
            >
              ✕
            </button>
          </span>
        </div>
      )}

      {/* Table */}
      <Card className="mt-4">
        <CardContent className="p-0">
          {notesErrorObj ? (
            <LoadError what="credit notes" error={notesErrorObj} onRetry={() => refetchNotes()} />
          ) : loading ? (
            <TableSkeleton columns={7} />
          ) : notes.length === 0 ? (
            empty ? (
              <EmptyState
                title={empty.title}
                description={empty.description}
                action={{
                  label: 'Clear filter',
                  variant: 'outline',
                  onClick: () => setUrlState({ [empty.clear]: '', page: '1' }),
                }}
              />
            ) : (
              <EmptyState
                icon={FileMinus}
                title="No credit notes yet"
                description="Hardcount writes one when a paid invoice is refunded in Stripe, or a top-up's unused credit is refunded."
              />
            )
          ) : filtered.length === 0 ? (
            <p className="px-6 py-8 text-sm text-muted-foreground text-center">
              No credit notes match your search
            </p>
          ) : (
            <>
              <Table>
                <TableHeader>
                  <TableRow>
                    <SortableHead label="Number" sortKey="credit_note_number" activeSortKey={sortKey} sortDir={sortDir} onSort={onSort} />
                    <TableHead className="text-xs font-medium">Customer</TableHead>
                    <TableHead className="text-xs font-medium">Invoice</TableHead>
                    <TableHead className="text-xs font-medium">Reason</TableHead>
                    <SortableHead label="Status" sortKey="status" activeSortKey={sortKey} sortDir={sortDir} onSort={onSort} />
                    <SortableHead label="Amount" sortKey="total_cents" activeSortKey={sortKey} sortDir={sortDir} onSort={onSort} className="text-right" />
                    <SortableHead label="Date" sortKey="created_at" activeSortKey={sortKey} sortDir={sortDir} onSort={onSort} />
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {paginated.map((note: CreditNote) => {
                    const isRefund = note.refund_amount_cents > 0
                    const channelLabel = creditNoteChannelLabel(note)
                    const marked = returnedAnotherWayBadge(note)
                    return (
                      <TableRow key={note.id}>
                        <TableCell>
                          <span className="inline-flex items-center gap-2">
                            <p className="text-sm font-medium text-foreground">{note.credit_note_number}</p>
                          </span>
                          <p className="text-xs text-muted-foreground mt-0.5">{channelLabel}</p>
                        </TableCell>
                        {/* A long name is cut, with its whole text on hover, so the
                            table fits the page with the row's menu. */}
                        <TableCell className="text-sm max-w-[160px] truncate" title={customerMap[note.customer_id]?.display_name}>
                          <Link to={`/customers/${note.customer_id}`} className="text-primary hover:underline">
                            {customerMap[note.customer_id]?.display_name || unknownCustomer}
                          </Link>
                        </TableCell>
                        <TableCell className="text-sm">
                          <Link to={`/invoices/${note.invoice_id}`} className="text-primary hover:underline font-mono">
                            {invoiceMap[note.invoice_id]?.invoice_number || note.invoice_id.slice(0, 12) + '...'}
                          </Link>
                        </TableCell>
                        {/* Tooltip must show what the CELL shows. `note.reason` is the raw
                            enum code for system-issued notes — the cell renders
                            "Quantity decrease" while the hover said
                            "subscription_quantity_decrease". For operator free text
                            the two are identical, so nothing is lost either way. */}
                        <TableCell className="text-sm text-muted-foreground max-w-[180px] truncate" title={creditNoteReasonLabel(note.reason)}>
                          {creditNoteReasonLabel(note.reason)}
                          {/* A note whose card refund is a refund made in Stripe
                              (ADR-134), under the reason. The wrapper is 0 wide
                              to the table's sizing (w-0) and then takes the
                              column's width (min-w-full), so the tag never
                              widens the table: under a short reason it is cut
                              with an ellipsis, and its tooltip names it in full
                              with the refund's id (also shown on the invoice). */}
                          {note.recorded_from_stripe && (
                            <div className="mt-0.5 w-0 min-w-full">
                              <RecordedFromStripeTag note={note} className="max-w-full h-4 px-1.5 py-0 text-[10px]" />
                            </div>
                          )}
                        </TableCell>
                        <TableCell>
                          {/* The badges wrap, so a refund's state never widens the table. */}
                          <div className="flex flex-wrap items-center gap-1.5">
                            <StatusBadge status={genericStatus(note.status)} />
                            {isRefund && refundUnconfirmed(note, wallClockNow()) && (
                              <Badge variant="danger" title="The refund's result was never recorded. Retry checks Stripe before creating a new refund.">
                                not confirmed
                              </Badge>
                            )}
                            {isRefund && note.status === 'issued' && note.refund_status && note.refund_status !== 'none' && (
                              <Badge variant={note.refund_status === 'succeeded' ? 'success' : note.refund_status === 'failed' ? 'danger' : 'warning'}>
                                {note.refund_status === 'succeeded' ? 'refunded' : note.refund_status === 'failed' ? 'refund failed' : 'refund pending'}
                              </Badge>
                            )}
                            {marked && <Badge variant="info">{marked}</Badge>}
                          </div>
                        </TableCell>
                        <TableCell className="text-right tabular-nums font-mono text-sm">
                          {formatCents(note.total_cents, note.currency)}
                        </TableCell>
                        <TableCell>
                          <div className="flex items-center justify-between">
                            <span className="text-sm text-muted-foreground whitespace-nowrap">
                              {note.issued_at ? formatDate(note.issued_at) : formatDateTime(note.created_at)}
                            </span>
                            <CreditNoteRowMenu
                              note={note}
                              onSend={() => setSendTarget(note)}
                              onChanged={() => invalidateMoneySurfaces(queryClient)}
                              onOpenInvoice={() => navigate(`/invoices/${note.invoice_id}`)}
                            />
                          </div>
                        </TableCell>
                      </TableRow>
                    )
                  })}
                </TableBody>
              </Table>

              {truncated && (
                <div className="border-t border-border px-4 py-2 text-xs text-muted-foreground">
                  {`Showing the ${notes.length} most recent of ${listTotal} credit notes. Use the status filter to narrow older ones.`}
                </div>
              )}

              {/* Pagination */}
              {totalPages > 1 && (
                <div className="border-t border-border px-4 py-3 flex items-center justify-between">
                  <p className="text-xs text-muted-foreground lg:shrink-0 lg:whitespace-nowrap">
                    Showing {(currentPage - 1) * PAGE_SIZE + 1}
                    {'\u2013'}
                    {Math.min(currentPage * PAGE_SIZE, sorted.length)} of {sorted.length}
                  </p>
                  <Pagination>
                    <PaginationContent>
                      <PaginationItem>
                        <PaginationPrevious
                          onClick={() => setUrlState({ page: String(Math.max(1, currentPage - 1)) })}
                          className={cn(currentPage <= 1 && 'pointer-events-none opacity-50')}
                        />
                      </PaginationItem>
                      {Array.from({ length: Math.min(totalPages, 5) }, (_, i) => {
                        let pageNum: number
                        if (totalPages <= 5) {
                          pageNum = i + 1
                        } else if (currentPage <= 3) {
                          pageNum = i + 1
                        } else if (currentPage >= totalPages - 2) {
                          pageNum = totalPages - 4 + i
                        } else {
                          pageNum = currentPage - 2 + i
                        }
                        return (
                          <PaginationItem key={pageNum}>
                            <PaginationLink
                              onClick={() => setUrlState({ page: String(pageNum) })}
                              isActive={currentPage === pageNum}
                            >
                              {pageNum}
                            </PaginationLink>
                          </PaginationItem>
                        )
                      })}
                      <PaginationItem>
                        <PaginationNext
                          onClick={() => setUrlState({ page: String(Math.min(totalPages, currentPage + 1)) })}
                          className={cn(currentPage >= totalPages && 'pointer-events-none opacity-50')}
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

      {/* Send credit-note email */}
      {sendTarget && (
        <SendCreditNoteDialog
          note={sendTarget}
          onClose={() => setSendTarget(null)}
          onSent={() => { setSendTarget(null); toast.success('Credit note email sent') }}
        />
      )}
    </>
  )
}

// --- Send Credit Note Email Dialog (ADR-082) ---

// CreditNoteRowMenu is a credit note row's actions in one "⋯" menu, so the
// table fits the page: Retry refund and "Mark as returned another way" while
// its card refund has not succeeded, Download PDF and Send, on an issued
// note. The row's badges keep a failed refund visible.
function CreditNoteRowMenu({ note, onSend, onChanged, onOpenInvoice }: {
  note: CreditNote
  onSend: () => void
  onChanged: () => void
  onOpenInvoice: () => void
}) {
  const refund = useCardRefundActions(note, { onChanged, onOpenInvoice })
  const { data: whoami } = useQuery({ queryKey: ['whoami'], queryFn: () => authApi.whoami(), staleTime: Infinity })
  const send = emailActionState(whoami?.smtp_configured)
  if (note.status !== 'issued') return null
  const downloadPDF = async () => {
    try {
      await downloadCreditNotePDF(note.id, note.credit_note_number)
    } catch (err) {
      showApiError(err, 'Failed to download PDF')
    }
  }
  return (
    <>
      <DropdownMenu>
        <DropdownMenuTrigger render={<Button variant="ghost" size="icon" className="ml-3 size-10 md:size-8" aria-label={`Actions for ${note.credit_note_number}`} />}>
          <MoreHorizontal size={16} />
        </DropdownMenuTrigger>
        <DropdownMenuContent align="end" className="w-60">
          {refund.showRetry && (
            <DropdownMenuItem onClick={refund.retry} disabled={refund.retrying}>
              <RotateCw size={14} className="mr-2" />
              Retry refund
            </DropdownMenuItem>
          )}
          {refund.showMark && (
            <DropdownMenuItem onClick={refund.openMark}>
              <HandCoins size={14} className="mr-2" />
              Mark as returned another way
            </DropdownMenuItem>
          )}
          <DropdownMenuItem onClick={downloadPDF}>
            <Download size={14} className="mr-2" />
            Download PDF
          </DropdownMenuItem>
          <DropdownMenuItem onClick={onSend} disabled={send.disabled}>
            <Mail size={14} className="mr-2 self-start mt-0.5" />
            <span>
              Send
              {send.note && <span className="block text-xs text-muted-foreground">{send.note}</span>}
            </span>
          </DropdownMenuItem>
        </DropdownMenuContent>
      </DropdownMenu>
      {refund.dialog}
    </>
  )
}

function SendCreditNoteDialog({ note, onClose, onSent }: {
  note: CreditNote; onClose: () => void; onSent: () => void
}) {
  // Fetch the full customer for the recipient + CC prefill — the list
  // rows the page already holds don't carry additional_emails.
  const { data: cust } = useQuery({
    queryKey: ['customer', note.customer_id],
    queryFn: () => api.getCustomer(note.customer_id),
  })
  const [email, setEmail] = useState('')
  const [cc, setCc] = useState('')
  const [touched, setTouched] = useState(false)
  const [sending, setSending] = useState(false)
  const [error, setError] = useState('')

  // Prefill once the customer loads (unless the operator already typed).
  if (cust && !touched && email === '' && (cust.email || (cust.additional_emails || []).length > 0)) {
    setEmail(cust.email || '')
    setCc((cust.additional_emails || []).join(', '))
  }

  const handleSend = async () => {
    if (!email.trim() || sending) return
    setSending(true)
    setError('')
    try {
      const ccList = cc.split(',').map(s => s.trim()).filter(Boolean)
      await api.sendCreditNoteEmail(note.id, email.trim(), ccList)
      onSent()
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to send')
    } finally {
      setSending(false)
    }
  }

  return (
    <Dialog open onOpenChange={(open) => { if (!open) onClose() }}>
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>Email Credit Note {note.credit_note_number}</DialogTitle>
          <DialogDescription>Sends the credit note PDF to your customer.</DialogDescription>
        </DialogHeader>
        <div className="space-y-4">
          <div className="space-y-2">
            <label htmlFor="cn-email" className="text-sm font-medium">Recipient email</label>
            <Input id="cn-email" type="email" value={email}
              onChange={e => { setEmail(e.target.value); setTouched(true) }}
              placeholder="customer@example.com" />
          </div>
          <div className="space-y-2">
            <label htmlFor="cn-cc" className="text-sm font-medium">CC</label>
            <Input id="cn-cc" value={cc}
              onChange={e => { setCc(e.target.value); setTouched(true) }}
              placeholder="finance@customer.com, ap@customer.com" />
            <p className="text-xs text-muted-foreground">Separate with commas. Clear the field to email only the recipient.</p>
          </div>
          {error && <p className="text-sm text-destructive">{error}</p>}
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose}>Cancel</Button>
            <Button onClick={handleSend} disabled={sending || !email.trim()}>
              {sending ? <><Loader2 size={14} className="animate-spin mr-2" />Sending...</> : 'Send email'}
            </Button>
          </DialogFooter>
        </div>
      </DialogContent>
    </Dialog>
  )
}

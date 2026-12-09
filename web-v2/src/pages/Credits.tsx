import { useState, useMemo } from 'react'
import { usePageTitle } from '@/hooks/usePageTitle'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { Link } from 'react-router-dom'
import { useMutation } from '@tanstack/react-query'
import { useForm } from 'react-hook-form'
import { zodResolver } from '@hookform/resolvers/zod'
import { z } from 'zod'
import { toast } from 'sonner'
import { invalidateMoneySurfaces } from '@/lib/invalidateMoney'
import { api, formatCents, formatCentsBare, formatDate, formatDateTime, getCurrencySymbol } from '@/lib/api'
import { amountsByCurrencyText, sumByCurrency } from '@/lib/money'
import { creditBalanceFilter, creditBalanceFilterLabels } from '@/lib/creditBalanceFilter'
import { amountInputError, dollarsToWholeCents } from '@/lib/priceInput'
import { CURRENCIES as GEO_CURRENCIES } from '@/lib/geo'
import { useCustomerCurrency } from '@/hooks/useCustomerCurrency'
import { CustomerCombobox } from '@/components/CustomerCombobox'
import { SellCreditDialog } from '@/components/SellCreditDialog'
import { creditExpiryLabel, startOfNextDayInTZ } from '@/lib/dates'
import type { Customer, CreditBalance } from '@/lib/api'
import { applyApiError } from '@/lib/formErrors'
import { downloadCSV } from '@/lib/csv'
import { useNowFor } from '@/hooks/useNow'
import { useTenantTimezone } from '@/hooks/useTenantTimezone'
import { pickerDays } from '@/lib/datePickerDays'
import { useSortable, type SortDir } from '@/hooks/useSortable'
import { useUrlState } from '@/hooks/useUrlState'
import { cn } from '@/lib/utils'
import { InitialsAvatar } from '@/components/InitialsAvatar'
import { DatePicker } from '@/components/ui/date-picker'
import { Checkbox } from '@/components/ui/checkbox'
import {
  Select, SelectContent, SelectItem, SelectTrigger, SelectValue,
} from '@/components/ui/select'

import { Button } from '@/components/ui/button'
import { LoadError } from '@/components/LoadError'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Badge } from '@/components/ui/badge'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import {
  Dialog,
  DialogContent,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from '@/components/ui/alert-dialog'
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
import {
  Form,
  FormControl,
  FormDescription,
  FormField,
  FormItem,
  FormLabel,
  FormMessage,
} from '@/components/ui/form'
import { TableSkeleton } from '@/components/ui/TableSkeleton'

import { Plus, Minus, Download, ChevronRight, ArrowLeft, Loader2, ArrowUpDown, ArrowUp, ArrowDown, Coins } from 'lucide-react'
import { EmptyState } from '@/components/EmptyState'

const creditSchema = z.object({
  // Read exactly or refused: parseFloat read "9,50" as 9 and rounded
  // "10.005" to 10.01.
  amount: z.string().superRefine((v, ctx) => {
    const cents = dollarsToWholeCents(v)
    if (cents === null) ctx.addIssue({ code: 'custom', message: amountInputError(v, '50.00', true) })
    else if (cents < 1) ctx.addIssue({ code: 'custom', message: 'Must be at least 0.01' })
  }),
  description: z.string().min(1, 'Description is required'),
  expiresAt: z.string(),
  // ADR-078: free/marketing credits — drained before paid credits.
  promotional: z.boolean(),
})

type CreditFormData = z.infer<typeof creditSchema>

const ENTRY_TYPES = ['All', 'grant', 'usage', 'adjustment'] as const

// Human labels for ledger entry types — 'usage' as a bare badge is
// ambiguous (a usage event? a deduction?); spell it out.
const ENTRY_TYPE_LABELS: Record<string, string> = {
  grant: 'Grant',
  usage: 'Deduction',
  adjustment: 'Adjustment',
  expiry: 'Expiry',
}
const entryTypeLabel = (t: string): string => ENTRY_TYPE_LABELS[t] ?? t

// The expiry worker writes "Expired grant <ledger-id>" descriptions. The
// stored text is display-only: since migration 0127 the backend's
// exactly-once expiry rides a consumed-vs-amount row-lock gate, not the
// old description-LIKE dedup. Display-side we render the human phrase and
// demote the machine id to subtext.
const EXPIRED_GRANT_RE = /^Expired grant (hc_ccl_\w+)$/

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

function entryTypeVariant(type: string): 'default' | 'secondary' | 'destructive' | 'outline' {
  switch (type) {
    case 'grant': return 'default'
    case 'usage': return 'secondary'
    case 'adjustment': return 'outline'
    default: return 'outline'
  }
}

export default function CreditsPage() {
  usePageTitle('Credit')
  const queryClient = useQueryClient()
  const ledgerPageSize = 25

  // Modals
  const [showGrant, setShowGrant] = useState(false)
  const [showDeduct, setShowDeduct] = useState(false)
  const [showSell, setShowSell] = useState(false)
  const [modalCustomerId, setModalCustomerId] = useState('')

  const [urlState, setUrlState] = useUrlState({
    customer: '',
    entryType: 'All',
    page: '1',
    sort: 'created_at',
    dir: 'desc',
    balance: '',
  })
  const balanceFilter = creditBalanceFilter(urlState.balance)
  const selectedCustomerId = urlState.customer || null
  const entryTypeFilter = urlState.entryType
  const ledgerPage = Math.max(1, parseInt(urlState.page) || 1)

  // Page-level data: balances + customers. Two parallel queries
  // instead of one Promise.all so each section paints independently
  // when ready. RQ dedupes + caches across remounts and provides the
  // loading/error states the JSX consumes below.
  const balancesQuery = useQuery({
    queryKey: ['credits', 'balances'],
    queryFn: () => api.listBalances(),
  })
  // Fetch ONLY the customers referenced by balances (ids=): the old
  // bare 50-row page meant a customer with credits past the 50th row
  // vanished from this table entirely — outstanding balance invisible.
  const balanceCustomerIds = useMemo(
    () => Array.from(new Set((balancesQuery.data?.data ?? []).map(b => b.customer_id))),
    [balancesQuery.data],
  )
  const customersQuery = useQuery({
    queryKey: ['credits', 'customers', balanceCustomerIds],
    queryFn: () =>
      api.listCustomersByIds(balanceCustomerIds),
    enabled: !balancesQuery.isLoading,
  })
  // The table's rows under ?balance= (out or low). The page total and the
  // customer detail keep reading every balance.
  const filteredQuery = useQuery({
    queryKey: ['credits', 'balances', balanceFilter],
    queryFn: () => api.listBalances(balanceFilter),
    enabled: !!balanceFilter,
  })
  const balances = balancesQuery.data?.data ?? []
  const customers = customersQuery.data?.data ?? []
  const loading = balancesQuery.isLoading || customersQuery.isLoading || filteredQuery.isLoading
  const firstErr = balancesQuery.error ?? customersQuery.error ?? filteredQuery.error
  const error = firstErr instanceof Error ? firstErr.message : (firstErr ? 'Failed to load credits' : null)
  const loadData = () => {
    invalidateMoneySurfaces(queryClient)
  }

  // Per-customer ledger query — keyed by (customer, sort, dir) so
  // changing the sort triggers a refetch and the URL state survives
  // back-button navigation. Disabled when no customer is selected.
  const ledgerQuery = useQuery({
    queryKey: ['credits', 'ledger', urlState.customer, urlState.sort, urlState.dir, urlState.entryType, urlState.page],
    queryFn: () => api.listLedger(urlState.customer, {
      sort: urlState.sort,
      dir: urlState.dir,
      // Server-side page + filter: the store caps every response (50
      // default / 100 max), so client-side slicing presented a capped
      // fetch as the complete ledger — pagination, the type filter, and
      // the CSV all lied past 50 rows.
      limit: ledgerPageSize,
      offset: (Math.max(1, parseInt(urlState.page) || 1) - 1) * ledgerPageSize,
      ...(urlState.entryType !== 'All' ? { entry_type: urlState.entryType } : {}),
    }),
    enabled: !!urlState.customer,
  })
  const ledger = ledgerQuery.data?.data ?? []
  const ledgerTotal = ledgerQuery.data?.total ?? 0
  const ledgerLoading = ledgerQuery.isLoading && !!urlState.customer
  const loadLedger = (customerId: string) => {
    void queryClient.invalidateQueries({ queryKey: ['credits', 'ledger', customerId] })
  }

  const customerMap = useMemo(() => {
    const m: Record<string, Customer> = {}
    customers.forEach(c => { m[c.id] = c })
    return m
  }, [customers])

  const openCustomerDetail = (customerId: string) => {
    setUrlState({ customer: customerId, entryType: 'All', page: '1' })
  }

  const closeDetail = () => {
    setUrlState({ customer: '' })
  }

  // One balance row per customer and currency (ADR-129): the page total is
  // one figure per currency, never one sum. With nothing left in any
  // currency, the zero has no currency of its own, so it is bare.
  const totalOutstanding = amountsByCurrencyText(sumByCurrency(balances.map(b => ({ currency: b.currency, amount_cents: b.balance_cents }))))
    ?? formatCentsBare(0)
  // The selected customer's balances, one per currency, ordered by currency.
  const selectedBalances = balances
    .filter(b => b.customer_id === selectedCustomerId)
    .sort((a, b) => a.currency.localeCompare(b.currency))
  // Read by id: a customer with no credit yet is not in the balances list,
  // and is who an operator opens here to sell credit to.
  const selectedCustomerQuery = useQuery({
    queryKey: ['customer', selectedCustomerId],
    queryFn: () => api.getCustomer(selectedCustomerId!),
    enabled: !!selectedCustomerId,
  })
  const selectedCustomer = selectedCustomerQuery.data ?? null

  // entry-type filtering happens SERVER-SIDE now (query param above);
  // the fetched page is already the filtered page.
  const filteredLedger = ledger

  const ledgerSortKey = urlState.sort
  const ledgerSortDir = urlState.dir as SortDir
  // Server-side sort: useSortable only owns the click-handler /
  // direction-flip / URL-state semantics. The data is rendered as
  // returned by the server (filtered and paginated server-side too).
  const { onSort: onLedgerSort } = useSortable(
    filteredLedger,
    ledgerSortKey,
    ledgerSortDir,
    (key, dir) => setUrlState({ sort: key, dir }),
  )
  const sortedLedger = filteredLedger

  const ledgerTotalPages = Math.ceil(ledgerTotal / ledgerPageSize)
  const ledgerCurrentPage = Math.min(ledgerPage, ledgerTotalPages || 1)
  // Server-paginated: the fetched slice IS the page.
  const ledgerPaginated = sortedLedger

  // ---- Detail View ----
  if (selectedCustomerId) {
    return (
      <>
        {/* Header with back, customer info, balance, and actions */}
        <div className="flex flex-wrap items-start gap-3 mb-6">
          <Button variant="ghost" size="sm" onClick={closeDetail} className="mt-1">
            <ArrowLeft size={18} />
          </Button>
          <div className="flex-1 min-w-48">
            <div className="flex items-center gap-3">
              <h1 className="text-2xl font-semibold text-foreground">
                {selectedCustomer?.display_name || 'Customer'}
              </h1>
              <Link to={`/customers/${selectedCustomerId}`} className="text-xs text-primary hover:underline">
                View customer
              </Link>
            </div>
            <p className="text-sm text-muted-foreground mt-0.5">Credit balance</p>
            {selectedBalances.length === 0 ? (
              // No ledger row yet: no currency either, so the zero is bare.
              <p className="text-3xl font-semibold mt-1 text-muted-foreground">{formatCentsBare(0)}</p>
            ) : (
              // One figure per currency: credit pays only invoices in its own
              // currency and is never converted.
              <div className="flex flex-wrap items-baseline gap-x-6 gap-y-1 mt-1">
                {selectedBalances.map(b => (
                  <p key={b.currency} className={cn('text-3xl font-semibold tabular-nums', b.balance_cents > 0 ? 'text-success-foreground' : 'text-muted-foreground')}>
                    {formatCents(b.balance_cents, b.currency)}
                  </p>
                ))}
              </div>
            )}
          </div>
          <div className="flex items-center gap-2 mt-1">
            <Button size="sm" onClick={() => { setModalCustomerId(selectedCustomerId); setShowSell(true) }}>
              <Coins size={16} className="mr-2" /> Sell credit
            </Button>
            <Button variant="outline" size="sm" onClick={() => { setModalCustomerId(selectedCustomerId); setShowGrant(true) }}>
              <Plus size={16} className="mr-2" /> Grant
            </Button>
            <Button variant="outline" size="sm" onClick={() => { setModalCustomerId(selectedCustomerId); setShowDeduct(true) }}>
              <Minus size={16} className="mr-2" /> Deduct
            </Button>
          </div>
        </div>

        {/* Transaction history */}
        <Card>
          <CardHeader className="flex flex-row flex-wrap items-center justify-between gap-2 pb-3">
            <CardTitle className="text-sm">
              <span className="inline-flex items-center gap-2">
                Transaction history
              </span>
            </CardTitle>
            <div className="flex items-center gap-2">
              <select
                value={entryTypeFilter}
                onChange={e => setUrlState({ entryType: e.target.value, page: '1' })}
                className="flex h-8 rounded-md border border-input bg-transparent px-3 py-1 text-sm shadow-xs transition-colors focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring"
              >
                {ENTRY_TYPES.map(t => (
                  <option key={t} value={t}>{t === 'All' ? 'All types' : entryTypeLabel(t)}</option>
                ))}
              </select>
              {ledger.length > 0 && (
                <Button variant="outline" size="sm" onClick={() => {
                  // Complete export: page through the FULL filtered ledger
                  // (store caps each response at 100) — pre-fix this
                  // exported the visible capped slice of an immutable
                  // money ledger as if it were everything.
                  void (async () => {
                    const all: typeof ledger = []
                    const pageSize = 100
                    for (let offset = 0; ; offset += pageSize) {
                      const res = await api.listLedger(urlState.customer, {
                        sort: urlState.sort,
                        dir: urlState.dir,
                        limit: pageSize,
                        offset,
                        ...(urlState.entryType !== 'All' ? { entry_type: urlState.entryType } : {}),
                      })
                      all.push(...res.data)
                      if (res.data.length < pageSize || all.length >= res.total) break
                    }
                    const rows = all.map(e => [
                      formatDateTime(e.created_at),
                      e.entry_type,
                      e.description,
                      (e.amount_cents / 100).toFixed(2),
                      (e.balance_after / 100).toFixed(2),
                      e.currency,
                      e.invoice_id || '',
                    ])
                    downloadCSV(`credits-${selectedCustomer?.external_id || 'customer'}.csv`,
                      ['Date', 'Type', 'Description', 'Amount', 'Balance', 'Currency', 'Invoice ID'], rows)
                  })()
                }}>
                  <Download size={14} className="mr-1" /> CSV
                </Button>
              )}
            </div>
          </CardHeader>
          <CardContent className="p-0">
            {ledgerLoading ? (
              <TableSkeleton columns={5} />
            ) : filteredLedger.length === 0 ? (
              <div className="px-6 py-12 text-center">
                <p className="text-sm font-medium text-foreground">No transactions{entryTypeFilter !== 'All' ? ` of type "${entryTypeFilter}"` : ''}</p>
                <p className="text-sm text-muted-foreground mt-1">Sell or grant credit to get started</p>
              </div>
            ) : (
              <>
                <Table>
                  <TableHeader>
                    <TableRow>
                      <SortableHead label="Date" sortKey="created_at" activeSortKey={ledgerSortKey} sortDir={ledgerSortDir} onSort={onLedgerSort} />
                      <SortableHead label="Type" sortKey="entry_type" activeSortKey={ledgerSortKey} sortDir={ledgerSortDir} onSort={onLedgerSort} />
                      <TableHead className="text-xs font-medium">Description</TableHead>
                      <SortableHead label="Amount" sortKey="amount_cents" activeSortKey={ledgerSortKey} sortDir={ledgerSortDir} onSort={onLedgerSort} className="text-right" />
                      <TableHead className="text-xs font-medium text-right">Balance</TableHead>
                    </TableRow>
                  </TableHeader>
                  <TableBody>
                    {ledgerPaginated.map(entry => (
                      <TableRow key={entry.id}>
                        <TableCell className="text-sm text-muted-foreground whitespace-nowrap" title={formatDateTime(entry.created_at)}>{formatDate(entry.created_at)}</TableCell>
                        <TableCell>
                          <span className="inline-flex items-center gap-1.5">
                            <Badge variant={entryTypeVariant(entry.entry_type)}>{entryTypeLabel(entry.entry_type)}</Badge>
                            {entry.grant_kind === 'commit' && <Badge variant="outline">Bought</Badge>}
                            {entry.grant_kind === 'promotional' && <Badge variant="secondary">Promo</Badge>}
                          </span>
                        </TableCell>
                        <TableCell className="text-sm text-foreground">
                          {(() => {
                            const expired = entry.description?.match(EXPIRED_GRANT_RE)
                            const text = expired ? 'Grant expired' : (entry.description || '—')
                            return (
                              <>
                                {entry.invoice_id ? (
                                  <Link to={`/invoices/${entry.invoice_id}`} className="text-primary hover:underline">
                                    {text}
                                  </Link>
                                ) : (
                                  text
                                )}
                                {expired && (
                                  <span className="block text-xs text-muted-foreground font-mono mt-0.5" title={expired[1]}>
                                    {expired[1].slice(0, 18)}…
                                  </span>
                                )}
                                {entry.expires_at && !expired && (
                                  <span className="block text-xs text-muted-foreground mt-0.5">
                                    {creditExpiryLabel(entry.expires_at)}
                                  </span>
                                )}
                              </>
                            )
                          })()}
                        </TableCell>
                        <TableCell className={cn('text-right tabular-nums font-mono text-sm', entry.amount_cents >= 0 ? 'text-success-foreground' : 'text-destructive')}>
                          {entry.amount_cents >= 0 ? '+' : ''}{formatCents(entry.amount_cents, entry.currency)}
                        </TableCell>
                        {/* The balance in this entry's own currency. */}
                        <TableCell className="text-right tabular-nums font-mono text-sm">{formatCents(entry.balance_after, entry.currency)}</TableCell>
                      </TableRow>
                    ))}
                  </TableBody>
                </Table>

                {/* Pagination */}
                {ledgerTotalPages > 1 && (
                  <div className="border-t border-border px-4 py-3 flex items-center justify-between">
                    <p className="text-xs text-muted-foreground lg:shrink-0 lg:whitespace-nowrap">
                      Showing {(ledgerCurrentPage - 1) * ledgerPageSize + 1}
                      {'\u2013'}
                      {(ledgerCurrentPage - 1) * ledgerPageSize + ledgerPaginated.length} of {ledgerTotal}
                    </p>
                    <Pagination>
                      <PaginationContent>
                        <PaginationItem>
                          <PaginationPrevious
                            onClick={() => setUrlState({ page: String(Math.max(1, ledgerCurrentPage - 1)) })}
                            className={cn(ledgerCurrentPage <= 1 && 'pointer-events-none opacity-50')}
                          />
                        </PaginationItem>
                        {Array.from({ length: Math.min(ledgerTotalPages, 5) }, (_, i) => {
                          let pageNum: number
                          if (ledgerTotalPages <= 5) {
                            pageNum = i + 1
                          } else if (ledgerCurrentPage <= 3) {
                            pageNum = i + 1
                          } else if (ledgerCurrentPage >= ledgerTotalPages - 2) {
                            pageNum = ledgerTotalPages - 4 + i
                          } else {
                            pageNum = ledgerCurrentPage - 2 + i
                          }
                          return (
                            <PaginationItem key={pageNum}>
                              <PaginationLink
                                onClick={() => setUrlState({ page: String(pageNum) })}
                                isActive={ledgerCurrentPage === pageNum}
                              >
                                {pageNum}
                              </PaginationLink>
                            </PaginationItem>
                          )
                        })}
                        <PaginationItem>
                          <PaginationNext
                            onClick={() => setUrlState({ page: String(Math.min(ledgerTotalPages, ledgerCurrentPage + 1)) })}
                            className={cn(ledgerCurrentPage >= ledgerTotalPages && 'pointer-events-none opacity-50')}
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

        {showGrant && (
          <CreditDialog mode="grant" customerId={modalCustomerId}
            customerName={customerMap[modalCustomerId]?.display_name || ''}
            open={showGrant}
            onOpenChange={(open) => { if (!open) setShowGrant(false) }}
            onDone={() => { setShowGrant(false); loadLedger(selectedCustomerId); loadData(); toast.success('Credit granted') }} />
        )}
        {showDeduct && (
          <CreditDialog mode="deduct" customerId={modalCustomerId}
            customerName={customerMap[modalCustomerId]?.display_name || ''}
            open={showDeduct}
            onOpenChange={(open) => { if (!open) setShowDeduct(false) }}
            onDone={() => { setShowDeduct(false); loadLedger(selectedCustomerId); loadData(); toast.success('Credit deducted') }} />
        )}
        {showSell && (
          <SellCreditDialog customerId={modalCustomerId} open={showSell} onOpenChange={setShowSell} />
        )}
      </>
    )
  }

  // ---- List View ----
  // One row per customer and currency: a customer with credit in two
  // currencies has two rows, each in its own currency.
  const rowsOf = (list: CreditBalance[]): { customer: Customer; balance: CreditBalance }[] => list
    .filter(b => customerMap[b.customer_id])
    .map(b => ({ customer: customerMap[b.customer_id], balance: b }))
    .sort((a, b) => b.balance.balance_cents - a.balance.balance_cents
      || a.customer.display_name.localeCompare(b.customer.display_name)
      || a.balance.currency.localeCompare(b.balance.currency))
  const creditRows = rowsOf(balances)
  const customersWithCredits = new Set(creditRows.map(r => r.customer.id))
  const tableRows = balanceFilter ? rowsOf(filteredQuery.data?.data ?? []) : creditRows

  return (
    <>
      <div className="flex flex-wrap justify-between items-center gap-3">
        <div className="min-w-0 flex-1 basis-72">
          <h1 className="text-2xl font-semibold text-foreground">Credit</h1>
          <p className="text-sm text-muted-foreground mt-1">
            Each customer's balance, before invoices waiting for credit and usage not invoiced yet. Hardcount uses it to pay their invoices in the same currency before charging their card{customersWithCredits.size > 0 ? ` · ${totalOutstanding} across ${customersWithCredits.size} customer${customersWithCredits.size !== 1 ? 's' : ''}` : ''}
          </p>
        </div>
        {customersWithCredits.size > 0 && (
          <div className="flex items-center gap-2">
            <Button size="sm" onClick={() => { setModalCustomerId(''); setShowSell(true) }}>
              <Coins size={16} className="mr-2" /> Sell credit
            </Button>
            <Button variant="outline" size="sm" onClick={() => { setModalCustomerId(''); setShowGrant(true) }}>
              <Plus size={16} className="mr-2" /> Grant credit
            </Button>
          </div>
        )}
      </div>

      {balanceFilter && (
        <div className="mt-4 flex">
          <Badge variant="secondary" className="gap-1">
            {creditBalanceFilterLabels(balanceFilter).chip}
            <button
              type="button"
              onClick={() => setUrlState({ balance: '' })}
              className="ml-0.5 hover:text-foreground"
              aria-label="Clear balance filter"
            >
              ×
            </button>
          </Badge>
        </div>
      )}

      {/* Customer balances table */}
      <Card className={balanceFilter ? 'mt-4' : 'mt-6'}>
        <CardContent className="p-0">
          {error ? (
            <LoadError what="credits" error={firstErr} onRetry={loadData} />
          ) : loading ? (
            <TableSkeleton columns={3} widths={['60%', '30%', '20%']} />
          ) : creditRows.length === 0 ? (
            <EmptyState
              icon={Coins}
              title="No credit activity"
              description="Sell a customer credit they pay for up front, or grant credit with no payment, such as goodwill."
              action={{
                label: 'Sell credit',
                icon: Coins,
                onClick: () => { setModalCustomerId(''); setShowSell(true) },
              }}
              secondaryAction={{
                label: 'Grant credit',
                icon: Plus,
                onClick: () => { setModalCustomerId(''); setShowGrant(true) },
              }}
            />
          ) : balanceFilter && tableRows.length === 0 ? (
            <p className="px-5 py-8 text-center text-sm text-muted-foreground">
              {creditBalanceFilterLabels(balanceFilter).empty}
            </p>
          ) : (
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead className="text-xs font-medium">Customer</TableHead>
                  <TableHead className="text-xs font-medium text-right">Balance</TableHead>
                  <TableHead className="text-xs font-medium text-right"></TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {tableRows.map(({ customer, balance }) => (
                  <TableRow
                    key={`${customer.id}:${balance.currency}`}
                    className="cursor-pointer hover:bg-muted/50 transition-colors"
                    onClick={() => openCustomerDetail(customer.id)}
                  >
                    <TableCell>
                      <div className="flex items-center gap-2.5">
                        <InitialsAvatar name={customer.display_name} />
                        <div>
                          <Link
                            to={`/customers/${customer.id}`}
                            onClick={e => e.stopPropagation()}
                            className="text-sm font-medium text-foreground hover:text-primary"
                          >
                            {customer.display_name}
                          </Link>
                          <p className="text-xs text-muted-foreground">{customer.external_id}</p>
                        </div>
                      </div>
                    </TableCell>
                    <TableCell className={cn('text-right tabular-nums font-mono text-sm',
                      balance.balance_cents > 0 ? 'text-success-foreground' : balance.balance_cents === 0 ? 'text-muted-foreground' : 'text-destructive'
                    )}>
                      {formatCents(balance.balance_cents, balance.currency)}
                    </TableCell>
                    <TableCell className="text-right">
                      <ChevronRight size={16} className="text-muted-foreground inline" />
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          )}
        </CardContent>
      </Card>

      {showGrant && (
        <CreditDialog mode="grant" customerId={modalCustomerId} customers={customers}
          customerName={customerMap[modalCustomerId]?.display_name || ''}
          open={showGrant}
          onOpenChange={(open) => { if (!open) setShowGrant(false) }}
          onDone={() => { setShowGrant(false); loadData(); toast.success('Credit granted') }} />
      )}
      {showSell && (
        <SellCreditDialog customerId={modalCustomerId} open={showSell} onOpenChange={setShowSell} />
      )}
    </>
  )
}

// ---- Grant / Deduct Dialog ----

// Exported for the customer page's Credits section (Grant credit there).
// currency: the customer's billing currency when the caller knows it;
// otherwise the dialog resolves it for the picked customer. A grant defaults
// to it; a deduction offers only the currencies the customer holds credit in.
// Credit pays only invoices in its own currency (ADR-129).
export function CreditDialog({ mode, customerId, customerName, customers, currency, open, onOpenChange, onDone }: {
  mode: 'grant' | 'deduct'
  customerId: string
  customerName: string
  customers?: Customer[]
  currency?: string
  open: boolean
  onOpenChange: (open: boolean) => void
  onDone: () => void
}) {
  const [selectedCustomer, setSelectedCustomer] = useState(customerId)
  const [customerError, setCustomerError] = useState('')
  const [showConfirm, setShowConfirm] = useState(false)

  const isDeduct = mode === 'deduct'

  const form = useForm<CreditFormData>({
    resolver: zodResolver(creditSchema),
    defaultValues: { amount: '', description: '', expiresAt: '', promotional: false },
  })

  // The expiry picker's first day is the selected customer's today. Until a
  // customer is picked and its now is known, the picker is disabled.
  // `customers` above holds only customers who already have a balance (the
  // page's table), and the dialog can grant to any customer, so a customer
  // not in it is read through the combobox's own by-id query, under its key,
  // which React Query serves from cache.
  const selectedInBalances = customers?.find(c => c.id === selectedCustomer)
  const { data: pickedCustomerData } = useQuery({
    queryKey: ['customers-picker-selected', selectedCustomer],
    queryFn: () => api.listCustomers(`ids=${selectedCustomer}&limit=1`),
    enabled: !!selectedCustomer && !selectedInBalances,
    staleTime: 60_000,
  })
  const activeCustomer = selectedInBalances ?? pickedCustomerData?.data?.[0]
  const now = useNowFor(activeCustomer)
  // "Valid through" is a day of the account's zone, and is sent as the
  // midnight that ends it there.
  const tz = useTenantTimezone()

  // One idempotency key per dialog OPEN. Retries on transient failure
  // (network, 5xx) replay through the API's Idempotency middleware and
  // converge on the same ledger entry — no double-grant / double-deduct.
  // The key resets on dialog close (component unmounts) so a fresh open
  // can submit a new entry against the same customer.
  const [idemKey] = useState(() => crypto.randomUUID())

  const effectiveCustomerId = selectedCustomer || customerId
  // The customer's billing currency: the caller's when it knows it, else the
  // picked customer's (lib/customerCurrency). Undefined with no customer
  // picked, or while a read is loading or never loaded.
  const currencyRead = useCustomerCurrency(effectiveCustomerId || undefined)
  const customerCurrency = effectiveCustomerId ? (currency ?? currencyRead.currency?.currency) : undefined
  // A deduction draws on the credit in one currency, so it offers only the
  // currencies with a positive balance. Same key as the customer page's
  // balance, so the read is shared.
  const balancesQuery = useQuery({
    queryKey: ['customer-balance', effectiveCustomerId],
    queryFn: () => api.getBalance(effectiveCustomerId),
    enabled: isDeduct && !!effectiveCustomerId,
  })
  const deductable = (balancesQuery.data?.data ?? [])
    .filter(b => b.balance_cents > 0)
    .sort((a, b) => a.currency.localeCompare(b.currency))
  const [pickedCurrency, setPickedCurrency] = useState<string>()
  // The currency the credit is written in, the Amount field is labeled with
  // and the confirm names. A grant defaults to the customer's currency; a
  // deduction to it when it has credit, else the first currency that does.
  const dialogCurrency = isDeduct
    ? (deductable.find(b => b.currency === pickedCurrency)
      ?? deductable.find(b => b.currency === customerCurrency)
      ?? deductable[0])?.currency
    : (pickedCurrency ?? customerCurrency)
  const [currencyError, setCurrencyError] = useState('')
  // A grant waits for its currency: the customer's, once the reads behind it
  // have loaded, or one the operator picks. Under the picker, the dialog says
  // it is loading, or that a read failed, so the disabled button has a reason.
  const grantWaitsForCurrency = !isDeduct && !!effectiveCustomerId && !dialogCurrency
  // The confirm step names the customer; with the server-searched picker
  // there's no local list to look it up in, so fetch the picked one.
  const { data: pickedData } = useQuery({
    queryKey: ['credit-dialog-picked', effectiveCustomerId],
    queryFn: () => api.listCustomers(`ids=${effectiveCustomerId}&limit=1`),
    enabled: !!effectiveCustomerId && !customerName,
    staleTime: 30_000,
  })
  const effectiveCustomerName =
    customers?.find(c => c.id === effectiveCustomerId)?.display_name ||
    pickedData?.data?.[0]?.display_name ||
    customerName

  const saveMutation = useMutation({
    mutationFn: async () => {
      // The schema refused anything this cannot read, so it is never null here.
      const amountCents = dollarsToWholeCents(form.getValues('amount')) ?? 0
      const description = form.getValues('description')
      const expiresAt = form.getValues('expiresAt')
      if (isDeduct) {
        return api.adjustCredits({
          customer_id: effectiveCustomerId,
          currency: dialogCurrency!,
          amount_cents: -amountCents,
          description,
        }, idemKey)
      } else {
        return api.grantCredits({
          customer_id: effectiveCustomerId,
          currency: dialogCurrency!,
          amount_cents: amountCents,
          description,
          ...(expiresAt ? { expires_at: startOfNextDayInTZ(expiresAt, tz) } : {}),
          ...(form.getValues('promotional') ? { grant_kind: 'promotional' as const } : {}),
        }, idemKey)
      }
    },
    onSuccess: () => {
      form.reset()
      onDone()
    },
    onError: (err) => {
      applyApiError(form, err, {
        amount_cents: 'amount',
        description: 'description',
        expires_at: 'expiresAt',
      })
    },
  })

  const onFormSubmit = form.handleSubmit(() => {
    if (!effectiveCustomerId) { setCustomerError('Select a customer'); return }
    setCustomerError('')
    if (!dialogCurrency) { setCurrencyError(isDeduct ? 'This customer has no credit to deduct' : 'Select a currency'); return }
    setCurrencyError('')
    setShowConfirm(true)
  })

  const handleConfirm = () => {
    setShowConfirm(false)
    saveMutation.mutate()
  }

  // The confirm restates exactly the cents the submit sends, in the same
  // currency the Amount field is labeled with.
  const confirmCents = dollarsToWholeCents(form.watch('amount')) ?? 0

  return (
    <>
      <Dialog open={open} onOpenChange={(o) => {
        onOpenChange(o)
        if (!o) { form.reset(); setCustomerError('') }
      }}>
        <DialogContent className="sm:max-w-md">
          <DialogHeader>
            <DialogTitle>{isDeduct ? 'Deduct credit' : 'Grant credit'}</DialogTitle>
          </DialogHeader>
          {!isDeduct && (
            <p className="text-sm text-muted-foreground">
              Credit with no payment: goodwill, a balance brought over, or a correction. To charge for credit, use Sell credit.
            </p>
          )}
          <Form {...form}>
            <form onSubmit={onFormSubmit} noValidate className="space-y-4">
              {!customerId && (
                <div>
                  <Label className="text-sm font-medium">Customer</Label>
                  {/* Server-searched (P11): the old select listed only the
                      first 50 customers — credits ungrantable to the rest. */}
                  <div className="mt-2">
                    <CustomerCombobox
                      value={selectedCustomer}
                      onChange={(v) => { setSelectedCustomer(v); setCustomerError(''); setPickedCurrency(undefined); setCurrencyError('') }}
                      placeholder="Search customers..."
                    />
                  </div>
                  {customerError && <p className="text-destructive text-sm mt-1">{customerError}</p>}
                </div>
              )}
              {customerId && (
                <div className="bg-muted rounded-lg px-4 py-3">
                  <p className="text-sm text-muted-foreground">Customer</p>
                  <p className="text-sm font-medium text-foreground mt-0.5">{effectiveCustomerName}</p>
                </div>
              )}

              <div className="space-y-2">
                <Label htmlFor="credit-currency">Currency</Label>
                {isDeduct && effectiveCustomerId && !balancesQuery.isLoading && deductable.length === 0 ? (
                  <p className="text-sm text-muted-foreground">
                    {balancesQuery.isError ? "Couldn't load this customer's balances." : 'This customer has no credit to deduct.'}
                  </p>
                ) : (
                  <Select
                    items={isDeduct
                      ? deductable.map(b => ({ value: b.currency, label: `${b.currency} — ${formatCents(b.balance_cents, b.currency)} available` }))
                      : GEO_CURRENCIES.map(c => ({ value: c.code, label: `${c.symbol} ${c.code} — ${c.label}` }))}
                    value={dialogCurrency ?? null}
                    onValueChange={(v) => { if (v) { setPickedCurrency(v); setCurrencyError('') } }}
                  >
                    <SelectTrigger id="credit-currency" className="w-full">
                      <SelectValue placeholder="Select currency..." />
                    </SelectTrigger>
                    <SelectContent>
                      {isDeduct
                        ? deductable.map(b => (
                          <SelectItem key={b.currency} value={b.currency}>
                            {b.currency} — {formatCents(b.balance_cents, b.currency)} available
                          </SelectItem>
                        ))
                        : GEO_CURRENCIES.map(c => (
                          <SelectItem key={c.code} value={c.code}>
                            {c.symbol} {c.code} — {c.label}
                          </SelectItem>
                        ))}
                    </SelectContent>
                  </Select>
                )}
                <p className="text-xs text-muted-foreground">
                  {isDeduct
                    ? 'Removed from the balance in this currency only.'
                    : "Pays only this customer's invoices in this currency. It is never converted."}
                </p>
                {grantWaitsForCurrency && (currencyRead.failure ? (
                  <LoadError what="this customer's currency" error={currencyRead.failure.error}
                    onRetry={currencyRead.failure.retry} className="py-3">
                    You can also pick a currency above.
                  </LoadError>
                ) : (
                  <p className="text-sm text-muted-foreground">Loading this customer's currency…</p>
                ))}
                {currencyError && <p className="text-destructive text-sm">{currencyError}</p>}
              </div>

              <FormField
                control={form.control}
                name="amount"
                render={({ field }) => (
                  <FormItem>
                    <FormLabel>Amount{dialogCurrency ? ` (${getCurrencySymbol(dialogCurrency).trim()})` : ''}</FormLabel>
                    <FormControl>
                      <Input type="text" inputMode="decimal" placeholder="50.00" {...field} />
                    </FormControl>
                    <FormDescription>
                      {isDeduct ? "Removed from the customer's prepaid balance" : "Added to the customer's prepaid balance"}
                    </FormDescription>
                    <FormMessage />
                  </FormItem>
                )}
              />

              <FormField
                control={form.control}
                name="description"
                render={({ field }) => (
                  <FormItem>
                    <FormLabel>Description</FormLabel>
                    <FormControl>
                      <Input
                        placeholder={isDeduct ? 'e.g. Billing correction, clawback' : 'e.g. Welcome credit, compensation'}
                        maxLength={500}
                        {...field}
                      />
                    </FormControl>
                    <FormMessage />
                  </FormItem>
                )}
              />

              {!isDeduct && (
                <FormField
                  control={form.control}
                  name="expiresAt"
                  render={({ field }) => (
                    <FormItem>
                      <FormLabel>Valid through</FormLabel>
                      {/* Today is the first day: valid through today ends
                          at tonight's midnight, still ahead. */}
                      <DatePicker
                        value={field.value}
                        onChange={field.onChange}
                        placeholder="Never expires"
                        timeZone={tz}
                        now={now}
                        min={now === undefined ? undefined : pickerDays(now, tz).today}
                      />
                      <FormDescription>The credits can be used until the end of this day in your account's time zone. Leave empty for credits that never expire.</FormDescription>
                    </FormItem>
                  )}
                />
              )}

              {!isDeduct && (
                <FormField
                  control={form.control}
                  name="promotional"
                  render={({ field }) => (
                    <FormItem className="flex flex-row items-start gap-3 space-y-0 rounded-md border border-border p-3">
                      <FormControl>
                        <Checkbox checked={field.value} onCheckedChange={field.onChange} />
                      </FormControl>
                      <div className="space-y-1 leading-none">
                        <FormLabel className="font-normal">Promotional credits</FormLabel>
                        <FormDescription>
                          Free marketing credit. It is used up before any other credit. Leave
                          off for goodwill, a balance brought over, or a correction.
                        </FormDescription>
                      </div>
                    </FormItem>
                  )}
                />
              )}

              <DialogFooter>
                <Button type="button" variant="outline" onClick={() => onOpenChange(false)}>
                  Cancel
                </Button>
                <Button type="submit" disabled={saveMutation.isPending || grantWaitsForCurrency || (isDeduct && !!effectiveCustomerId && !balancesQuery.isLoading && deductable.length === 0)} variant={isDeduct ? 'destructive' : 'default'}>
                  {saveMutation.isPending ? (
                    <>
                      <Loader2 size={14} className="animate-spin mr-2" />
                      Processing...
                    </>
                  ) : isDeduct ? 'Deduct credit' : 'Grant credit'}
                </Button>
              </DialogFooter>
            </form>
          </Form>
        </DialogContent>
      </Dialog>

      <AlertDialog open={showConfirm} onOpenChange={(open) => { if (!open) setShowConfirm(false) }}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>{isDeduct ? 'Confirm deduction' : 'Confirm credit grant'}</AlertDialogTitle>
            <AlertDialogDescription>
              {isDeduct ? 'Deduct' : 'Grant'} {dialogCurrency ? `${formatCents(confirmCents, dialogCurrency)} ${dialogCurrency}` : formatCentsBare(confirmCents)} {isDeduct ? 'from' : 'to'} {effectiveCustomerName}?
              {dialogCurrency && (isDeduct
                ? ` It comes off the ${dialogCurrency} balance.`
                : ` It pays only ${dialogCurrency} invoices.`)}
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>Cancel</AlertDialogCancel>
            <AlertDialogAction
              onClick={handleConfirm}
              className={cn(isDeduct && 'bg-destructive text-destructive-foreground hover:bg-destructive/90')}
            >
              {isDeduct ? 'Deduct' : 'Grant credit'}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </>
  )
}

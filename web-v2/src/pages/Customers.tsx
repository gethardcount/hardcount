import { useState, useMemo } from 'react'
import { genericStatus } from '@/lib/statusLabels'
import { StatusBadge } from '@/components/StatusBadge'
import { Badge } from '@/components/ui/badge'
import { usePageTitle } from '@/hooks/usePageTitle'
import { Link, useNavigate } from 'react-router-dom'
import { useQuery, useMutation, useQueryClient } from '@tanstack/react-query'
import { useForm } from 'react-hook-form'
import { zodResolver } from '@hookform/resolvers/zod'
import { z } from 'zod'
import { toast } from 'sonner'
import { api, formatDate } from '@/lib/api'
import type { Customer } from '@/lib/api'
import { applyApiError } from '@/lib/formErrors'
import { downloadServerCSV } from '@/lib/csv'
import { useSortable, type SortDir } from '@/hooks/useSortable'
import { useUrlState } from '@/hooks/useUrlState'
import { useDebouncedValue } from '@/hooks/useDebouncedValue'
import { cn } from '@/lib/utils'
import { InitialsAvatar } from '@/components/InitialsAvatar'

import { Button } from '@/components/ui/button'
import { LoadError } from '@/components/LoadError'
import { Input } from '@/components/ui/input'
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

import { Plus, Search, Download, Loader2, ArrowUpDown, ArrowUp, ArrowDown, Users } from 'lucide-react'
import { EmptyState } from '@/components/EmptyState'

const createCustomerSchema = z.object({
  external_id: z.string().min(1, 'External ID is required').regex(/^[a-zA-Z0-9_-]+$/, 'Only letters, numbers, hyphens, and underscores allowed'),
  display_name: z.string().min(1, 'Display name is required'),
  email: z.string().email('Invalid email address').optional().or(z.literal('')),
  // '' is the mode's default plan, or no plan when the mode has none: the
  // API's answer to a create that names no plan.
  plan_id: z.string(),
})

type CreateCustomerData = z.infer<typeof createCustomerSchema>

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

export default function CustomersPage() {
  usePageTitle('Customers')
  const [showCreate, setShowCreate] = useState(false)
  const [urlState, setUrlState] = useUrlState({
    search: '',
    status: '',
    // 'none': the customers with no plan, the list Home's count opens.
    plan: '',
    // 'failing': the customers whose billing is failing, from Home too.
    billing: '',
    page: '1',
    sort: 'created_at',
    dir: 'desc',
  })
  const { search, status: filterStatus, plan: filterPlan, billing: filterBilling, sort: sortKey } = urlState
  const sortDir = urlState.dir as SortDir
  const page = Math.max(1, parseInt(urlState.page) || 1)
  const navigate = useNavigate()
  const queryClient = useQueryClient()

  const form = useForm<CreateCustomerData>({
    resolver: zodResolver(createCustomerSchema),
    defaultValues: { external_id: '', display_name: '', email: '', plan_id: '' },
  })

  // The create form's plan choice: the default plan first, then the other
  // active plans. With no default, the first choice is no plan.
  const { data: plans } = useQuery({ queryKey: ['plans'], queryFn: api.listPlans, enabled: showCreate })
  const activePlans = (plans?.data ?? []).filter(p => p.status === 'active')
  const defaultPlan = activePlans.find(p => p.default_for_new_customers)

  // Debounced server-side search: matches name / email / external ID
  // (the backend decrypts and matches the encrypted PII columns) — not
  // just the visible page, though the backend caps the scan at its
  // first 5000 rows in sort order.
  const debouncedSearch = useDebouncedValue(search.trim(), 300)

  // Server-side paginated fetch
  const queryParams = useMemo(() => {
    const params = new URLSearchParams()
    params.set('limit', String(PAGE_SIZE))
    params.set('offset', String((page - 1) * PAGE_SIZE))
    if (filterStatus) params.set('status', filterStatus)
    if (filterPlan) params.set('plan', filterPlan)
    if (filterBilling) params.set('billing', filterBilling)
    if (debouncedSearch) params.set('search', debouncedSearch)
    if (sortKey) params.set('sort', sortKey)
    if (sortDir) params.set('dir', sortDir)
    return params.toString()
  }, [page, filterStatus, filterPlan, filterBilling, debouncedSearch, sortKey, sortDir])

  const { data: customersData, isLoading: loading, error: loadErrorObj, refetch } = useQuery({
    queryKey: ['customers', queryParams],
    queryFn: () => api.listCustomers(queryParams),
    placeholderData: (prev) => prev,
  })

  const customers = customersData?.data ?? []
  const total = customersData?.total ?? 0

  const createMutation = useMutation({
    mutationFn: ({ plan_id, ...data }: CreateCustomerData) => api.createCustomer({ ...data, plan_id: plan_id || undefined }),
    onSuccess: (created) => {
      // A create on a plan also adds a subscription, and changes Home's
      // count of customers with no plan.
      for (const key of ['customers', 'subscriptions', 'plan-subscriptions', 'home-attention']) {
        queryClient.invalidateQueries({ queryKey: [key] })
      }
      toast.success(`Customer "${created.display_name}" created`)
      setShowCreate(false)
      form.reset()
      navigate(`/customers/${created.id}`)
    },
    onError: (err) => {
      applyApiError(form, err, ['external_id', 'display_name', 'email', 'plan_id'])
    },
  })

  // Search is server-side (search= query param) — rows arriving here
  // are already filtered across the full dataset, not just the page.
  //
  // Server-side sort end-to-end. Client-side re-sort would only reorder
  // the current page, breaking pagination semantics.
  const { onSort } = useSortable(
    customers,
    sortKey,
    sortDir,
    (key, dir) => setUrlState({ sort: key, dir }),
  )
  const sorted = customers

  const totalPages = Math.ceil(total / PAGE_SIZE)

  const onSubmit = form.handleSubmit((data: CreateCustomerData) => {
    createMutation.mutate(data)
  })

  // Export uses the server-side streaming endpoint so the full
  // tenant dataset is dumped (not just the page currently in view).
  // Client-side row-build approach previously here only exported
  // the visible page — wrong for "I take my data" use case.
  const handleExport = async () => {
    try {
      await downloadServerCSV('/v1/exports/customers.csv', 'customers.csv')
    } catch (err) {
      const msg = err instanceof Error ? err.message : 'Export failed'
      toast.error(msg)
    }
  }

  return (
    <>
      {/* Page header. Wraps on a phone so the actions stay on screen. */}
      <div className="flex flex-wrap justify-between items-center gap-3">
        <div className="min-w-0 flex-1 basis-72">
          <h1 className="text-2xl font-semibold text-foreground">Customers</h1>
          <p className="text-sm text-muted-foreground mt-1">The people and companies you bill. Open one to see their subscriptions, invoices and credits{total > 0 ? ` · ${total} total` : ''}</p>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          {total > 0 && (
            <Button variant="outline" size="sm" onClick={handleExport}>
              <Download size={16} className="mr-2" />
              Export CSV
            </Button>
          )}
          <Button size="sm" onClick={() => setShowCreate(true)}>
            <Plus size={16} className="mr-2" />
            Add customer
          </Button>
        </div>
      </div>

      {/* Filters — search is server-side across the full dataset. The
          row stays visible while a search is active so a zero-result
          query never hides its own input. */}
      {(total > 0 || filterStatus || filterPlan || filterBilling || search) && (
        <div className="flex items-center gap-3 mt-6">
          <div className="flex gap-1 bg-muted rounded-lg p-1">
            {[
              { value: '', label: 'All' },
              { value: 'active', label: 'Active' },
              { value: 'archived', label: 'Archived' },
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
              </button>
            ))}
          </div>
          {filterPlan === 'none' && (
            <Badge variant="secondary" className="gap-1">
              With no plan
              <button
                type="button"
                onClick={() => setUrlState({ plan: '', page: '1' })}
                className="ml-0.5 hover:text-foreground"
                aria-label="Clear plan filter"
              >
                ×
              </button>
            </Badge>
          )}
          {filterBilling === 'failing' && (
            <Badge variant="secondary" className="gap-1">
              Billing failing
              <button
                type="button"
                onClick={() => setUrlState({ billing: '', page: '1' })}
                className="ml-0.5 hover:text-foreground"
                aria-label="Clear billing filter"
              >
                ×
              </button>
            </Badge>
          )}
          <div className="relative flex-1">
            <Search size={16} className="absolute left-3 top-2.5 text-muted-foreground" />
            <Input
              value={search}
              onChange={e => setUrlState({ search: e.target.value, page: '1' })}
              placeholder="Search by name, email, or ID..."
              className="pl-9"
            />
          </div>
        </div>
      )}

      {/* Table */}
      <Card className="mt-4">
        <CardContent className="p-0">
          {loadErrorObj ? (
            <LoadError what="customers" error={loadErrorObj} onRetry={() => refetch()} />
          ) : loading ? (
            <TableSkeleton columns={6} />
          ) : total === 0 ? (
            filterStatus || filterPlan || filterBilling || debouncedSearch ? (
              <EmptyState
                title={
                  debouncedSearch
                    ? `No customers match “${debouncedSearch}”`
                    : filterPlan
                      ? `Every ${filterStatus ? `${filterStatus} ` : ''}customer has a plan`
                      : filterBilling
                        ? "No customer's billing is failing"
                        : `No ${filterStatus} customers`
                }
                description="Try a different filter to see more results."
                action={{
                  label: 'Clear filters',
                  variant: 'outline',
                  onClick: () => setUrlState({ status: '', plan: '', billing: '', search: '', page: '1' }),
                }}
              />
            ) : (
              <EmptyState
                icon={Users}
                title="No customers yet"
                description="Add your first customer to start billing."
                action={{
                  label: 'Add customer',
                  icon: Plus,
                  onClick: () => setShowCreate(true),
                }}
              />
            )
          ) : sorted.length === 0 ? (
            // Stale ?page= beyond the filtered range — point back to
            // page 1 rather than rendering a bare table.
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
                    <SortableHead label="Name" sortKey="display_name" activeSortKey={sortKey} sortDir={sortDir} onSort={onSort} />
                    <SortableHead label="Email" sortKey="email" activeSortKey={sortKey} sortDir={sortDir} onSort={onSort} />
                    <SortableHead label="Status" sortKey="status" activeSortKey={sortKey} sortDir={sortDir} onSort={onSort} />
                    <SortableHead label="Created" sortKey="created_at" activeSortKey={sortKey} sortDir={sortDir} onSort={onSort} />
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {sorted.map((c: Customer) => (
                    <TableRow
                      key={c.id}
                      className="cursor-pointer hover:bg-muted/50 transition-colors"
                      onClick={(e) => {
                        const target = e.target as HTMLElement
                        if (target.closest('button, a, input, select')) return
                        navigate(`/customers/${c.id}`)
                      }}
                    >
                      <TableCell>
                        <div className="flex items-center gap-2.5">
                          <InitialsAvatar name={c.display_name} />
                          <div className="min-w-0">
                            <div className="flex items-center gap-1.5">
                              <Link
                                to={`/customers/${c.id}`}
                                className="text-sm font-medium text-foreground hover:text-primary transition-colors truncate block max-w-[200px]"
                                title={c.display_name}
                              >
                                {c.display_name}
                              </Link>
                            </div>
                            <p className="text-xs text-muted-foreground font-mono truncate max-w-[220px]" title={c.external_id}>{c.external_id}</p>
                          </div>
                        </div>
                      </TableCell>
                      <TableCell className="text-sm text-muted-foreground">
                        {c.email || '\u2014'}
                      </TableCell>
                      <TableCell>
                        <StatusBadge status={genericStatus(c.status)} />
                      </TableCell>
                      <TableCell className="text-sm text-muted-foreground">
                        {formatDate(c.created_at)}
                      </TableCell>
                    </TableRow>
                  ))}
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

      {/* Create customer Dialog */}
      <Dialog open={showCreate} onOpenChange={(open) => {
        setShowCreate(open)
        if (!open) { form.reset() }
      }}>
        <DialogContent className="sm:max-w-md">
          <DialogHeader>
            <DialogTitle>Create customer</DialogTitle>
            <DialogDescription>
              Add someone you want to bill.
            </DialogDescription>
          </DialogHeader>
          <Form {...form}>
            <form onSubmit={onSubmit} noValidate className="space-y-4">
              <FormField
                control={form.control}
                name="display_name"
                render={({ field }) => (
                  <FormItem>
                    <FormLabel>Display name</FormLabel>
                    <FormControl>
                      <Input placeholder="Acme Corporation" maxLength={255} {...field} />
                    </FormControl>
                    <FormMessage />
                  </FormItem>
                )}
              />
              <FormField
                control={form.control}
                name="external_id"
                render={({ field }) => (
                  <FormItem>
                    <FormLabel>External ID</FormLabel>
                    <FormControl>
                      <Input placeholder="acme_corp" maxLength={100} className="font-mono" {...field} />
                    </FormControl>
                    <FormDescription>
                      Your own ID for this customer, e.g. the user ID in your database. Your app can send usage with it. Letters, numbers, hyphens and underscores.
                    </FormDescription>
                    <FormMessage />
                  </FormItem>
                )}
              />
              <FormField
                control={form.control}
                name="email"
                render={({ field }) => (
                  <FormItem>
                    <FormLabel>Email</FormLabel>
                    <FormControl>
                      <Input type="email" placeholder="billing@acme.com" maxLength={254} {...field} />
                    </FormControl>
                    <FormMessage />
                  </FormItem>
                )}
              />
              <FormField
                control={form.control}
                name="plan_id"
                render={({ field }) => (
                  <FormItem>
                    <FormLabel>Plan</FormLabel>
                    <FormControl>
                      <select
                        value={field.value}
                        onChange={field.onChange}
                        className="flex h-9 w-full rounded-md border border-input bg-transparent px-3 py-1 text-sm shadow-xs transition-colors focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring"
                      >
                        <option value="">{!plans ? 'Loading plans…' : defaultPlan ? `${defaultPlan.name} (new customers' plan)` : 'No plan'}</option>
                        {activePlans.filter(p => p !== defaultPlan).map(p => (
                          <option key={p.id} value={p.id}>{p.name}</option>
                        ))}
                      </select>
                    </FormControl>
                    {plans && (
                      <FormDescription>
                        {field.value || defaultPlan
                          ? 'Billing starts today. Each month is billed on the 1st.'
                          : activePlans.length > 0
                            ? 'No plan is set for new customers. Choose one here, or set one on a plan\'s page.'
                            : 'You have no active plan yet, so they start with no plan.'}
                      </FormDescription>
                    )}
                    <FormMessage />
                  </FormItem>
                )}
              />
              <DialogFooter>
                <Button type="button" variant="outline" onClick={() => setShowCreate(false)}>
                  Cancel
                </Button>
                <Button type="submit" disabled={createMutation.isPending}>
                  {createMutation.isPending ? (
                    <>
                      <Loader2 size={14} className="animate-spin mr-2" />
                      Creating...
                    </>
                  ) : (
                    'Create customer'
                  )}
                </Button>
              </DialogFooter>
            </form>
          </Form>
        </DialogContent>
      </Dialog>
    </>
  )
}

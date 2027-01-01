import { useEffect, useState } from 'react'
import { usePageTitle } from '@/hooks/usePageTitle'
import { useQuery } from '@tanstack/react-query'
import { Link } from 'react-router-dom'
import { formatInTimeZone } from 'date-fns-tz'
import { toast } from 'sonner'
import { api, formatDateTime } from '@/lib/api'
import { startOfDayInTZ, endOfDayInTZ } from '@/lib/dates'
import { wallClockNow } from '@/lib/effectiveNow'
import { useTenantTimezone } from '@/hooks/useTenantTimezone'
import type { AuditEntry } from '@/lib/api'
import { downloadServerCSV } from '@/lib/csv'
import {
  auditAmount,
  describeAction,
  resourceLink,
  HIGH_SEVERITY,
  MEDIUM_SEVERITY,
  AUDIT_ACTIONS,
  AUDIT_RESOURCE_TYPES,
} from '@/lib/auditVocabulary'
import { EmptyState } from '@/components/EmptyState'
import { useUrlState } from '@/hooks/useUrlState'
import { cn } from '@/lib/utils'

import { Button } from '@/components/ui/button'
import { LoadError } from '@/components/LoadError'
import { Input } from '@/components/ui/input'
import { DatePicker } from '@/components/ui/date-picker'
import { Badge } from '@/components/ui/badge'
import { Card, CardContent } from '@/components/ui/card'
import {
  Pagination,
  PaginationContent,
  PaginationItem,
  PaginationNext,
  PaginationPrevious,
} from '@/components/ui/pagination'
import { CopyButton } from '@/components/CopyButton'
import { FeedSkeleton } from '@/components/ui/TableSkeleton'

import { Download, ChevronRight, History } from 'lucide-react'

const PAGE_SIZE = 50
// The server counts up to this number (audit.CountCap). A higher total means
// "more than 10,000".
const AUDIT_COUNT_CAP = 10000

// middleTruncate shortens an ID in the middle. Our IDs start with the time, so
// two keys made at about the same time begin with the same letters, and only
// the end tells them apart. That matters most for a deleted key, where the ID
// is all that is left.
function middleTruncate(value: string, max: number): string {
  if (value.length <= max) return value
  const head = Math.ceil((max - 1) / 2)
  const tail = Math.floor((max - 1) / 2)
  return `${value.slice(0, head)}…${value.slice(-tail)}`
}

// actorTooltip returns both the name and the ID. The cell shows only the name,
// and may cut it, so the tooltip is the one place to read it in full.
function actorTooltip(entry: AuditEntry): string {
  const name = formatActorName(entry)
  return name === entry.actor_id ? name : `${name} · ${entry.actor_id}`
}

function formatActorName(entry: AuditEntry): string {
  if (entry.actor_type === 'system') return 'System'
  if (entry.actor_type === 'api_key') {
    // The key's name, from the server. A deleted key has none, so show its ID,
    // shortened.
    if (entry.actor_name) return entry.actor_name
    return entry.actor_id.startsWith('hc_') ? `Key ${middleTruncate(entry.actor_id, 20)}` : 'API key'
  }
  if (entry.actor_type === 'user') {
    // Someone who was signed in. actor_name is their email. Without it, do not
    // show the raw value "user".
    return entry.actor_name || 'Operator'
  }
  if (entry.actor_type === 'customer') {
    // The customer did it, on a page that needs no sign-in, such as the credit
    // page. Without a name, still say that it was a customer and not the
    // operator.
    if (entry.actor_name) return entry.actor_name
    return 'Customer'
  }
  return entry.actor_type
}

// fixAcronyms puts initials back in capitals, so that "Ip Address" becomes "IP
// Address".
function fixAcronyms(value: string): string {
  return value
    .replace(/\bIp\b/g, 'IP')
    .replace(/\bId\b/g, 'ID')
    .replace(/\bUrl\b/g, 'URL')
    .replace(/\bApi\b/g, 'API')
    .replace(/\bSmtp\b/g, 'SMTP')
}

function prettyLabel(value: string): string {
  return fixAcronyms(value
    .replace(/[_.]/g, ' ')
    .replace(/-/g, ' ')
    .replace(/\b\w/g, c => c.toUpperCase()))
}

// formatTotal writes "10,000+" from the limit on. Nothing is ever deleted from
// the audit log, so an exact count would take longer and longer, and nobody
// needs it.
const COUNT_CAP = 10000
const formatTotal = (n: number) =>
  n >= COUNT_CAP ? `${COUNT_CAP.toLocaleString()}+` : n.toLocaleString()

function formatMetadata(meta: Record<string, unknown> | undefined): { label: string; value: string }[] {
  if (!meta) return []
  const items: { label: string; value: string }[] = []
  for (const [key, val] of Object.entries(meta)) {
    if (key === 'resource_label') continue
    const label = fixAcronyms(key.replace(/_/g, ' ').replace(/\b\w/g, c => c.toUpperCase()))
    if (typeof val === 'number' && key.includes('cents')) {
      items.push({ label: label.replace(' Cents', ''), value: auditAmount(val, meta.currency) })
    } else if (typeof val === 'string' && key.includes('cents') && val !== '' && Number.isFinite(Number(val))) {
      // A price per unit is a string, such as "0.0003" cents. Show all its
      // digits, because rounded to cents it would be $0.00.
      items.push({ label: label.replace(' Cents', ''), value: auditAmount(val, meta.currency) })
    } else if (val !== null && typeof val === 'object') {
      // A value with parts, such as the old and new value of each setting. Show
      // the JSON, because String(val) would give "[object Object]".
      items.push({ label, value: JSON.stringify(val) })
    } else if (val !== null && val !== undefined && val !== '') {
      items.push({ label, value: String(val) })
    }
  }
  return items
}

function groupByDate(entries: AuditEntry[], tz: string): { date: string; entries: AuditEntry[] }[] {
  // Group by day in the account's zone, which the times in the rows use too
  // (ADR-010).
  const fmtDate = (iso: string) => formatInTimeZone(new Date(iso), tz, 'MMMM d, yyyy')

  const groups: { date: string; entries: AuditEntry[] }[] = []
  let currentDate = ''
  for (const entry of entries) {
    const date = fmtDate(entry.created_at)
    if (date !== currentDate) {
      groups.push({ date, entries: [] })
      currentDate = date
    }
    groups[groups.length - 1].entries.push(entry)
  }
  return groups
}

function actionVariant(action: string): 'default' | 'secondary' | 'destructive' | 'outline' | 'success' | 'info' | 'warning' | 'danger' {
  if (HIGH_SEVERITY.has(action)) return 'danger'
  if (MEDIUM_SEVERITY.has(action)) return 'warning'
  // Green for positive actions
  if (['create', 'grant', 'resolve'].includes(action)) return 'success'
  // Blue for updates/changes
  if (['update', 'finalize', 'run', 'credit_note.issued'].includes(action)) return 'info'
  return 'secondary'
}

// withCurrent adds the filter's value to a menu that does not have it. A link
// can filter by a value that only an older release wrote, and the menu would
// otherwise say "All" while the filter is on.
const withCurrent = (list: string[], current: string) =>
  !current || list.includes(current) ? list : [...list, current]

export default function AuditLogPage() {
  usePageTitle('Audit log')
  // The account's zone. The date filters send the start and end of its days,
  // and the rows are grouped and dated in it.
  const tz = useTenantTimezone()
  const [expandedId, setExpandedId] = useState<string | null>(null)
  const [exporting, setExporting] = useState(false)
  const [urlState, setUrlState] = useUrlState({
    resource_type: '',
    action: '',
    actor: '',
    resource_id: '',
    date_from: '',
    date_to: '',
  })
  const {
    resource_type: resourceType,
    action,
    actor: actorFilter,
    resource_id: resourceIdFilter,
    date_from: dateFrom,
    date_to: dateTo,
  } = urlState

  // Previous and Next. The server stops counting just above 10,000 rows, so
  // beyond that Next depends on whether the page is full. A change of a filter
  // goes back to the first page.
  const [page, setPage] = useState(1)
  const filterKey = [resourceType, action, actorFilter, resourceIdFilter, dateFrom, dateTo].join('|')
  useEffect(() => { setPage(1) }, [filterKey])

  // Each set of filters has a cache of its own, so changing one loads the rows
  // again. Dates are days in the account's zone, so operators in different
  // zones get the same rows (ADR-010).
  const qs = (() => {
    const params = new URLSearchParams()
    params.set('limit', String(PAGE_SIZE))
    params.set('offset', String((page - 1) * PAGE_SIZE))
    if (resourceType) params.set('resource_type', resourceType)
    if (action) params.set('action', action)
    if (resourceIdFilter) params.set('resource_id', resourceIdFilter)
    if (actorFilter) params.set('actor_id', actorFilter)
    if (dateFrom) params.set('date_from', startOfDayInTZ(dateFrom, tz))
    if (dateTo) params.set('date_to', endOfDayInTZ(dateTo, tz))
    return params.toString()
  })()
  const entriesQuery = useQuery({
    queryKey: ['audit-log', qs],
    queryFn: () => api.listAuditLog(qs),
  })
  const entries = entriesQuery.data?.data ?? []
  const total = entriesQuery.data?.total ?? 0
  const loading = entriesQuery.isLoading
  const error = entriesQuery.error instanceof Error ? entriesQuery.error.message : (entriesQuery.error ? 'Failed to load audit log' : null)
  const loadEntries = () => { void entriesQuery.refetch() }

  // While the count is exact, it decides. Beyond that, a full page means that
  // there may be another.
  const hasNext = total > AUDIT_COUNT_CAP
    ? entries.length === PAGE_SIZE
    : page * PAGE_SIZE < total
  const groups = groupByDate(entries, tz)

  // The server writes the file, with the filters that are set here and without
  // a limit. It never leaves rows out without saying so. Before it sends
  // anything, it writes a row in the audit log, because taking the log out is
  // an action too (ADR-090).
  const handleExport = async () => {
    setExporting(true)
    try {
      const params = new URLSearchParams()
      if (resourceType) params.set('resource_type', resourceType)
      if (action) params.set('action', action)
      if (resourceIdFilter) params.set('resource_id', resourceIdFilter)
      if (actorFilter) params.set('actor_id', actorFilter)
      // Send the start and end of the days in the account's zone, as the list
      // does. Bare dates would count in UTC, and the file would have other rows
      // than the page.
      if (dateFrom) params.set('date_from', startOfDayInTZ(dateFrom, tz))
      if (dateTo) params.set('date_to', endOfDayInTZ(dateTo, tz))

      const qs = params.toString()
      await downloadServerCSV(`/v1/exports/audit-log.csv${qs ? `?${qs}` : ''}`, 'audit-log.csv')
    } catch (err) {
      // If the server cannot write the audit row, it sends no file.
      toast.error(err instanceof Error ? err.message : 'Export failed')
    } finally {
      setExporting(false)
    }
  }

  const selectClass = "flex h-9 rounded-md border border-input bg-transparent px-3 py-1 text-sm shadow-xs transition-colors focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring"

  const hasFilters = resourceType || action || actorFilter || resourceIdFilter || dateFrom || dateTo

  return (
    <>
      {/* Header */}
      <div className="flex flex-wrap justify-between items-center gap-3">
        <div className="min-w-0 flex-1 basis-72">
          <h1 className="text-2xl font-semibold text-foreground">Audit log</h1>
          <p className="text-sm text-muted-foreground mt-1">Who changed what, and when{total > 0 ? ` · ${formatTotal(total)} total` : ''}</p>
        </div>
        {entries.length > 0 && (
          <Button variant="outline" size="sm" onClick={handleExport} disabled={exporting}>
            <Download size={16} className="mr-2" /> {exporting ? 'Exporting…' : 'Export'}
          </Button>
        )}
      </div>

      {/* Filters */}
      <div className="flex flex-wrap items-center gap-3 mt-6">
        <select
          value={resourceType}
          onChange={e => setUrlState({ resource_type: e.target.value })}
          className={cn(selectClass, 'w-44')}
        >
          <option value="">All resources</option>
          {withCurrent(AUDIT_RESOURCE_TYPES, resourceType).map(rt => (
            <option key={rt} value={rt}>{prettyLabel(rt)}</option>
          ))}
        </select>
        <select
          value={action}
          onChange={e => setUrlState({ action: e.target.value })}
          className={cn(selectClass, 'w-44')}
        >
          <option value="">All actions</option>
          {withCurrent(AUDIT_ACTIONS, action).map(a => (
            <option key={a} value={a}>{prettyLabel(a)}</option>
          ))}
        </select>
        <Input
          value={actorFilter}
          onChange={e => setUrlState({ actor: e.target.value })}
          placeholder="Filter by actor..."
          className="w-40"
        />
        <Input
          value={resourceIdFilter}
          onChange={e => setUrlState({ resource_id: e.target.value })}
          placeholder="Filter by resource ID..."
          className="w-44"
        />
        <DatePicker
          value={dateFrom}
          onChange={v => setUrlState({ date_from: v })}
          placeholder="From date"
          className="w-44"
          timeZone={tz}
          now={wallClockNow()}
        />
        <DatePicker
          value={dateTo}
          onChange={v => setUrlState({ date_to: v })}
          placeholder="To date"
          className="w-44"
          timeZone={tz}
          now={wallClockNow()}
          min={dateFrom || undefined}
        />
        {hasFilters && (
          <Button
            variant="outline"
            size="sm"
            onClick={() => setUrlState({
              resource_type: '', action: '', actor: '', resource_id: '',
              date_from: '', date_to: '',
            })}
          >
            Clear all
          </Button>
        )}
      </div>

      {/* Timeline */}
      <Card className="mt-4">
        <CardContent className="p-0">
          {error ? (
            <LoadError what="the audit log" error={entriesQuery.error} onRetry={loadEntries} />
          ) : loading ? (
            <FeedSkeleton rows={10} />
          ) : entries.length === 0 ? (
            <EmptyState
              icon={History}
              title="No audit entries"
              description="Changes you and your team make show up here."
            />
          ) : (
            <>
              <div>
                {groups.map((group, gi) => (
                  <div key={group.date}>
                    <div className={cn(
                      'px-6 py-2 bg-muted/50 text-xs font-medium text-muted-foreground',
                      gi > 0 && 'border-t border-border'
                    )}>
                      {group.date}
                    </div>
                    <div className="divide-y divide-border">
                      {group.entries.map(entry => {
                        const time = formatInTimeZone(new Date(entry.created_at), tz, 'h:mm a')
                        const isHigh = HIGH_SEVERITY.has(entry.action)
                        const isMedium = MEDIUM_SEVERITY.has(entry.action)
                        const isExpanded = expandedId === entry.id
                        const link = resourceLink(entry)
                        const meta = formatMetadata(entry.metadata)

                        return (
                          <div key={entry.id}>
                            <div
                              className={cn(
                                'flex items-center px-6 py-2.5 transition-colors cursor-pointer',
                                isExpanded ? 'bg-muted/50' : 'hover:bg-muted/30',
                                isHigh ? 'border-l-2 border-l-destructive' : isMedium ? 'border-l-2 border-l-amber-400' : 'border-l-2 border-l-transparent'
                              )}
                              onClick={() => setExpandedId(isExpanded ? null : entry.id)}
                            >
                              <span className="text-sm text-muted-foreground w-20 shrink-0 tabular-nums">{time}</span>
                              <Badge variant={actionVariant(entry.action)}>{prettyLabel(entry.action)}</Badge>
                              <span className="text-sm text-foreground ml-2.5 flex-1 truncate" title={describeAction(entry)}>
                                {describeAction(entry)}
                              </span>
                              {link && (
                                <Link
                                  to={link}
                                  onClick={e => e.stopPropagation()}
                                  className="text-xs text-primary hover:underline shrink-0 ml-3"
                                >
                                  View
                                </Link>
                              )}
                              <span className="text-xs text-muted-foreground shrink-0 ml-3 max-w-[20rem] text-right truncate" title={actorTooltip(entry)}>
                                {formatActorName(entry)}
                              </span>
                              <ChevronRight size={14} className={cn('text-muted-foreground ml-2 shrink-0 transition-transform', isExpanded && 'rotate-90')} />
                            </div>

                            {/* Expanded detail */}
                            {isExpanded && (
                              <div className="bg-muted/50 px-6 py-3 border-t border-border">
                                <div className="grid grid-cols-2 lg:grid-cols-4 gap-3 text-sm">
                                  <div>
                                    <p className="text-xs text-muted-foreground">Resource type</p>
                                    <p className="text-foreground mt-0.5">{entry.resource_type.replace(/_/g, ' ')}</p>
                                  </div>
                                  <div>
                                    <p className="text-xs text-muted-foreground">Resource ID</p>
                                    <p className="text-foreground font-mono text-xs mt-0.5 truncate flex items-center gap-1" title={entry.resource_id}>
                                      <span className="truncate">{entry.resource_id}</span>
                                      {entry.resource_id && <CopyButton text={entry.resource_id} />}
                                    </p>
                                  </div>
                                  <div>
                                    <p className="text-xs text-muted-foreground">Actor</p>
                                    <p className="text-foreground mt-0.5">{formatActorName(entry)}</p>
                                  </div>
                                  <div>
                                    <p className="text-xs text-muted-foreground">Timestamp</p>
                                    <p className="text-foreground mt-0.5">{formatDateTime(entry.created_at)}</p>
                                  </div>
                                  <div>
                                    <p className="text-xs text-muted-foreground">IP address</p>
                                    <p className="text-foreground font-mono text-xs mt-0.5">{entry.ip_address || '—'}</p>
                                  </div>
                                </div>
                                {meta.length > 0 && (
                                  <div className="mt-3 pt-3 border-t border-border">
                                    <p className="text-xs font-medium text-muted-foreground mb-2">Details</p>
                                    <div className="grid grid-cols-2 lg:grid-cols-3 gap-2">
                                      {meta.map(m => (
                                        <div key={m.label} className="bg-background rounded-lg px-3 py-2 border border-border">
                                          <p className="text-xs text-muted-foreground">{m.label}</p>
                                          <p className="text-sm text-foreground mt-0.5 font-mono truncate" title={m.value}>{m.value}</p>
                                        </div>
                                      ))}
                                    </div>
                                  </div>
                                )}
                              </div>
                            )}
                          </div>
                        )
                      })}
                    </div>
                  </div>
                ))}
              </div>

              {/* Pagination — Previous/Next by offset. */}
              {(page > 1 || hasNext) && (
                <div className="border-t border-border px-4 py-3 flex items-center justify-between">
                  <p className="text-xs text-muted-foreground shrink-0 whitespace-nowrap">
                    Page {page}{total > 0 ? ` · ${formatTotal(total)} total` : ''}
                  </p>
                  <Pagination>
                    <PaginationContent>
                      <PaginationItem>
                        <PaginationPrevious
                          onClick={() => setPage(p => Math.max(1, p - 1))}
                          className={cn(page <= 1 && 'pointer-events-none opacity-50')}
                        />
                      </PaginationItem>
                      <PaginationItem>
                        <PaginationNext
                          onClick={() => hasNext && setPage(p => p + 1)}
                          className={cn(!hasNext && 'pointer-events-none opacity-50')}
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

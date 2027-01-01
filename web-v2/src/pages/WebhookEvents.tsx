import { useEffect, useMemo, useRef, useState } from 'react'
import { StatusBadge as SharedStatusBadge } from '@/components/StatusBadge'
import { webhookStatus } from '@/lib/statusLabels'
import { usePageTitle } from '@/hooks/usePageTitle'
import { keepPreviousData, useQuery, useQueryClient } from '@tanstack/react-query'
import { toast } from 'sonner'
import { Activity, ChevronDown, ChevronRight, RefreshCw } from 'lucide-react'

import {
  api,
  formatDateTime,
  type WebhookDeliveryView,
} from '@/lib/api'
import type { WebhookEvent } from '@/lib/gen/schemas/webhookEvent'
// The deliveries happen in real time, so use wallClockNow for their ages.
import { timeAgo, wallClockNow, timeUntil } from '@/lib/effectiveNow'
import { showApiError } from '@/lib/formErrors'
import { replayToast } from '@/lib/webhookNotices'
import { useSingleFlight } from '@/hooks/useSingleFlight'
import { useNavigate } from 'react-router-dom'
import { Tabs, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { Button } from '@/components/ui/button'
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
import { EmptyState } from '@/components/EmptyState'
import { TableSkeleton } from '@/components/ui/TableSkeleton'
import {
  Pagination,
  PaginationContent,
  PaginationItem,
  PaginationNext,
  PaginationPrevious,
} from '@/components/ui/pagination'
import { cn } from '@/lib/utils'
import { LoadError } from '@/components/LoadError'
import { StaleNotice } from '@/components/StaleNotice'
import { ScrollPane } from '@/components/ui/scroll-pane'

const PAGE_SIZE = 50

export default function WebhookEventsPage() {
  usePageTitle('Webhook events')
  const navigate = useNavigate()
  const [offset, setOffset] = useState(0)
  const { data, isLoading, isPlaceholderData, error, refetch } = useQuery({
    queryKey: ['webhook-events', offset],
    queryFn: () => api.listWebhookEvents({ limit: PAGE_SIZE, offset }),
    // A delivery that waits is tried again in the background, so look every few
    // seconds. Do so only on the first page. On a later one, each new event
    // would move the rows down.
    refetchInterval: offset === 0 ? 10_000 : false,
    // Keep the page on the screen until the next one is there.
    placeholderData: keepPreviousData,
  })
  const events = useMemo(() => data?.data ?? [], [data])
  const total = data?.total ?? 0
  // Load only the customers that these events name. A list of all customers
  // comes in pages, and those on later pages would show as an ID.
  const eventCustomerIds = useMemo(
    () => Array.from(new Set(events.map(e => e.customer_id).filter((id): id is string => !!id))),
    [events],
  )
  const { data: customersData } = useQuery({
    queryKey: ['we-customers', eventCustomerIds],
    queryFn: () => api.listCustomersByIds(eventCustomerIds),
    enabled: eventCustomerIds.length > 0,
    staleTime: 60_000,
  })
  const customerName = useMemo(() => {
    const m: Record<string, string> = {}
    for (const c of customersData?.data ?? []) m[c.id] = c.display_name
    return m
  }, [customersData])
  // Without an active endpoint nobody would get the event, so leave Resend out.
  // While they load, or if they cannot be loaded, show it. Load them again when
  // the user comes back to this tab, because they may have added one in
  // another.
  const { data: endpoints } = useQuery({
    queryKey: ['webhook-endpoints'],
    queryFn: () => api.listWebhookEndpoints(),
    refetchOnWindowFocus: 'always',
  })
  const canResend = !endpoints || endpoints.data.some(e => e.active)
  const [expanded, setExpanded] = useState<string | null>(null)
  // The event that the last resend made. The list marks its deliveries and
  // scrolls to them, because they are at the end, and a long list would not
  // show them.
  const [highlightEventId, setHighlightEventId] = useState<string | null>(null)
  const queryClient = useQueryClient()

  // Must not run twice at the same time. Each call makes a new event and sends
  // it to every endpoint that wants it. The receiver could not tell that two
  // are the same, because they have different IDs.
  const handleReplay = useSingleFlight(async (id: string) => {
    try {
      const res = await api.replayWebhookEventV2(id)
      // The server sends a copy to every active endpoint of this mode that
      // wants this event. status says if there is none.
      const t = replayToast(res.status)
      toast[t.level](t.title, { description: t.description })
      // Open the row and load its deliveries again, also if it was open
      // already. All rows of copies of one event show the same deliveries, so
      // load them all.
      setHighlightEventId(res.event_id)
      queryClient.invalidateQueries({ queryKey: ['webhook-deliveries'] })
      queryClient.invalidateQueries({ queryKey: ['webhook-events'] })
      setExpanded(id)
    } catch (err) {
      showApiError(err, "Couldn't resend event")
    }
  })

  return (
    <>
      {/* Endpoints and Events are two tabs of one page. This one is Events, and
          the other tab goes to /webhooks. */}
      <div>
        <h1 className="text-2xl font-semibold text-foreground">Webhooks</h1>
        <p className="text-sm text-muted-foreground mt-1">Hardcount calls a URL in your app when something happens, such as an invoice paid or a payment failed, so your app can react.</p>
      </div>

      <Tabs value="events" onValueChange={(t) => { if (t === 'endpoints') navigate('/webhooks') }} className="mt-6">
        <TabsList>
          <TabsTrigger value="endpoints">Endpoints</TabsTrigger>
          <TabsTrigger value="events">Events</TabsTrigger>
        </TabsList>
      </Tabs>

      <p className="text-sm text-muted-foreground mt-4">
        Every message sent to your URLs, newest first. Open one to see each try and to send it again.
      </p>

      {error && data && (
        <div className="mt-4">
          <StaleNotice what="the events" onRetry={() => void refetch()} />
        </div>
      )}
      <Card className="mt-4">
        <CardContent className={cn('p-0', isPlaceholderData && 'opacity-60')}>
          {error && !data ? (
            <LoadError what="webhook events" error={error} onRetry={() => void refetch()} />
          ) : isLoading ? (
            <TableSkeleton columns={6} />
          ) : events.length === 0 ? (
            <EmptyState
              icon={Activity}
              title="No webhook events yet"
              description="Trigger an event from your account and it will appear here."
            />
          ) : (
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead className="w-8"></TableHead>
                  <TableHead>Event</TableHead>
                  <TableHead>Customer</TableHead>
                  <TableHead>Status</TableHead>
                  <TableHead>When</TableHead>
                  <TableHead className="text-right"></TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {events.map(event => {
                  const isExpanded = expanded === event.id
                  return (
                    <EventRows
                      customerName={customerName}
                      key={event.id}
                      event={event}
                      expanded={isExpanded}
                      highlightEventId={highlightEventId}
                      onToggle={() => setExpanded(isExpanded ? null : event.id)}
                      onReplay={canResend ? () => handleReplay(event.id) : undefined}
                    />
                  )
                })}
              </TableBody>
            </Table>
          )}
        </CardContent>
      </Card>
      {(total > PAGE_SIZE || offset > 0) && (
        <div className="mt-2 flex flex-wrap items-center justify-between gap-2">
          <p className="text-xs text-muted-foreground">
            {isPlaceholderData ? 'Loading\u2026'
              : data && <>Showing {offset + 1}{'\u2013'}{offset + events.length} of {total} events, newest first.</>}
          </p>
          <Pagination className="mx-0 w-auto">
            <PaginationContent>
              <PaginationItem>
                <PaginationPrevious
                  onClick={() => setOffset(o => Math.max(0, o - PAGE_SIZE))}
                  className={cn(offset === 0 && 'pointer-events-none opacity-50')}
                />
              </PaginationItem>
              <PaginationItem>
                <PaginationNext
                  onClick={() => setOffset(o => o + PAGE_SIZE)}
                  className={cn(offset + PAGE_SIZE >= total && 'pointer-events-none opacity-50')}
                />
              </PaginationItem>
            </PaginationContent>
          </Pagination>
        </div>
      )}
    </>
  )
}

// EventRows is the row of an event and, when it is open, its deliveries. It is
// a component of its own so that only an open row loads them.
function EventRows({
  event,
  expanded,
  highlightEventId,
  onToggle,
  onReplay,
  customerName,
}: {
  event: WebhookEvent
  expanded: boolean
  highlightEventId: string | null
  onToggle: () => void
  // Missing if there is no active endpoint to send to.
  onReplay?: () => void
  customerName: Record<string, string>
}) {
  return (
    <>
      <TableRow
        className="cursor-pointer hover:bg-accent/40"
        onClick={onToggle}
      >
        <TableCell className="w-8 text-muted-foreground">
          {expanded ? <ChevronDown size={14} /> : <ChevronRight size={14} />}
        </TableCell>
        <TableCell>
          <div className="flex items-center gap-2">
            <Badge variant="outline">{event.event_type}</Badge>
            {event.replay_of_event_id && (
              <Badge variant="secondary" className="text-xs">Resent</Badge>
            )}
          </div>
          <div className="text-xs text-muted-foreground font-mono mt-1">
            {event.id}
          </div>
        </TableCell>
        <TableCell className="text-sm text-muted-foreground">
          {event.customer_id
            ? (customerName[event.customer_id]
              ?? <span className="font-mono" title={event.customer_id}>{event.customer_id.slice(0, 12)}…</span>)
            : '\u2014'}
        </TableCell>
        <TableCell>
          <SharedStatusBadge status={webhookStatus(event.delivery_status)} />
        </TableCell>
        <TableCell className="text-muted-foreground" title={formatDateTime(event.created_at)}>
          {timeAgo(event.created_at, wallClockNow())}
        </TableCell>
        <TableCell className="text-right">
          {onReplay && (
            <Button
              variant="outline"
              size="sm"
              className="h-7 text-xs"
              onClick={e => {
                e.stopPropagation()
                onReplay()
              }}
            >
              <RefreshCw size={12} className="mr-1.5" />
              Resend
            </Button>
          )}
        </TableCell>
      </TableRow>
      {expanded && (
        <TableRow className="bg-muted/30">
          <TableCell colSpan={6} className="p-0">
            <DeliveryTimeline eventID={event.id} highlightEventId={highlightEventId} canResend={!!onReplay} />
          </TableCell>
        </TableRow>
      )}
    </>
  )
}

// DeliveryTimeline shows the deliveries of an event.
function DeliveryTimeline({ eventID, highlightEventId, canResend }: { eventID: string; highlightEventId: string | null; canResend: boolean }) {
  const { data, isLoading, error, refetch } = useQuery({
    queryKey: ['webhook-deliveries', eventID],
    queryFn: () => api.listWebhookDeliveries(eventID),
    // A delivery is sent and tried again in the background, so look every few
    // seconds while the row is open.
    refetchInterval: 5_000,
  })

  const deliveries = data?.deliveries ?? []
  // The first delivery of the last resend. All of them are marked, and the page
  // scrolls to this one.
  const firstHighlight = highlightEventId
    ? deliveries.findIndex(d => d.event_id === highlightEventId)
    : -1
  const highlightRef = useRef<HTMLLIElement | null>(null)
  useEffect(() => {
    if (firstHighlight >= 0) {
      const reduced = window.matchMedia('(prefers-reduced-motion: reduce)').matches
      highlightRef.current?.scrollIntoView({ block: 'nearest', behavior: reduced ? 'auto' : 'smooth' })
    }
  }, [firstHighlight])

  if (isLoading) {
    return (
      <div className="px-6 py-4 text-sm text-muted-foreground">
        Loading delivery history{'\u2026'}
      </div>
    )
  }
  if (error) {
    return <LoadError what="delivery history" error={error} onRetry={() => refetch()} className="py-6" />
  }
  if (deliveries.length === 0) {
    return (
      <div className="px-6 py-4 text-sm text-muted-foreground">
        Not sent: no active endpoint listened for this event. {canResend ? 'When one does, resend it.' : 'Add or resume an endpoint, then resend it.'}
      </div>
    )
  }
  // The list also has the deliveries of every resend, oldest first. Say so in
  // the header, or the number would look too high for one event.
  const replayCount = new Set(deliveries.filter(d => d.is_replay).map(d => d.event_id)).size
  return (
    <div className="px-6 py-4">
      <h3 className="text-xs font-semibold uppercase text-muted-foreground mb-3">
        {/* Say "deliveries" and not "attempts". A delivery that fails is tried
            several times, and attempt_count says how often. */}
        Delivery Timeline ({deliveries.length} {deliveries.length === 1 ? 'delivery' : 'deliveries'}
        {replayCount > 0 && ` · original + ${replayCount} ${replayCount === 1 ? 'resend' : 'resends'}`})
      </h3>
      <ol className="space-y-3">
        {deliveries.map((d, i) => (
          <li
            key={d.id}
            ref={i === firstHighlight ? highlightRef : undefined}
            className={
              'border rounded-md bg-card' +
              (highlightEventId && d.event_id === highlightEventId
                ? ' border-primary ring-2 ring-primary/40'
                : ' border-border')
            }
          >
            <DeliveryRow delivery={d} />
          </li>
        ))}
      </ol>
    </div>
  )
}

function DeliveryRow({ delivery }: { delivery: WebhookDeliveryView }) {
  const [showBody, setShowBody] = useState(false)
  return (
    <div className="p-3">
      <div className="flex items-start justify-between gap-4">
        <div className="min-w-0">
          <div className="flex items-center gap-2 flex-wrap">
            {/* attempt_no counts the deliveries of the event and its resends,
                to all endpoints. So write "Delivery #" and not "Attempt #",
                which would look like the tries for one endpoint. */}
            <span className="font-medium text-sm">Delivery #{delivery.attempt_no}</span>
            {/* With a status code or an error, it has been tried. */}
            <SharedStatusBadge status={webhookStatus(delivery.status, delivery.status_code > 0 || !!delivery.error)} />
            {delivery.is_replay && (
              <Badge variant="secondary" className="text-xs">Resent</Badge>
            )}
            {delivery.status_code > 0 && (
              <Badge variant="outline" className="font-mono text-xs">HTTP {delivery.status_code}</Badge>
            )}
          </div>
          {/* Show the address of the receiver, which the operator knows. The ID
              is in the tooltip, for support and the API. */}
          <div className="text-xs text-muted-foreground mt-1 break-all" title={delivery.endpoint_id}>
            <span className="font-mono">{delivery.endpoint_url || delivery.endpoint_id}</span>
            {delivery.endpoint_description && (
              <span className="ml-1">· {delivery.endpoint_description}</span>
            )}
          </div>
          <div className="text-xs text-muted-foreground mt-1" title={formatDateTime(delivery.attempted_at)}>
            attempted {timeAgo(delivery.attempted_at, wallClockNow())}
            {delivery.completed_at && (
              <>
                {' \u00b7 completed '}{timeAgo(delivery.completed_at, wallClockNow())}
              </>
            )}
            {delivery.next_retry_at && (
              <>
                {' \u00b7 next retry '}{timeUntil(delivery.next_retry_at, wallClockNow())}
              </>
            )}
          </div>
          {delivery.error && (
            <div className="text-xs text-destructive mt-1 break-words">
              {delivery.error}
            </div>
          )}
        </div>
        {(delivery.response_body || delivery.error) && (
          <Button
            variant="outline"
            size="sm"
            className="h-7 text-xs shrink-0"
            onClick={() => setShowBody(prev => !prev)}
          >
            {showBody ? 'Hide body' : 'Show body'}
          </Button>
        )}
      </div>
      {showBody && (delivery.response_body || delivery.error) && (
        <ScrollPane as="pre" className="mt-3 p-2 bg-muted rounded text-xs font-mono whitespace-pre-wrap break-all max-h-48">
          {delivery.response_body || delivery.error}
        </ScrollPane>
      )}
    </div>
  )
}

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
// Webhook deliveries are infrastructure egress, so their timestamps are
// genuinely wall-clock (wallClockNow), same family as the audit log and email
// outbox (ADR-030 forensic layer).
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
    // A pending event settles on the retry worker's cadence. A later page
    // stays still: each new event moves its rows down by one.
    refetchInterval: offset === 0 ? 10_000 : false,
    // The page before stays on screen until the next one is there.
    placeholderData: keepPreviousData,
  })
  const events = useMemo(() => data?.data ?? [], [data])
  const total = data?.total ?? 0
  // Resolve customer ids to display names for exactly the events on
  // screen (ids=). The old limit=100 page meant any event from a
  // customer past the 100th rendered a raw id forever (P11).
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
  const [expanded, setExpanded] = useState<string | null>(null)
  // Clone event id of the operator's most recent replay. The timeline
  // highlights and scrolls to its deliveries — in a family of 30+ rows
  // the just-created delivery lands at the BOTTOM of the chronological
  // list, off-screen, so without this the auto-expand shows everything
  // except the thing the operator just did.
  const [highlightEventId, setHighlightEventId] = useState<string | null>(null)
  const queryClient = useQueryClient()

  // Single-flight: event replay fans out to EVERY matching endpoint and mints
  // a fresh clone per call (no server dedup), so a double-click would send the
  // payload twice to every subscriber under distinct ids they can't collapse.
  const handleReplay = useSingleFlight(async (id: string) => {
    try {
      const res = await api.replayWebhookEventV2(id)
      // The server copies the event and queues it for every active endpoint
      // in this mode that listens for its type; status says when none does.
      const t = replayToast(res.status)
      toast[t.level](t.title, { description: t.description })
      // Expand the replayed row AND refetch its timeline. A timeline
      // that was already open holds a mounted query nothing else
      // invalidates \u2014 pre-fix it silently kept showing the pre-replay
      // family, so "watch the new attempt land" showed everything but.
      // Prefix-invalidate: every family member's timeline shows the
      // same stitched story, so all mounted copies must move together.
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
      {/* Same header + tab strip as /webhooks: Endpoints and Events are two
          tabs of ONE surface. This page owns the Events tab; selecting
          Endpoints navigates back. */}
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
                      onReplay={() => handleReplay(event.id)}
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

// EventRows renders the summary row + (when expanded) the per-attempt
// deliveries timeline. Split into its own component so each row can lazy-
// fetch its deliveries only when expanded — a page of events shouldn't fire a
// deliveries query for every row.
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
  onReplay: () => void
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
        </TableCell>
      </TableRow>
      {expanded && (
        <TableRow className="bg-muted/30">
          <TableCell colSpan={6} className="p-0">
            <DeliveryTimeline eventID={event.id} highlightEventId={highlightEventId} />
          </TableCell>
        </TableRow>
      )}
    </>
  )
}

// DeliveryTimeline fetches the per-attempt history for a given event and
// renders a stripped-down timeline. The diff view ("payload identical"
// flag) compares request_payload_sha256 across attempts — Stripe-style
// replays don't mutate the payload, so this collapses to "identical" in
// the common case.
function DeliveryTimeline({ eventID, highlightEventId }: { eventID: string; highlightEventId: string | null }) {
  const { data, isLoading, error, refetch } = useQuery({
    queryKey: ['webhook-deliveries', eventID],
    queryFn: () => api.listWebhookDeliveries(eventID),
    // The family keeps moving while the row is open: replay attempts
    // land async, and a pending delivery resolves on the retry worker's
    // 30s cadence. A mounted (= expanded) timeline polls so those flips
    // arrive without collapsing and re-expanding the row.
    refetchInterval: 5_000,
  })

  const deliveries = data?.deliveries ?? []
  // First delivery born from the operator's latest replay — the ring
  // marks all of them, the scroll goes to the first.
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
        No delivery attempts yet {'\u2014'} the event is queued.
      </div>
    )
  }
  // The timeline stitches the ORIGINAL event's deliveries together with
  // every replay clone's — one shared story, oldest first. Say so in the
  // header: a row whose own fan-out was 3 deliveries can legitimately
  // show a 30-row timeline once operators have replayed it, and an
  // unexplained count reads as a bug.
  const replayCount = new Set(deliveries.filter(d => d.is_replay).map(d => d.event_id)).size
  return (
    <div className="px-6 py-4">
      <h3 className="text-xs font-semibold uppercase text-muted-foreground mb-3">
        {/* "deliveries", not "attempts": each row is one delivery, whose own
            retry ladder can span up to 6 HTTP attempts (attempt_count). The
            old label under-counted reality by up to 6×. */}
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
            <DeliveryRow delivery={d} prevSha={i > 0 ? deliveries[i - 1].request_payload_sha256 : null} />
          </li>
        ))}
      </ol>
    </div>
  )
}

function DeliveryRow({
  delivery,
  prevSha,
}: {
  delivery: WebhookDeliveryView
  prevSha: string | null
}) {
  const [showBody, setShowBody] = useState(false)
  // Diff signal: identical vs different vs first attempt. We don't render
  // the actual JSON diff here (clones share an identical payload by
  // construction in v1); we render the verdict so the operator can spot
  // an unexpected payload mutation immediately.
  const diffLabel =
    prevSha == null ? 'first attempt'
      : prevSha === delivery.request_payload_sha256 ? 'payload identical to previous'
      : 'payload differs from previous'

  return (
    <div className="p-3">
      <div className="flex items-start justify-between gap-4">
        <div className="min-w-0">
          <div className="flex items-center gap-2 flex-wrap">
            {/* attempt_no is a global sequence across endpoints + replay
                clones — labeling it "Attempt #" implied per-endpoint
                numbering. "Delivery #" matches what the number actually
                counts. */}
            <span className="font-medium text-sm">Delivery #{delivery.attempt_no}</span>
            {/* Tried once it has a response code or an error. */}
            <SharedStatusBadge status={webhookStatus(delivery.status, delivery.status_code > 0 || !!delivery.error)} />
            {delivery.is_replay && (
              <Badge variant="secondary" className="text-xs">Resent</Badge>
            )}
            {delivery.status_code > 0 && (
              <Badge variant="outline" className="font-mono text-xs">HTTP {delivery.status_code}</Badge>
            )}
          </div>
          {/* Operator-first attribution: name the receiver by URL (and
              the operator's own description), not by an opaque id the
              endpoints page never displays. The id stays available on
              hover for support tickets / API cross-reference. */}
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
          <div className="text-xs text-muted-foreground mt-1">
            <span className="font-mono" title={delivery.request_payload_sha256}>
              {'sha256 '}{delivery.request_payload_sha256.slice(0, 16)}{'\u2026'}
            </span>
            {' \u00b7 '}{diffLabel}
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

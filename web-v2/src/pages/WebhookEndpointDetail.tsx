import { useRef, useState } from 'react'
import { genericStatus, webhookStatus } from '@/lib/statusLabels'
import { StatusBadge } from '@/components/StatusBadge'
import { usePageTitle } from '@/hooks/usePageTitle'
import { useNavigate, useParams } from 'react-router-dom'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { toast } from 'sonner'
import { ArrowLeft, ChevronDown, ChevronRight, Inbox, RefreshCw } from 'lucide-react'

import { api, type EndpointDelivery } from '@/lib/api'
// Webhook deliveries are infrastructure egress, so their timestamps are
// genuinely wall-clock, same family as the audit log and the events live
// tail (ADR-030 forensic layer).
import { timeAgo, timeUntil, wallClockNow } from '@/lib/effectiveNow'
import { showApiError } from '@/lib/formErrors'
import { pausedEndpointNotice, isAllEvents } from '@/lib/webhookNotices'
import { Tabs, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { LoadError } from '@/components/LoadError'
import { StaleNotice } from '@/components/StaleNotice'
import { Callout } from '@/components/Callout'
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
import { Card, CardContent } from '@/components/ui/card'
import {
  Pagination,
  PaginationContent,
  PaginationItem,
  PaginationNext,
  PaginationPrevious,
} from '@/components/ui/pagination'
import { cn } from '@/lib/utils'
import { EmptyState } from '@/components/EmptyState'
import { ScrollPane } from '@/components/ui/scroll-pane'
import { TableSkeleton } from '@/components/ui/TableSkeleton'
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from '@/components/ui/table'

// One receiver's delivery history — the drill-down behind the endpoints
// table's success-rate band. The events list answers "did business
// fact X propagate?"; this page answers the other operator question,
// "is MY receiver healthy, what's failing, and can I resend it?" —
// which is why replay here is scoped to this endpoint only.
// One page of deliveries.
const DELIVERIES_PAGE_SIZE = 50

export default function WebhookEndpointDetailPage() {
  usePageTitle('Webhook endpoint')
  const navigate = useNavigate()
  const { id } = useParams<{ id: string }>()
  const queryClient = useQueryClient()
  const [expanded, setExpanded] = useState<string | null>(null)
  const [replayingId, setReplayingId] = useState<string | null>(null)
  // Re-entrancy guard: `disabled` + the replayingId check only take effect
  // from the NEXT render, so two clicks dispatched in one tick both pass
  // them (the rotate handler on the endpoints page documents this race
  // double-firing for real). A ref updates synchronously and holds inside
  // the tick. Firing twice matters: each fire is a real outbound webhook.
  const replayInFlight = useRef(false)

  // The endpoint and one page of its deliveries. An unknown id 404s on
  // both instead of rendering an empty-but-healthy-looking history. The
  // endpoint's key sits under the endpoints list's key, so every change that
  // refreshes the list (Resume here; edit, pause or delete on the list page)
  // refreshes this read too.
  const endpointQuery = useQuery({
    queryKey: ['webhook-endpoints', id],
    queryFn: () => api.getWebhookEndpoint(id!),
    enabled: !!id,
  })
  const [offset, setOffset] = useState(0)
  const { data, isLoading, error: deliveriesError, refetch } = useQuery({
    queryKey: ['webhook-endpoint-deliveries', id, offset],
    queryFn: () => api.listWebhookEndpointDeliveries(id!, { limit: DELIVERIES_PAGE_SIZE, offset }),
    enabled: !!id,
    // A pending row's ladder resolves on the retry worker's cadence;
    // refetch keeps the page honest.
    refetchInterval: 10_000,
  })
  // Header numbers come from the SAME stats roll-up as the endpoints
  // table's band — all-time, completed-only denominator — so the page an
  // operator lands on can never contradict the band they clicked. The
  // delivery LIST below is one page; deriving the header from that window
  // would show green over a red band the moment the recent tail is
  // healthy.
  const { data: statsData } = useQuery({
    queryKey: ['webhook-endpoint-stats'],
    queryFn: () => api.getWebhookEndpointStats(),
    refetchInterval: 10_000,
  })

  const endpoint = endpointQuery.data
  // A read that never loaded shows its error in place of the page. A failed
  // refresh keeps what is shown, under a StaleNotice: the page polls every
  // 10 seconds, so one failed poll used to replace all of it.
  const loadError = (!endpoint && endpointQuery.error) || (!data && deliveriesError) || null
  const refreshError = !loadError && (endpointQuery.error ?? deliveriesError)
  const retry = () => { void endpointQuery.refetch(); void refetch() }
  const pausedNotice = pausedEndpointNotice(endpoint?.active, endpoint?.events)
  const deliveries = data?.data ?? []
  const totalDeliveries = data?.total ?? 0
  const stats = statsData?.data.find(s => s.endpoint_id === id)
  const completed = stats ? stats.succeeded + stats.failed : 0
  const pendingCount = stats ? stats.total_deliveries - completed : 0

  // Resume used to be reachable only from All endpoints → Edit → Active.
  // PATCH with just `active` leaves URL, events and secret as they are. The
  // confirm shows the URL, so a paused endpoint with a placeholder address
  // is not resumed by mistake.
  const [resuming, setResuming] = useState(false)
  const [confirmResume, setConfirmResume] = useState(false)
  const handleResume = async () => {
    if (!id || resuming) return
    setResuming(true)
    try {
      await api.updateWebhookEndpoint(id, { active: true })
      toast.success('Endpoint resumed')
      queryClient.invalidateQueries({ queryKey: ['webhook-endpoint-deliveries', id] })
      queryClient.invalidateQueries({ queryKey: ['webhook-endpoints'] })
    } catch (err) {
      showApiError(err, 'Failed to resume endpoint')
    } finally {
      setResuming(false)
    }
  }

  const handleReplay = async (d: EndpointDelivery) => {
    if (!id || replayInFlight.current) return
    replayInFlight.current = true
    setReplayingId(d.id)
    try {
      await api.replayWebhookDelivery(id, d.id)
      toast.success('Redelivery queued to this endpoint')
      queryClient.invalidateQueries({ queryKey: ['webhook-endpoint-deliveries', id] })
      queryClient.invalidateQueries({ queryKey: ['webhook-endpoint-stats'] })
    } catch (err) {
      showApiError(err, "Couldn't resend delivery")
    } finally {
      replayInFlight.current = false
      setReplayingId(null)
    }
  }

  return (
    <>
      {/* Same header + tab strip as /webhooks — this page is a drill-down
          of the Endpoints tab, not a third surface. */}
      <div>
        <h1 className="text-2xl font-semibold text-foreground">Webhooks</h1>
        <p className="text-sm text-muted-foreground mt-1">Hardcount calls a URL in your app when something happens, such as an invoice paid or a payment failed, so your app can react.</p>
      </div>

      <Tabs value="endpoints" onValueChange={(t) => { if (t === 'events') navigate('/webhooks/events') }} className="mt-6">
        <TabsList>
          <TabsTrigger value="endpoints">Endpoints</TabsTrigger>
          <TabsTrigger value="events">Events</TabsTrigger>
        </TabsList>
      </Tabs>

      <div className="mt-4">
        <Button variant="ghost" size="sm" className="text-muted-foreground -ml-2" onClick={() => navigate('/webhooks')}>
          <ArrowLeft size={14} className="mr-1" />
          All endpoints
        </Button>
      </div>

      {loadError ? (
        <Card className="mt-3">
          <CardContent className="p-0">
            <LoadError what="this endpoint" error={loadError} onRetry={retry} />
          </CardContent>
        </Card>
      ) : (
        <>
          {refreshError && <div className="mt-3"><StaleNotice what="this endpoint" onRetry={retry} /></div>}
          <div className="mt-3 flex flex-wrap items-center gap-x-3 gap-y-2">
            <span className="font-mono text-base text-foreground break-all">{endpoint?.url ?? '…'}</span>
            {endpoint && (
              <StatusBadge status={genericStatus(endpoint.active ? 'active' : 'paused')} />
            )}
          </div>
          {endpoint?.description && (
            <p className="text-sm text-muted-foreground mt-1">{endpoint.description}</p>
          )}
          {pausedNotice && (
            <Callout
              className="mt-3"
              title={pausedNotice.title}
              actions={
                <Button size="sm" variant="outline" onClick={() => setConfirmResume(true)} disabled={resuming}>
                  {resuming ? 'Resuming…' : 'Resume'}
                </Button>
              }
            >
              <p>{pausedNotice.body}</p>
            </Callout>
          )}
          {endpoint && (
            <div className="flex flex-wrap items-center gap-x-4 gap-y-1 mt-2 text-sm text-muted-foreground">
              <span>
                {completed === 0
                  ? 'Nothing completed yet'
                  : <>Success rate <span className={rateColor(stats?.success_rate ?? 0)}>{(stats?.success_rate ?? 0).toFixed(1)}%</span> over {completed} completed</>}
                {pendingCount > 0 && <> {'·'} {pendingCount} pending</>}
              </span>
              <span className="flex flex-wrap gap-1">
                {isAllEvents(endpoint.events)
                  ? <Badge variant="outline">all events</Badge>
                  : endpoint.events!.length === 0
                    ? <Badge variant="outline">no events</Badge>
                    : endpoint.events!.map(ev => <Badge key={ev} variant="outline">{ev}</Badge>)}
              </span>
            </div>
          )}

          <Card className="mt-4">
            <CardContent className="p-0">
              {isLoading ? (
                <TableSkeleton columns={6} />
              ) : deliveries.length === 0 ? (
                <EmptyState
                  icon={Inbox}
                  title="No deliveries yet"
                  description="Events matching this endpoint's subscriptions will appear here as they are delivered."
                />
              ) : (
                <Table>
                  <TableHeader>
                    <TableRow>
                      <TableHead className="w-8"></TableHead>
                      <TableHead>Event</TableHead>
                      <TableHead>Status</TableHead>
                      <TableHead>HTTP</TableHead>
                      <TableHead>Attempts</TableHead>
                      <TableHead>When</TableHead>
                      <TableHead className="text-right"></TableHead>
                    </TableRow>
                  </TableHeader>
                  <TableBody>
                    {deliveries.map(d => (
                      <DeliveryRows
                        key={d.id}
                        delivery={d}
                        expanded={expanded === d.id}
                        onToggle={() => setExpanded(expanded === d.id ? null : d.id)}
                        onReplay={() => handleReplay(d)}
                        replaying={replayingId === d.id}
                        replayDisabled={!!replayingId || !endpoint?.active}
                      />
                    ))}
                  </TableBody>
                </Table>
              )}
            </CardContent>
          </Card>
          {totalDeliveries > DELIVERIES_PAGE_SIZE && (
            <div className="mt-2 flex flex-wrap items-center justify-between gap-2">
              <p className="text-xs text-muted-foreground">
                Showing {offset + 1}{'\u2013'}{offset + deliveries.length} of {totalDeliveries} deliveries, newest first. The success rate above covers this endpoint's full history.
              </p>
              <Pagination className="mx-0 w-auto">
                <PaginationContent>
                  <PaginationItem>
                    <PaginationPrevious
                      onClick={() => setOffset(o => Math.max(0, o - DELIVERIES_PAGE_SIZE))}
                      className={cn(offset === 0 && 'pointer-events-none opacity-50')}
                    />
                  </PaginationItem>
                  <PaginationItem>
                    <PaginationNext
                      onClick={() => setOffset(o => o + DELIVERIES_PAGE_SIZE)}
                      className={cn(offset + DELIVERIES_PAGE_SIZE >= totalDeliveries && 'pointer-events-none opacity-50')}
                    />
                  </PaginationItem>
                </PaginationContent>
              </Pagination>
            </div>
          )}
        </>
      )}
      <AlertDialog open={confirmResume} onOpenChange={setConfirmResume}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Resume endpoint?</AlertDialogTitle>
            <AlertDialogDescription>
              Hardcount will send matching events to <span className="font-mono break-all">{endpoint?.url}</span>.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>Cancel</AlertDialogCancel>
            <AlertDialogAction onClick={() => { setConfirmResume(false); void handleResume() }}>Resume</AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </>
  )
}

function rateColor(rate: number) {
  return rate >= 95 ? 'text-success-foreground' : rate >= 70 ? 'text-warning-foreground' : 'text-danger-foreground'
}


function DeliveryRows({
  delivery: d,
  expanded,
  onToggle,
  onReplay,
  replaying,
  replayDisabled,
}: {
  delivery: EndpointDelivery
  expanded: boolean
  onToggle: () => void
  onReplay: () => void
  replaying: boolean
  replayDisabled: boolean
}) {
  return (
    <>
      <TableRow className="cursor-pointer" onClick={onToggle}>
        <TableCell className="text-muted-foreground">
          {expanded ? <ChevronDown size={14} /> : <ChevronRight size={14} />}
        </TableCell>
        <TableCell>
          <div className="flex items-center gap-2">
            <Badge variant="outline">{d.event_type}</Badge>
            {d.is_replay && <Badge variant="secondary">Resent</Badge>}
          </div>
          <div className="font-mono text-xs text-muted-foreground mt-0.5">{d.event_id}</div>
        </TableCell>
        <TableCell><StatusBadge status={webhookStatus(d.status, d.attempt_count > 0)} /></TableCell>
        <TableCell className="font-mono text-sm">
          {d.status_code > 0 ? d.status_code : '—'}
        </TableCell>
        <TableCell className="text-sm">
          {d.attempt_count}
          {d.status === 'pending' && d.next_retry_at && (
            <span className="text-xs text-muted-foreground"> {'·'} retry {timeUntil(d.next_retry_at, wallClockNow())}</span>
          )}
        </TableCell>
        <TableCell className="text-sm text-muted-foreground" title={d.created_at}>
          {timeAgo(d.created_at, wallClockNow())}
        </TableCell>
        {/* stopPropagation on the CELL: a disabled Button carries
            pointer-events-none, so clicks on it hit-test through to the
            cell — without this, pressing a disabled Replay would toggle
            the row expansion instead. The paused explanation lives in
            the page header (a tooltip on a disabled button never shows,
            for the same pointer-events reason). */}
        <TableCell className="text-right" onClick={(e) => e.stopPropagation()}>
          <Button
            variant="outline"
            size="sm"
            className="h-7 text-xs"
            disabled={replayDisabled}
            onClick={onReplay}
          >
            <RefreshCw size={12} className={replaying ? 'mr-1 animate-spin' : 'mr-1'} />
            {replaying ? 'Resending…' : 'Resend'}
          </Button>
        </TableCell>
      </TableRow>
      {expanded && (
        <TableRow>
          <TableCell colSpan={7} className="bg-muted/30">
            <div className="px-2 py-3 space-y-2 text-sm">
              {d.error && (
                <div>
                  <span className="text-xs font-semibold uppercase text-muted-foreground mr-2">Error</span>
                  <span className="text-destructive">{d.error}</span>
                </div>
              )}
              <div>
                <span className="text-xs font-semibold uppercase text-muted-foreground mr-2">Response body</span>
                {d.response_body ? (
                  <ScrollPane as="pre" className="mt-1 p-2 rounded bg-card border border-border font-mono text-xs whitespace-pre-wrap break-all max-h-48">
                    {d.response_body}
                  </ScrollPane>
                ) : (
                  <span className="text-muted-foreground">empty</span>
                )}
              </div>
              <div className="text-xs text-muted-foreground">
                Created {timeAgo(d.created_at, wallClockNow())}
                {d.completed_at && <> {'·'} completed {timeAgo(d.completed_at, wallClockNow())}</>}
                {d.is_replay && d.replay_of_event_id && (
                  <> {'·'} resend of <span className="font-mono">{d.replay_of_event_id}</span></>
                )}
              </div>
            </div>
          </TableCell>
        </TableRow>
      )}
    </>
  )
}

// Texts about webhooks that depend on the case.
//
// It does not import lib/api, so that it can be tested alone.

export interface ToastCopy {
  level: 'success' | 'warning'
  title: string
  description: string
}

// replayToast is the message after an event was sent again
// (webhook.Service.Replay). 'no_matching_endpoints' means that no active
// endpoint wants the event, so nothing was sent.
export function replayToast(status: string | undefined): ToastCopy {
  if (status === 'no_matching_endpoints') {
    return {
      level: 'warning',
      title: 'Event copied, not sent',
      description: 'No active endpoint listens for this event. Add or resume one, then resend.',
    }
  }
  return {
    level: 'success',
    title: 'Event resent',
    description: 'A copy is queued for every active endpoint that listens for it. Its deliveries show below.',
  }
}

// pausedEndpointNotice is the notice for a paused endpoint, or null if it is
// active. A paused endpoint gets no events, and a single delivery cannot be
// sent to it again. If it has no events in its list, because an upgrade removed
// them, starting it again is not enough. The notice then says to choose events
// first.
export function pausedEndpointNotice(active: boolean | undefined, events?: readonly string[] | null): { title: string; body: string } | null {
  if (active !== false) return null
  if (events && events.length === 0) {
    return {
      title: 'Endpoint paused',
      body: 'It lists no events: edit it to pick the events it gets, then resume it.',
    }
  }
  return {
    title: 'Endpoint paused',
    body: 'No events are sent here, and Resend is off, until you resume it.',
  }
}

// endpointSaveErrorTarget says where to show an error after saving. If the
// server refused the address, it goes below that field. Anything else is a
// message.
export function endpointSaveErrorTarget(err: unknown): 'url' | 'toast' {
  const field = (err as { field?: unknown } | null)?.field
  return field === 'url' ? 'url' : 'toast'
}

// isAllEvents says whether an endpoint gets every event, which is "*" in its
// list. An empty list means none. The server never saves one, but an upgrade
// can leave it, and then the endpoint is paused.
export function isAllEvents(events: readonly string[] | null | undefined): boolean {
  return !events || events.includes('*')
}

// Says whether a pane has more content above or below. macOS hides scrollbars,
// so without a sign at the edge a full pane looks as if its content ended
// there.

/** What is needed of an element that scrolls. */
export interface ScrollMetrics {
  scrollTop: number
  clientHeight: number
  scrollHeight: number
}

export interface ScrollEdges {
  /** There is more above. */
  top: boolean
  /** There is more below. */
  bottom: boolean
}

// With zoom, heights are not whole numbers, and at the very bottom they can
// differ a little. Without this, the shadow would stay.
const EPSILON = 1

export function scrollEdges(m: ScrollMetrics): ScrollEdges {
  // Everything fits, so there is nothing to scroll.
  if (m.scrollHeight <= m.clientHeight + EPSILON) {
    return { top: false, bottom: false }
  }
  return {
    top: m.scrollTop > EPSILON,
    bottom: m.scrollTop + m.clientHeight < m.scrollHeight - EPSILON,
  }
}

/**
 * scrollEdgeShadow returns the shadow for the edges that have more content, or
 * undefined if there is none. A shadow leaves the last row readable and fits
 * with a header that stays in place. Fading the content out would do neither.
 * It belongs to the pane and not to its content, so it does not scroll away.
 */
export function scrollEdgeShadow(edges: ScrollEdges): string | undefined {
  const parts: string[] = []
  if (edges.top) parts.push('inset 0 9px 7px -8px var(--scroll-shadow)')
  if (edges.bottom) parts.push('inset 0 -9px 7px -8px var(--scroll-shadow)')
  return parts.length ? parts.join(', ') : undefined
}

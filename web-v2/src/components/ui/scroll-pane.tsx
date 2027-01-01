import { useCallback, useEffect, useRef, useState, type ReactNode, type RefObject } from 'react'
import { cn } from '@/lib/utils'
import { scrollEdges, scrollEdgeShadow, type ScrollEdges } from '@/lib/scrollAffordance'

/**
 * ScrollPane is a part of the page that scrolls. Use it for all content, and
 * never overflow-y-auto by itself. eslint.config.js checks that.
 *
 * macOS shows a scrollbar only while the user scrolls. Without a hint, a list
 * that goes on below looks as if it ended there, and people think that the
 * rest does not exist. So ScrollPane draws a shadow at each edge that has more
 * behind it.
 *
 * Keep the shadow. A gradient over the content would have to match every
 * background, and a mask would fade a row or a header that stays in place.
 */
export function ScrollPane({
  children,
  className,
  as: Tag = 'div',
  ref: callerRef,
  ...rest
}: {
  children: ReactNode
  className?: string
  /**
   * The element to draw. Choose the one with the right meaning, such as nav or
   * ul.
   */
  as?: 'div' | 'nav' | 'ul' | 'pre' | 'main'
  /** The element, for a caller that scrolls it, such as Layout. */
  ref?: RefObject<HTMLElement | null>
} & React.HTMLAttributes<HTMLElement>) {
  const ownRef = useRef<HTMLElement | null>(null)
  const ref = callerRef ?? ownRef
  const [edges, setEdges] = useState<ScrollEdges>({ top: false, bottom: false })
  const sync = useCallback(() => {
    const el = ref.current
    if (!el) return
    setEdges(scrollEdges(el))
  }, [ref])

  useEffect(() => {
    sync()
    const el = ref.current
    if (!el) return
    // Watch the pane and its children. A new window size changes the first, and
    // a list that has loaded changes only the second. Watching one of them, the
    // shadow would stay wrong.
    const ro = new ResizeObserver(sync)
    ro.observe(el)
    for (const child of Array.from(el.children)) ro.observe(child)
    return () => ro.disconnect()
  }, [sync, children, ref])

  const shadow = scrollEdgeShadow(edges)

  return (
    <Tag
      // eslint-disable-next-line no-restricted-syntax -- this IS the primitive the gate points callers at
      ref={ref as never}
      onScroll={sync}
      className={cn('overflow-y-auto', className)}
      style={shadow ? { boxShadow: shadow } : undefined}
      {...rest}
    >
      {children}
    </Tag>
  )
}

import { RefreshCw } from 'lucide-react'

import { Button } from '@/components/ui/button'

// StaleNotice is one line above a page that had loaded and could not be
// refreshed. The page stays, because an error screen in its place would close
// an open dialog and lose what was typed. A page that never loaded shows
// LoadError.
export function StaleNotice({ what, onRetry }: { what: string; onRetry: () => void }) {
  return (
    <div role="status" className="mb-4 flex flex-wrap items-center gap-x-3 gap-y-1 rounded-lg border border-border bg-muted px-4 py-2 text-sm text-foreground">
      <RefreshCw size={14} className="text-muted-foreground" aria-hidden />
      <span>Couldn't refresh {what}. This is what was loaded before.</span>
      <Button variant="outline" size="xs" onClick={onRetry}>Retry</Button>
    </div>
  )
}

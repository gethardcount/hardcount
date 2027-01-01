import type { ReactNode } from 'react'

import { cn } from '@/lib/utils'

// DetailLayout is the body of a detail page. main is what the operator came
// for. rail is a narrow column on the right with details such as IDs and
// contacts, which goes below main on a small screen.
export function DetailLayout({ main, rail, className }: { main: ReactNode; rail?: ReactNode; className?: string }) {
  if (!rail) return <div className={cn('space-y-6', className)}>{main}</div>
  return (
    <div className={cn('grid grid-cols-1 gap-6 lg:grid-cols-[minmax(0,1fr)_320px]', className)}>
      <div className="min-w-0 space-y-6">{main}</div>
      <aside className="min-w-0 space-y-6">{rail}</aside>
    </div>
  )
}

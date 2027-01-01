import type { ReactNode } from 'react'
import { Link } from 'react-router-dom'
import { ArrowLeft } from 'lucide-react'

import { cn } from '@/lib/utils'

// PageHeader is the top of every page: a link back, the title with its badges,
// a line of facts (meta) and the actions. Give it at most one filled button.
// All others are outlined, or in a menu.
//
//   ← Customers
//   Globex Corporation  [Active]        [New invoice] [⋯]
//   globex · finance@globex.test · since Jul 13, 2026
export interface PageHeaderProps {
  title: ReactNode
  // The link back to the list ("← Customers"). Every detail page has it.
  back?: { to: string; label: string }
  // Badges after the title, such as the status.
  badges?: ReactNode
  // One gray line of facts below the title.
  meta?: ReactNode
  // A sentence about a list page ("Every invoice, newest first.").
  description?: ReactNode
  actions?: ReactNode
  className?: string
}

export function PageHeader({ title, back, badges, meta, description, actions, className }: PageHeaderProps) {
  return (
    <header className={cn('mb-6', className)}>
      {back && (
        <Link
          to={back.to}
          className="mb-3 inline-flex items-center gap-1 text-sm text-muted-foreground transition-colors hover:text-foreground"
        >
          <ArrowLeft size={14} aria-hidden />
          {back.label}
        </Link>
      )}
      <div className="flex flex-wrap items-start justify-between gap-x-6 gap-y-3">
        <div className="min-w-0 flex-1">
          <div className="flex flex-wrap items-center gap-2">
            <h1 className="truncate text-2xl font-semibold tracking-tight text-foreground">{title}</h1>
            {badges}
          </div>
          {meta && <div className="mt-1 flex flex-wrap items-center gap-x-2 gap-y-1 text-sm text-muted-foreground">{meta}</div>}
          {description && <p className="mt-1 max-w-3xl text-sm text-muted-foreground">{description}</p>}
        </div>
        {actions && <div className="flex shrink-0 flex-wrap items-center gap-2">{actions}</div>}
      </div>
    </header>
  )
}

// MetaSep is the dot between two facts of PageHeader.meta.
export function MetaSep() {
  return <span aria-hidden className="text-muted-foreground/50">·</span>
}

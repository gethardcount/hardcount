import type { ReactNode } from 'react'
import { Link } from 'react-router-dom'
import { ArrowRight } from 'lucide-react'
import { cn } from '@/lib/utils'

/**
 * Links to the next setup step, on the page where the step before it is done:
 * "Next: set your prices →". Show it only while that step is still to do
 * (useOnboardingSteps().stepLeft).
 */
export function NextStep({ to, children, className }: { to: string; children: ReactNode; className?: string }) {
  return (
    <Link
      to={to}
      className={cn('inline-flex items-center gap-1 text-sm font-medium text-primary hover:underline', className)}
    >
      Next: {children}
      <ArrowRight size={14} aria-hidden />
    </Link>
  )
}

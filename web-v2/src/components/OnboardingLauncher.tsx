import { useEffect, useState, type ReactNode } from 'react'
import { Link } from 'react-router-dom'
import { useQuery } from '@tanstack/react-query'
import { toast } from 'sonner'
import { Check, X, ChevronUp, ArrowRight } from 'lucide-react'
import { cn } from '@/lib/utils'
import { api } from '@/lib/api'
import { lowCreditHint, type SetupStep } from '@/lib/setupSteps'
import { useTenantSettings } from '@/hooks/useTenantSettings'
import {
  useOnboardingSteps, openSetupChecklist, onOpenSetupChecklist,
} from '@/hooks/useOnboardingSteps'
import { useAuth } from '@/contexts/AuthContext'
import { Card } from '@/components/ui/card'
import { ScrollPane } from '@/components/ui/scroll-pane'

// OnboardingLauncher is the "Setup n/N" row in the sidebar, which opens the
// checklist (SetupChecklistPanel). The panel is not part of it, because the
// sidebar is drawn twice, and on a phone the closed menu would take the panel
// off the screen with it. The row is hidden once all steps are done or the user
// has hidden the list (useOnboardingSteps).
export function OnboardingLauncher({ onOpen }: { onOpen?: () => void }) {
  const { complete, total, show } = useOnboardingSteps()
  if (!show) return null
  return (
    <button
      type="button"
      onClick={() => {
        onOpen?.()
        openSetupChecklist()
      }}
      aria-label={`Setup: ${complete} of ${total} complete. Open checklist.`}
      className="flex w-full items-center gap-3 rounded-md px-3 py-2 text-sm text-muted-foreground transition-colors hover:bg-sidebar-accent/50 hover:text-foreground"
    >
      <ProgressRing value={complete} max={total} />
      <span className="flex-1 text-left">Setup</span>
      <span className="text-xs tabular-nums">{complete}/{total}</span>
    </button>
  )
}

// The title of the list
const CHECKLIST_TITLE = 'Set up, in order'

// SetupChecklistPanel is the checklist that the sidebar row opens. The page
// beside it can still be used.
export function SetupChecklistPanel() {
  const [open, setOpen] = useState(false)
  const { steps, complete, total, show, setDismissed } = useOnboardingSteps()

  useEffect(() => onOpenSetupChecklist(() => setOpen(true)), [])

  // Close on Escape. The focus can leave the panel, because the page can still
  // be used.
  useEffect(() => {
    if (!open) return
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') setOpen(false)
    }
    document.addEventListener('keydown', onKey)
    return () => document.removeEventListener('keydown', onKey)
  }, [open])

  if (!show || !open) return null

  return (
    <div
      role="dialog"
      aria-labelledby="onboarding-launcher-title"
      // Beside the sidebar, and above the layer behind the phone menu.
      className="fixed bottom-4 left-4 z-50 w-[360px] max-w-[calc(100vw-2rem)] rounded-xl border border-border bg-card shadow-2xl md:left-64"
    >
      <ChecklistHeader titleId="onboarding-launcher-title" complete={complete} total={total}>
        <button
          type="button"
          onClick={() => setOpen(false)}
          aria-label="Collapse checklist"
          className="flex h-7 w-7 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-accent hover:text-foreground"
        >
          <ChevronUp size={14} className="rotate-180" aria-hidden />
        </button>
        <HideButton onHide={() => { setDismissed(true); setOpen(false) }} />
      </ChecklistHeader>
      <ScrollPane as="ul" className="max-h-[60vh] border-t border-border">
        <StepRows steps={steps} onNavigate={() => setOpen(false)} />
      </ScrollPane>
      <WebhookLine onNavigate={() => setOpen(false)} />
    </div>
  )
}

// SetupChecklistCard is the same list on the Home page, until setup is done or
// the operator hides it. intro goes above the list, such as the welcome on a
// new account.
export function SetupChecklistCard({ intro, className }: { intro?: ReactNode; className?: string }) {
  const { steps, complete, total, setDismissed } = useOnboardingSteps()
  return (
    <Card role="region" aria-labelledby="setup-card-title" className={cn('gap-0 py-0', className)}>
      {intro && <div className="px-4 pt-4">{intro}</div>}
      <ChecklistHeader titleId="setup-card-title" complete={complete} total={total}>
        <HideButton onHide={() => setDismissed(true)} />
      </ChecklistHeader>
      <ul className="border-t border-border">
        <StepRows steps={steps} />
      </ul>
      <WebhookLine />
    </Card>
  )
}

function ChecklistHeader({ titleId, complete, total, children }: {
  titleId: string; complete: number; total: number; children: ReactNode
}) {
  const { user } = useAuth()
  const percent = total > 0 ? (complete / total) * 100 : 0
  return (
    <>
      <div className="flex items-start gap-3 px-4 pt-4 pb-2">
        <div className="flex-1 min-w-0">
          <p id={titleId} className="text-sm font-semibold text-foreground">
            {CHECKLIST_TITLE}
          </p>
          {user && (
            <p className="mt-0.5 text-xs text-muted-foreground">
              {user.livemode
                ? "You're in live mode, so charges here are real."
                : "You're in test mode, so nothing here charges real money."}
            </p>
          )}
          <p className="mt-0.5 text-xs text-muted-foreground">
            <span className="tabular-nums">{complete} of {total}</span> complete
          </p>
        </div>
        <div className="flex shrink-0 items-center gap-1">{children}</div>
      </div>

      <div className="px-4 pb-3">
        <div
          className="h-1 overflow-hidden rounded-full bg-muted"
          role="progressbar"
          aria-valuenow={complete}
          aria-valuemin={0}
          aria-valuemax={total}
          aria-label="Setup progress"
        >
          <div
            className="h-full rounded-full bg-primary transition-[width] duration-300"
            style={{ width: `${percent}%` }}
          />
        </div>
      </div>
    </>
  )
}

function HideButton({ onHide }: { onHide: () => void }) {
  return (
    <button
      type="button"
      onClick={() => {
        onHide()
        // Say where to find the list again.
        toast('Setup checklist hidden', { description: 'Show it again from the account menu, under your email.' })
      }}
      aria-label="Hide setup checklist"
      className="flex h-7 w-7 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-accent hover:text-foreground"
    >
      <X size={14} aria-hidden />
    </button>
  )
}

// The steps in order. The first one that is not done is marked as next.
function StepRows({ steps, onNavigate }: { steps: SetupStep[]; onNavigate?: () => void }) {
  const next = steps.find(s => !s.done)
  return steps.map(step => (
    <StepRow key={step.key} step={step} isNext={step === next} onNavigate={onNavigate} />
  ))
}

// WebhookLine says what is missing before a webhook can report low credit, and
// nothing when an endpoint and a level are set. It is not a step of the list,
// because an operator can bill without a webhook.
function WebhookLine({ onNavigate }: { onNavigate?: () => void }) {
  // The Webhooks page refreshes every key that starts with 'webhook-endpoints',
  // and so also this one.
  const { data: endpoints } = useQuery({
    queryKey: ['webhook-endpoints', 'list'],
    queryFn: () => api.listWebhookEndpoints(),
  })
  const { data: settings } = useTenantSettings()
  const hint = lowCreditHint(endpoints?.data, settings && (settings.credit_balance_low_threshold_cents ?? null))
  if (!hint) return null
  const [to, text] = hint === 'add-endpoint'
    ? ['/webhooks', 'set up a webhook endpoint']
    : ['/settings?tab=invoicing', 'set the low-balance level']
  return (
    <p className="border-t border-border px-4 py-3 text-xs text-muted-foreground">
      To be told when a customer&apos;s credit runs low,{' '}
      <Link to={to} onClick={onNavigate} className="font-medium text-primary hover:underline">
        {text}
      </Link>.
    </p>
  )
}

function StepRow({
  step, isNext, onNavigate,
}: {
  step: SetupStep; isNext: boolean; onNavigate?: () => void
}) {
  const indicator = step.done ? (
    <span
      aria-label="done"
      className="flex h-5 w-5 shrink-0 items-center justify-center rounded-full bg-emerald-500/15 text-emerald-600 dark:text-emerald-400"
    >
      <Check size={12} aria-hidden />
    </span>
  ) : (
    <span
      aria-hidden
      className={cn(
        'flex h-5 w-5 shrink-0 items-center justify-center rounded-full border',
        isNext ? 'border-primary bg-primary/10' : 'border-border',
      )}
    >
      {isNext && <span className="h-1.5 w-1.5 rounded-full bg-primary" />}
    </span>
  )

  // With one action, the whole row is the link. With more, each action is a
  // link.
  const only = step.actions.length === 1 ? step.actions[0] : undefined

  const body = (
    <div
      className={cn(
        'flex items-center gap-3 border-b border-border px-4 py-3 transition-colors last:border-b-0',
        !step.done && only && 'hover:bg-accent/40',
        isNext && 'bg-primary/[0.04]',
      )}
    >
      {indicator}
      <div className="min-w-0 flex-1">
        <p className={cn(
          'text-sm font-medium',
          step.done ? 'text-muted-foreground line-through decoration-muted-foreground/40' : 'text-foreground',
        )}>
          {step.label}
          {step.optional && <span className="ml-1.5 text-xs font-normal text-muted-foreground">Optional</span>}
        </p>
        {/* Show what every step is for, not only for the next one. */}
        <p className="mt-0.5 text-xs text-muted-foreground">{step.desc}</p>
        {!step.done && !only && (
          <p className="mt-1.5 flex flex-wrap gap-x-4 gap-y-1 text-xs font-medium">
            {step.actions.map(a => (
              <Link key={a.to} to={a.to} onClick={onNavigate} className="text-primary hover:underline">
                {a.label}
              </Link>
            ))}
          </p>
        )}
      </div>
      {isNext && only && (
        <span className="flex shrink-0 items-center gap-1 text-xs font-medium text-primary">
          {only.label}
          <ArrowRight size={12} aria-hidden />
        </span>
      )}
    </div>
  )

  return !step.done && only ? (
    <li>
      <Link to={only.to} onClick={onNavigate}>{body}</Link>
    </li>
  ) : (
    <li>{body}</li>
  )
}

function ProgressRing({
  value, max, size = 18, stroke = 2,
}: {
  value: number; max: number; size?: number; stroke?: number
}) {
  const radius = (size - stroke) / 2
  const circumference = 2 * Math.PI * radius
  const progress = max > 0 ? value / max : 0
  const offset = circumference * (1 - progress)
  return (
    <svg width={size} height={size} viewBox={`0 0 ${size} ${size}`} className="shrink-0" aria-hidden>
      <circle
        cx={size / 2}
        cy={size / 2}
        r={radius}
        fill="none"
        strokeWidth={stroke}
        className="stroke-muted"
      />
      <circle
        cx={size / 2}
        cy={size / 2}
        r={radius}
        fill="none"
        strokeWidth={stroke}
        strokeLinecap="round"
        strokeDasharray={circumference}
        strokeDashoffset={offset}
        className="stroke-primary transition-[stroke-dashoffset] duration-300"
        transform={`rotate(-90 ${size / 2} ${size / 2})`}
      />
    </svg>
  )
}

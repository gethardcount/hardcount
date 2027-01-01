import { Suspense, useState, useEffect, useLayoutEffect, useMemo, useRef } from 'react'
import { listPathFor } from '@/lib/modeSwitch'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { Link, Outlet, useLocation, useNavigate } from 'react-router-dom'
import {
  LogOut, AlertTriangle, Menu, X,
  Sun, Moon, Search, ChevronsUpDown, MessageSquareWarning, Loader2,
  FlaskConical, ListChecks,
  type LucideIcon,
} from 'lucide-react'
import { toast } from 'sonner'
import { useDarkMode } from '@/hooks/useDarkMode'
import { cn } from '@/lib/utils'
import { CONTENT_BAND } from '@/lib/contentBand'
import { api } from '@/lib/api'
import { getLastRequestId } from '@/lib/lastRequestId'
import { useAuth } from '@/contexts/AuthContext'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import { CommandPalette } from '@/components/CommandPalette'
import { AccountSettingsGate } from '@/components/AccountSettingsGate'
import { isNavActive, NAV_SECTIONS, SETTINGS_NAV } from '@/lib/navigation'
import { HardcountLogo } from '@/components/HardcountLogo'
import { OnboardingLauncher, SetupChecklistPanel } from '@/components/OnboardingLauncher'
import { useOnboardingSteps } from '@/hooks/useOnboardingSteps'
import { liveStripeBanner } from '@/lib/stripeVerify'
import { ScrollPane } from '@/components/ui/scroll-pane'
import { DiscardChangesDialog, hasUnsavedChanges } from '@/components/UnsavedChangesGuard'

type NavItem = { to: string; icon: LucideIcon; label: string }

function NavLink({
  item, pathname, onClick, count,
}: {
  item: NavItem & { owns?: string[] }; pathname: string; onClick?: () => void; count?: number
}) {
  const { to, icon: Icon, label } = item
  // A detail page marks its section too, such as /customers/:id for Customers.
  // Pricing also has /plans/:id and /meters/:id.
  const active = isNavActive({ ...item, hint: '' }, pathname)
  return (
    <div>
    <Tooltip>
      <TooltipTrigger
        render={
          <Link
            to={to}
            onClick={onClick}
            aria-current={active ? 'page' : undefined}
            className={cn(
              'flex items-center gap-3 px-3 py-2 rounded-md text-sm transition-all duration-150 relative',
              active
                ? 'bg-sidebar-accent text-sidebar-accent-foreground font-medium'
                : 'text-muted-foreground hover:text-foreground hover:bg-sidebar-accent/50 hover:translate-x-0.5'
            )}
          />
        }
      >
          {active && (
            <span className="absolute left-0 top-1.5 bottom-1.5 w-[2px] rounded-r bg-sidebar-primary" />
          )}
          <div className="flex items-center justify-between w-full">
            <div className="flex items-center gap-3">
              <Icon size={18} />
              {label}
            </div>
            {count != null && count > 0 && (
              <span className="text-2xs font-medium rounded-full px-1.5 min-w-[18px] text-center bg-muted text-muted-foreground border border-border">
                {count}
              </span>
            )}
          </div>
      </TooltipTrigger>
      <TooltipContent side="right" className="md:hidden">
        {label}
      </TooltipContent>
    </Tooltip>
    </div>
  )
}

// ModeToggle switches the dashboard between test and live, without signing out
// (POST /v1/auth/mode). The server saves the mode on the session, so every
// later request uses it.
//
// It must be shown in both modes. In the menu part that only test mode has, it
// would be gone in live mode, with no way back.
function ModeToggle({ livemode, busy, onToggle }: { livemode: boolean; busy: boolean; onToggle: () => void }) {
  // Where the thumb is drawn: at the clicked side at once, before the server
  // has answered. When the mode changes, the whole page is built anew, this
  // component too. If the thumb waited for that, nobody would see it move.
  //
  // It takes 200ms to move. AuthContext.setMode waits at least 240ms before it
  // changes the mode, so that the thumb arrives first. Change the two times
  // together.
  const [pending, setPending] = useState<boolean | null>(null)
  // If the switch failed, move the thumb back. This runs during the render, as
  // React advises for state that follows a prop. After a success the component
  // is new and needs no reset.
  if (pending !== null && !busy && livemode !== pending) setPending(null)
  const visual = pending ?? livemode

  const segment = (target: boolean, label: 'Test' | 'Live', activeText: string) => {
    const active = visual === target
    return (
      <button
        type="button"
        role="radio"
        aria-checked={livemode === target}
        aria-label={`${label} mode`}
        disabled={busy || livemode === target}
        onClick={() => {
          if (livemode !== target && !busy) {
            setPending(target)
            onToggle()
          }
        }}
        className={cn(
          // The labels are above the thumb (z-10), which slides under them.
          'relative z-10 flex flex-1 items-center justify-center gap-1.5 rounded-md px-3 py-1.5 text-xs font-medium transition-colors duration-200',
          active ? activeText : 'text-muted-foreground hover:text-foreground cursor-pointer',
          busy && !active && 'opacity-50 cursor-not-allowed',
        )}
      >
        {busy && active ? (
          // The spinner is on the side that was clicked.
          <Loader2 size={11} className="animate-spin" aria-hidden="true" />
        ) : (
          <span
            className={cn(
              'h-1.5 w-1.5 rounded-full transition-colors duration-200',
              active ? (label === 'Live' ? 'bg-emerald-500' : 'bg-amber-500') : 'bg-muted-foreground/40',
              // The dot pulses in live mode, where money moves, unless the user
              // prefers reduced motion.
              active && label === 'Live' && 'animate-pulse motion-reduce:animate-none',
            )}
          />
        )}
        {label}
      </button>
    )
  }
  return (
    <div role="radiogroup" aria-label="Test or live mode" className="relative flex w-full items-center rounded-lg bg-muted/60 p-1">
      {/* The thumb: half as wide as the track, so moving it by its own width
          brings it to the other side. It follows visual, which changes at the
          click. In test mode it has the colors of the test banner. */}
      <span
        aria-hidden="true"
        className={cn(
          'absolute left-1 top-1 bottom-1 w-[calc(50%-4px)] rounded-md shadow-sm ring-1',
          'transition-[transform,background-color] duration-200 ease-out motion-reduce:transition-none',
          visual ? 'translate-x-full bg-card ring-black/5 dark:ring-white/10' : 'bg-test-mode ring-test-mode-border',
        )}
      />
      {segment(false, 'Test', 'text-test-mode-foreground')}
      {segment(true, 'Live', 'text-emerald-700 dark:text-emerald-400')}
    </div>
  )
}


// The query parameters that stay when the mode is switched, because they choose
// a view and not a row (handleToggleMode).
const MODE_INDEPENDENT_PARAMS = ['tab'] as const

// The frame of every signed-in page: the sidebar, the banners and the top bar
// on a phone. main.tsx draws it once around those pages, so it stays when the
// operator goes to another page.
export function Layout() {
  const location = useLocation()
  const navigate = useNavigate()
  const queryClient = useQueryClient()
  const mainRef = useRef<HTMLElement | null>(null)
  const [sidebarOpen, setSidebarOpen] = useState(false)
  // Close the phone menu when the page changes, also with the browser's Back
  // button. This runs during the render, as React advises for state that
  // follows a prop.
  const [menuPath, setMenuPath] = useState(location.pathname)
  if (menuPath !== location.pathname) {
    setMenuPath(location.pathname)
    setSidebarOpen(false)
  }
  // Start a new page at its top, because the pane stays from the page before.
  useLayoutEffect(() => {
    mainRef.current?.scrollTo({ top: 0 })
  }, [location.pathname])
  // When the page changes, refresh what is on screen and out of date: the
  // counts in the sidebar, the setup checklist and the settings. This runs
  // after the old page's queries have stopped. It does not cancel what the new
  // page is already loading.
  useEffect(() => {
    void queryClient.refetchQueries({ type: 'active', stale: true }, { cancelRefetch: false })
  }, [location.pathname, queryClient])
  const [commandOpen, setCommandOpen] = useState(false)
  const { dark, toggle: toggleDark } = useDarkMode()
  const { user, logout, setMode } = useAuth()
  const [modeBusy, setModeBusy] = useState(false)
  // Switching the mode builds the page anew, so ask first if it has unsaved
  // changes.
  const [confirmModeSwitch, setConfirmModeSwitch] = useState(false)
  const requestToggleMode = () => {
    if (hasUnsavedChanges()) setConfirmModeSwitch(true)
    else void handleToggleMode()
  }
  const handleToggleMode = async () => {
    if (!user || modeBusy) return
    const next = !user.livemode
    setModeBusy(true)
    try {
      await setMode(next)
      toast.success(next ? 'Switched to live mode' : 'Switched to test mode')
      // A customer or an invoice exists in one mode only. So go from its page
      // to the list (listPathFor). The page itself could not be loaded in the
      // other mode.
      const list = listPathFor(location.pathname)
      if (list) {
        navigate(list, { replace: true })
        return
      }
      // Drop the query parameters that belong to one mode. The customer in
      // ?customer= does not exist in the other, and ?page= may be past its last
      // page. Keep those that only choose a view (MODE_INDEPENDENT_PARAMS),
      // such as ?tab=, so that the operator can compare the same tab in both
      // modes.
      if (location.search) {
        const kept = new URLSearchParams()
        const current = new URLSearchParams(location.search)
        for (const name of MODE_INDEPENDENT_PARAMS) {
          const value = current.get(name)
          if (value !== null) kept.set(name, value)
        }
        const search = kept.toString()
        if (search !== current.toString()) {
          navigate({ pathname: location.pathname, search: search ? `?${search}` : '' }, { replace: true })
        }
      }
    } catch (err) {
      const msg = err instanceof Error ? err.message : 'Failed to switch mode'
      toast.error(msg)
    } finally {
      setModeBusy(false)
    }
  }
  // Says whether live mode has no working Stripe key. The setup checklist uses
  // the same hook, and React Query then loads the data only once.
  const { liveStripe, offerShowAgain: offerShowChecklist, setDismissed: setChecklistHidden } = useOnboardingSteps()
  const liveBanner = liveStripeBanner(liveStripe)

  const handleLogout = async () => {
    try {
      await logout()
    } catch {
      toast.error("Couldn't sign out. You are still signed in. Try again.")
      return
    }
    navigate('/login', { replace: true })
  }

  // Cmd+K or Ctrl+K opens the search.
  useEffect(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && e.key === 'k') {
        e.preventDefault()
        setCommandOpen(prev => !prev)
      }
    }
    document.addEventListener('keydown', onKeyDown)
    return () => document.removeEventListener('keydown', onKeyDown)
  }, [])

  // The number of open invoices in the sidebar. It may be a little old. It is
  // refreshed when the page changes.
  const analyticsQuery = useQuery({
    queryKey: ['layout', 'analytics-overview'],
    queryFn: () => api.getAnalyticsOverview(),
  })
  const navCounts = useMemo<Record<string, number>>(() => {
    const ov = analyticsQuery.data
    if (!ov) return {}
    const counts: Record<string, number> = {}
    if (ov.open_invoices > 0) counts['/invoices'] = ov.open_invoices
    return counts
  }, [analyticsQuery.data])

  const closeSidebar = () => setSidebarOpen(false)

  // Escape closes the phone menu.
  useEffect(() => {
    if (!sidebarOpen) return
    const onKey = (e: KeyboardEvent) => { if (e.key === 'Escape') setSidebarOpen(false) }
    document.addEventListener('keydown', onKey)
    return () => document.removeEventListener('keydown', onKey)
  }, [sidebarOpen])

  const sidebarContent = (
    <>
      {/* Header */}
      <div className="p-4 border-b border-border flex items-center justify-between">
        <HardcountLogo size="sm" />
        <button
          onClick={closeSidebar}
          aria-label="Close menu"
          className="md:hidden text-muted-foreground hover:text-foreground"
        >
          <X size={20} />
        </button>
      </div>

      {/* The mode switch, at the top, where people look for it */}
      {user && (
        <div className="px-3 pt-3">
          <ModeToggle
            livemode={user.livemode}
            busy={modeBusy}
            onToggle={requestToggleMode}
          />
        </div>
      )}

      {/* Search */}
      <div className="px-3 pt-3">
        <button
          onClick={() => setCommandOpen(true)}
          className="w-full flex items-center gap-2 px-3 py-2 bg-muted rounded-md text-sm text-muted-foreground hover:bg-accent transition-colors"
        >
          <Search size={14} />
          <span className="flex-1 text-left">Search...</span>
          {/* Show the shortcut only where there is a keyboard, so not in the
              phone menu. */}
          <kbd className="hidden md:inline text-[11px] bg-background px-1.5 py-0.5 rounded border border-border font-medium text-muted-foreground">
            {navigator.platform?.includes('Mac') ? '\u2318' : 'Ctrl+'}K
          </kbd>
        </button>
      </div>

      <ScrollPane as="nav" aria-label="Main navigation" className="flex-1 min-h-0 p-3 space-y-1">
        {NAV_SECTIONS.map(section => (
          <div key={section.title ?? 'top'} className="space-y-0.5">
            {section.title && (
              <p className="px-3 pt-4 pb-1 text-2xs font-medium uppercase tracking-wider text-muted-foreground">
                {section.title}
              </p>
            )}
            {section.items.map(item => (
              <NavLink
                key={item.to}
                item={item}
                pathname={location.pathname}
                onClick={closeSidebar}
                count={navCounts[item.to]}
              />
            ))}
          </div>
        ))}
      </ScrollPane>

      {/* The account menu */}
      <div className="space-y-0.5 border-t border-border p-2">
        {/* The setup progress is a row here. Floating over the page, it would
            cover buttons and table rows. */}
        <OnboardingLauncher onOpen={closeSidebar} />
        <NavLink item={SETTINGS_NAV} pathname={location.pathname} onClick={closeSidebar} />
        {user && (
          <DropdownMenu>
            <DropdownMenuTrigger
              aria-label="Account menu"
              className="w-full flex items-center gap-2 rounded-md px-2 py-1.5 text-left hover:bg-accent data-[popup-open]:bg-accent outline-none focus-visible:ring-2 focus-visible:ring-ring transition-colors"
            >
              <div
                aria-hidden="true"
                className="h-7 w-7 shrink-0 rounded-full bg-gradient-to-br from-primary/25 to-primary/5 ring-1 ring-primary/20 text-primary flex items-center justify-center text-xs font-semibold"
              >
                {(user.email || 'U').charAt(0).toUpperCase()}
              </div>
              <p className="text-xs text-foreground truncate flex-1 min-w-0" title={user.email}>
                {user.email}
              </p>
              <ChevronsUpDown size={14} className="shrink-0 text-muted-foreground" aria-hidden="true" />
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end" side="top" sideOffset={8} className="w-60">
              <div className="flex items-center gap-2.5 px-2 py-2">
                <div
                  aria-hidden="true"
                  className="h-9 w-9 shrink-0 rounded-full bg-gradient-to-br from-primary/25 to-primary/5 ring-1 ring-primary/20 text-primary flex items-center justify-center text-sm font-semibold"
                >
                  {(user.email || 'U').charAt(0).toUpperCase()}
                </div>
                <div className="flex-1 min-w-0">
                  <p className="text-sm font-medium text-foreground truncate" title={user.email}>
                    {user.email}
                  </p>
                  <p className="text-[11px] text-muted-foreground">
                    {user.livemode ? 'Live mode' : 'Test mode'}
                  </p>
                </div>
              </div>
              <DropdownMenuSeparator />
              <DropdownMenuItem
                onClick={() => {
                  // Opens a new GitHub issue with some text filled in. Read the
                  // request ID at the click, to have the newest. The issue is
                  // public, so never add the tenant's ID or the dashboard's
                  // address.
                  const requestId = getLastRequestId()
                  const body =
                    `What happened:\n\n\n` +
                    `--- context ---\n` +
                    `user_agent: ${navigator.userAgent}\n` +
                    (requestId ? `request_id: ${requestId}\n` : '')
                  window.open(
                    `https://github.com/gethardcount/hardcount/issues/new?body=${encodeURIComponent(body)}`,
                    '_blank',
                    'noopener,noreferrer',
                  )
                }}
              >
                <MessageSquareWarning />
                <span>Report an issue</span>
              </DropdownMenuItem>
              {/* Brings the setup checklist back after it was hidden. It is
                  left out once every step is done. */}
              {offerShowChecklist && (
                <DropdownMenuItem onClick={() => setChecklistHidden(false)}>
                  <ListChecks />
                  <span>Show setup checklist</span>
                </DropdownMenuItem>
              )}
              <DropdownMenuSeparator />
              <DropdownMenuItem onClick={toggleDark}>
                {dark ? <Sun /> : <Moon />}
                <span>{dark ? 'Light mode' : 'Dark mode'}</span>
              </DropdownMenuItem>
              <DropdownMenuSeparator />
              <DropdownMenuItem variant="destructive" onClick={handleLogout}>
                <LogOut />
                <span>Sign out</span>
              </DropdownMenuItem>
              <DropdownMenuSeparator />
              <div className="px-2 py-1.5 text-[10px] text-muted-foreground tracking-wide">
                Hardcount
              </div>
            </DropdownMenuContent>
          </DropdownMenu>
        )}
      </div>
    </>
  )

  return (
    <div className="flex h-screen">
      {/* Dark layer behind the phone menu */}
      {sidebarOpen && (
        <div
          className="fixed inset-0 bg-black/20 backdrop-blur-sm z-30 md:hidden"
          onClick={closeSidebar}
        />
      )}

      {/* The setup checklist's panel. It is here because the sidebar is drawn
          twice. */}
      <SetupChecklistPanel />

      {/* Sidebar on a wide screen */}
      <aside className="hidden md:flex w-60 bg-card border-r border-border flex-col shrink-0">
        {sidebarContent}
      </aside>

      {/* Sidebar on a phone */}
      {/* When closed, the menu is only moved off the screen. inert then keeps
          the Tab key out of it. Otherwise a user could reach and press the mode
          switch without seeing it. */}
      <aside
        inert={!sidebarOpen}
        className={cn(
          'fixed inset-y-0 left-0 z-40 w-60 bg-card border-r border-border flex flex-col transition-transform duration-200 md:hidden',
          sidebarOpen ? 'translate-x-0' : '-translate-x-full'
        )}
      >
        {sidebarContent}
      </aside>

      {/* The page itself. Use ScrollPane, because the window never scrolls
          here, and macOS hides scrollbars. Without its shadow, nothing would
          show that the page goes on below. */}
      <ScrollPane as="main" ref={mainRef} className="flex-1 bg-background">
        {/* The banner and the top bar stay in place while the page scrolls, so
            that the operator always sees which mode they are in. */}
        <div className="sticky top-0 z-20">
          {/* Live mode cannot charge cards, because the Stripe key is missing
              or refused (liveStripeBanner). The banner cannot be closed,
              because only Settings fixes it. */}
          {user && user.livemode && liveBanner && (
            <div
              role="alert"
              className="flex items-center justify-center gap-2 bg-destructive px-4 py-1.5 text-xs font-medium text-destructive-foreground"
            >
              <AlertTriangle size={14} aria-hidden="true" />
              <span>
                <strong className="font-semibold">Live mode:</strong> {liveBanner.text}
              </span>
              <Link
                to="/settings?tab=payments"
                className="ml-1 underline decoration-destructive-foreground/50 underline-offset-2 hover:decoration-destructive-foreground"
              >
                {liveBanner.cta}
              </Link>
            </div>
          )}
          {/* The test mode banner. Test mode is normal, so the banner has a
              pale color and a flask. The warning colors and the warning
              triangle are only for real problems. */}
          {user && !user.livemode && (
            <div
              role="status"
              aria-live="polite"
              className="flex items-center justify-center gap-2 border-b border-test-mode-border bg-test-mode px-4 py-1.5 text-xs font-medium text-test-mode-foreground"
            >
              <FlaskConical size={14} aria-hidden="true" />
              <span>
                <strong className="font-semibold">Test mode.</strong> You're viewing test data. No real money moves.
              </span>
            </div>
          )}
          {/* The top bar, only on a phone: the menu button and the logo */}
          <div className="md:hidden border-b border-border bg-card">
            <div className={cn(CONTENT_BAND, 'flex items-center gap-3 px-4 py-3')}>
              <button
                onClick={() => setSidebarOpen(true)}
                aria-label="Open menu"
                className="text-muted-foreground hover:text-foreground"
              >
                <Menu size={22} />
              </button>
              <HardcountLogo size="sm" />
            </div>
          </div>
        </div>
        <div className={cn(CONTENT_BAND, 'p-4 md:p-8')}>
          {/* Show a spinner inside the frame while the page's code or the
              account settings load. The page needs the settings for the time
              zone and the currency. */}
          <AccountSettingsGate>
            <Suspense
              fallback={
                <div role="status" aria-label="Loading page" className="flex justify-center py-16">
                  <div className="animate-spin h-8 w-8 border-2 border-primary border-t-transparent rounded-full" />
                </div>
              }
            >
              <Outlet />
            </Suspense>
          </AccountSettingsGate>
        </div>
      </ScrollPane>

      {/* Search */}
      <CommandPalette open={commandOpen} onClose={() => setCommandOpen(false)} />
      {/* Not in sidebarContent, which is drawn twice. */}
      {user && (
        <DiscardChangesDialog
          open={confirmModeSwitch}
          why={`Switching to ${user.livemode ? 'test' : 'live'} mode reloads it, so they are lost.`}
          onKeep={() => setConfirmModeSwitch(false)}
          onDiscard={() => { setConfirmModeSwitch(false); void handleToggleMode() }}
        />
      )}
    </div>
  )
}

import { StrictMode, lazy, Suspense, Component } from 'react'
import type { ReactNode, ErrorInfo } from 'react'
import { createRoot } from 'react-dom/client'
import { createBrowserRouter, createRoutesFromElements, RouterProvider, Route, Navigate, Outlet, useLocation, useRouteError } from 'react-router-dom'
import { returnPath } from '@/lib/returnPath'
import { LoadError } from '@/components/LoadError'
import { Toaster } from '@/components/ui/sonner'
import { TooltipProvider } from '@/components/ui/tooltip'
import { AuthProvider, useAuth } from '@/contexts/AuthContext'
import { ModeAwareQueryProvider } from '@/contexts/QueryProvider'
import '@fontsource-variable/geist/index.css'
import '@fontsource-variable/geist-mono/index.css'
import './index.css'

// Error Boundary
class ErrorBoundary extends Component<
  { children: ReactNode },
  { hasError: boolean; error?: Error }
> {
  state = { hasError: false, error: undefined as Error | undefined }

  static getDerivedStateFromError(error: Error) {
    return { hasError: true, error }
  }

  componentDidCatch(error: Error, info: ErrorInfo) {
    console.error('ErrorBoundary:', error, info)
  }

  render() {
    if (this.state.hasError) {
      return <ErrorFallback message={this.state.error?.message} />
    }
    return this.props.children
  }
}

function ErrorFallback({ message }: { message?: string }) {
  // The raw error means nothing to an operator, so it goes into Details, for
  // support. After an upgrade an old page can fail to load its code. That ends
  // here too, and a reload fixes it.
  const raw = message
  return (
    <div className="min-h-screen flex items-center justify-center p-8 bg-background">
      <div className="text-center max-w-md">
        <h1 className="text-lg font-semibold mb-2 text-foreground">This page hit an error</h1>
        <p className="text-sm text-muted-foreground mb-4">
          Reload to try again. If it keeps happening, send the details below to support.
        </p>
        <div className="flex items-center justify-center gap-2">
          <button
            onClick={() => window.location.reload()}
            className="px-4 py-2 bg-primary text-primary-foreground rounded-lg text-sm"
          >
            Reload page
          </button>
          <button
            onClick={() => { window.location.href = '/' }}
            className="px-4 py-2 border border-border text-foreground rounded-lg text-sm"
          >
            Go to Dashboard
          </button>
        </div>
        {raw && (
          <details className="mt-4 text-left text-xs text-muted-foreground">
            <summary className="cursor-pointer text-center hover:text-foreground">Details</summary>
            <pre className="mt-2 whitespace-pre-wrap break-words rounded bg-muted p-2 font-mono text-[11px]">{raw}</pre>
          </details>
        )}
      </div>
    </div>
  )
}

// The router catches an error before ErrorBoundary does, so show the same
// screen here.
function RouteError() {
  const error = useRouteError()
  return <ErrorFallback message={error instanceof Error ? error.message : undefined} />
}

function ProtectedRoute({ children }: { children: ReactNode }) {
  const { user, loading, checkError, refresh } = useAuth()
  const location = useLocation()
  if (loading) {
    return (
      <div className="min-h-screen flex items-center justify-center">
        <div className="animate-spin h-8 w-8 border-2 border-primary border-t-transparent rounded-full" />
      </div>
    )
  }
  if (checkError) {
    return (
      <div className="min-h-screen flex items-center justify-center">
        <LoadError what="your session" error={checkError} onRetry={() => void refresh()} />
      </div>
    )
  }
  if (!user) {
    // Save the address, so that the sign-in goes back to it.
    return <Navigate to="/login" replace state={{ from: location.pathname + location.search }} />
  }
  return <>{children}</>
}

// The reverse of ProtectedRoute, for the sign-in and forgot-password pages. A
// user who is signed in goes to the dashboard. The reset-password page does not
// use it, because its link can be for another account.
function PublicOnlyRoute({ children }: { children: ReactNode }) {
  const { user, loading } = useAuth()
  const location = useLocation()
  if (loading) {
    return (
      <div className="min-h-screen flex items-center justify-center">
        <div className="animate-spin h-8 w-8 border-2 border-primary border-t-transparent rounded-full" />
      </div>
    )
  }
  if (user) {
    return <Navigate to={returnPath(location.state)} replace />
  }
  return <>{children}</>
}

// Load each page's code only when it is opened. Layout too: the public pages do
// not need it, and it is about 55 kB.
const Layout = lazy(() => import('@/components/Layout').then(m => ({ default: m.Layout })))
const LoginPage = lazy(() => import('@/pages/Login'))
const ForgotPasswordPage = lazy(() => import('@/pages/ForgotPassword'))
const ResetPasswordPage = lazy(() => import('@/pages/ResetPassword'))
const DashboardPage = lazy(() => import('@/pages/Dashboard'))
const CustomersPage = lazy(() => import('@/pages/Customers'))
const PricingPage = lazy(() => import('@/pages/Pricing'))
const WebhooksPage = lazy(() => import('@/pages/Webhooks'))
const WebhookEventsPage = lazy(() => import('@/pages/WebhookEvents'))
const WebhookEndpointDetailPage = lazy(() => import('@/pages/WebhookEndpointDetail'))
const ApiKeysPage = lazy(() => import('@/pages/ApiKeys'))
const SettingsPage = lazy(() => import('@/pages/Settings'))
const InvoicesPage = lazy(() => import('@/pages/Invoices'))
const UsageEventsPage = lazy(() => import('@/pages/UsageEvents'))
const CreditsPage = lazy(() => import('@/pages/Credits'))
const CreditNotesPage = lazy(() => import('@/pages/CreditNotes'))
const AuditLogPage = lazy(() => import('@/pages/AuditLog'))
const PaymentMethodAddedPage = lazy(() => import('@/pages/PaymentMethodAdded'))
const HostedInvoicePage = lazy(() => import('@/pages/HostedInvoice'))
const HostedCreditPage = lazy(() => import('@/pages/HostedCredit'))
const CustomerDetailPage = lazy(() => import('@/pages/CustomerDetail'))
const InvoiceDetailPage = lazy(() => import('@/pages/InvoiceDetail'))
const PlanDetailPage = lazy(() => import('@/pages/PlanDetail'))
const MeterDetailPage = lazy(() => import('@/pages/MeterDetail'))
const NotFoundPage = lazy(() => import('@/pages/NotFound'))

// Every page is inside RouteShell, which shows a spinner while a public page or
// Layout loads. Layout has a spinner of its own for its pages, so that the
// sidebar stays.
function RouteShell() {
  return (
    <Suspense
      fallback={
        <div className="min-h-screen flex items-center justify-center">
          <div className="animate-spin h-8 w-8 border-2 border-primary border-t-transparent rounded-full" />
        </div>
      }
    >
      <Outlet />
    </Suspense>
  )
}

// Use a data router, because only that lets a page ask before the operator
// leaves it with unsaved changes (useBlocker, UnsavedChangesGuard).
const router = createBrowserRouter(createRoutesFromElements(
  <Route element={<RouteShell />} errorElement={<RouteError />}>
    <Route path="/login" element={<PublicOnlyRoute><LoginPage /></PublicOnlyRoute>} />
    <Route path="/forgot-password" element={<PublicOnlyRoute><ForgotPasswordPage /></PublicOnlyRoute>} />
    <Route path="/reset-password" element={<ResetPasswordPage />} />
    {/* Every page that needs a sign-in. ProtectedRoute asks for it, and Layout
        draws the sidebar. Both stay while the operator goes from page to page. */}
    <Route element={<ProtectedRoute><Layout /></ProtectedRoute>}>
      <Route path="/" element={<DashboardPage />} />
      <Route path="/customers" element={<CustomersPage />} />
      <Route path="/pricing" element={<PricingPage />} />
      <Route path="/webhooks" element={<WebhooksPage />} />
      <Route path="/webhooks/events" element={<WebhookEventsPage />} />
      <Route path="/webhooks/endpoints/:id" element={<WebhookEndpointDetailPage />} />
      <Route path="/api-keys" element={<ApiKeysPage />} />
      <Route path="/invoices" element={<InvoicesPage />} />
      <Route path="/usage" element={<UsageEventsPage />} />
      <Route path="/credits" element={<CreditsPage />} />
      <Route path="/credit-notes" element={<CreditNotesPage />} />
      <Route path="/audit-log" element={<AuditLogPage />} />
      <Route path="/settings" element={<SettingsPage />} />
      <Route path="/customers/:id" element={<CustomerDetailPage />} />
      <Route path="/invoices/:id" element={<InvoiceDetailPage />} />
      <Route path="/plans/:id" element={<PlanDetailPage />} />
      <Route path="/meters/:id" element={<MeterDetailPage />} />
      {/* Any other address, such as an old link. It needs a sign-in too. */}
      <Route path="*" element={<NotFoundPage />} />
    </Route>
    {/* Where Stripe sends a customer after they added a card, or canceled that.
        It needs no sign-in, and ?status= says which. */}
    <Route path="/payment-method-added" element={<PaymentMethodAddedPage />} />
    <Route path="/invoice/:token" element={<HostedInvoicePage />} />
    {/* The customer's credit page. The token in the address is all it needs. */}
    <Route path="/credit/:token" element={<HostedCreditPage />} />
  </Route>,
))

const App = () => (
  <ErrorBoundary>
    <AuthProvider>
      <ModeAwareQueryProvider>
      <TooltipProvider>
        <RouterProvider router={router} />
      </TooltipProvider>
      </ModeAwareQueryProvider>
      {/* Outside ModeAwareQueryProvider, which builds its content anew when the
          mode changes. Inside it, the Toaster would be replaced at the moment
          when "Switched to live mode" should show, and a new one does not know
          the old toasts.

          The offset keeps a toast above the Save bar of Settings, about 57px
          high. */}
      <Toaster
        position="bottom-right"
        richColors
        closeButton
        offset={{ bottom: 72, right: 24 }}
        mobileOffset={{ bottom: 72, right: 16, left: 16 }}
      />
    </AuthProvider>
  </ErrorBoundary>
)

// The mouse wheel changes the number in a box that has the focus. So scrolling
// a dialog could change a quantity without anyone noticing. Take the focus away
// first, and the page scrolls instead.
document.addEventListener('wheel', (e) => {
  const t = e.target
  if (t instanceof HTMLInputElement && t.type === 'number' && t === document.activeElement) t.blur()
}, { passive: true })

createRoot(document.getElementById('root')!).render(
  <StrictMode>
    <App />
  </StrictMode>,
)

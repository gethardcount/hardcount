import { createContext, useCallback, useContext, useEffect, useRef, useState, type ReactNode } from 'react'
import { authApi, type SessionInfo } from '@/lib/auth'
import { ApiError } from '@/lib/api'
import { confirmSessionKept } from '@/lib/sessionKept'
import { createSessionEndWatcher, installSessionEndWatcher } from '@/lib/sessionEnd'

// UserContext is who is signed in to the dashboard, with email and password
// (ADR-011). API keys are not used here.
export interface UserContext {
  user_id: string
  tenant_id: string
  email: string
  livemode: boolean
}

interface AuthState {
  user: UserContext | null
  loading: boolean
  // Why the session could not be checked, if the reason is not a 401. The
  // operator may still be signed in, so the page offers Retry and not the
  // sign-in.
  checkError: unknown
  // True after a session ended by itself, not by signing out. The sign-in page
  // says so. Signing in clears it.
  sessionEnded: boolean
  login: (email: string, password: string) => Promise<void>
  logout: () => Promise<void>
  refresh: () => Promise<void>
  setMode: (livemode: boolean) => Promise<void>
}

const AuthContext = createContext<AuthState | null>(null)

function toUserContext(s: SessionInfo): UserContext | null {
  // Without a user_id, the answer is for an API key and not for a session, so
  // nobody is signed in.
  if (!s.user_id) return null
  return {
    user_id: s.user_id,
    tenant_id: s.tenant_id,
    email: s.email ?? '',
    livemode: s.livemode,
  }
}

// Pages that customers open from a link: an invoice, the credit page, and the
// page after adding a card. Customers have no session, so a check would only
// give a 401. The sign-in pages are not among them, because they send a
// signed-in user to the dashboard.
function isCustomerTokenRoute(pathname: string): boolean {
  return (
    pathname.startsWith('/invoice/') ||
    pathname.startsWith('/credit/') ||
    pathname === '/payment-method-added'
  )
}

export function AuthProvider({ children }: { children: ReactNode }) {
  const [user, setUser] = useState<UserContext | null>(null)
  // No check on a customer's page, so loading is false from the start. Use
  // window.location, because this provider is outside the router.
  const skipProbe = isCustomerTokenRoute(window.location.pathname)
  const [loading, setLoading] = useState(!skipProbe)
  const [checkError, setCheckError] = useState<unknown>(null)
  const [sessionEnded, setSessionEnded] = useState(false)

  // The API client reports every 401. The watcher then asks whoami, and if the
  // session is gone, it clears the user. ProtectedRoute goes to the sign-in,
  // and back to this page after it.
  const userRef = useRef<UserContext | null>(null)
  useEffect(() => {
    userRef.current = user
  }, [user])
  useEffect(() => {
    installSessionEndWatcher(createSessionEndWatcher({
      isSignedIn: () => userRef.current !== null,
      confirm: authApi.whoami,
      isUnauthorized: err => err instanceof ApiError && err.status === 401,
      onEnded: () => {
        setSessionEnded(true)
        setUser(null)
      },
    }))
    return () => installSessionEndWatcher(null)
  }, [])

  // loading is true during the check, so Retry shows a spinner and cannot be
  // pressed twice.
  const refresh = useCallback(async () => {
    setLoading(true)
    try {
      const info = await authApi.whoami()
      const next = toUserContext(info)
      if (next) setSessionEnded(false)
      setUser(next)
      setCheckError(null)
    } catch (err) {
      // Only a 401 means that there is no session, and ProtectedRoute then goes
      // to the sign-in. After any other error it offers Retry.
      setUser(null)
      setCheckError(err instanceof ApiError && err.status === 401 ? null : err)
    } finally {
      setLoading(false)
    }
  }, [])

  // Check once at the start whose session the cookie is. loading is true
  // already, so this changes nothing before the answer.
  useEffect(() => {
    if (skipProbe) return
    // eslint-disable-next-line react-hooks/set-state-in-effect -- the session check; see above
    void refresh()
  }, [refresh, skipProbe])

  const login = useCallback(async (email: string, password: string) => {
    const res = await authApi.login(email, password)
    // Throws SessionNotKeptError if the browser did not keep the new cookie,
    // for example a Secure cookie over plain HTTP. The sign-in page then
    // explains it. Otherwise it would just open again.
    await confirmSessionKept(authApi.whoami, err => err instanceof ApiError && err.status === 401)
    setSessionEnded(false)
    setCheckError(null)
    setUser({
      user_id: res.user_id,
      tenant_id: res.tenant_id,
      email: res.email,
      livemode: res.livemode,
    })
    // ModeAwareQueryProvider makes a new cache for each user, so the data of
    // the user before is gone.
  }, [])

  const logout = useCallback(async () => {
    // If signing out fails, this throws and the user stays. The session still
    // works, so do not show that it is gone.
    await authApi.logout()
    setUser(null)
  }, [])

  const setMode = useCallback(async (livemode: boolean) => {
    // Wait until the thumb of the mode switch has arrived, which takes 200ms
    // (Layout, ModeToggle). Changing the mode builds the page anew, and the
    // thumb would stop halfway. Change the two times together. A slow answer
    // already takes longer, and a failed one does not wait. Without animations
    // there is nothing to wait for.
    const glideDone = window.matchMedia('(prefers-reduced-motion: reduce)').matches
      ? Promise.resolve()
      : new Promise(resolve => setTimeout(resolve, 240))
    await authApi.setMode(livemode)
    await glideDone
    setUser(prev => (prev ? { ...prev, livemode } : prev))
    // Tell the other tabs, which use the same session. Otherwise they would
    // still say "Test" and show live data. BroadcastChannel does it, and for a
    // browser without it, the localStorage write below.
    try {
      const ch = new BroadcastChannel('hardcount-mode')
      ch.postMessage({ livemode })
      ch.close()
    } catch {
      // Without BroadcastChannel, the write below tells them.
    }
    try {
      // eslint-disable-next-line no-restricted-syntax -- cross-tab sync timestamp; genuinely wall-clock
      localStorage.setItem('hardcount:mode-sync', JSON.stringify({ livemode, ts: Date.now() }))
    } catch {
      // Some private windows refuse to write. The other tabs then do not hear
      // of it.
    }
  }, [])

  // Another tab changed the mode. Only show it here, because the server already
  // has it.
  useEffect(() => {
    const apply = (livemode: boolean) => {
      setUser(prev => {
        if (!prev || prev.livemode === livemode) return prev
        return { ...prev, livemode }
      })
    }
    let ch: BroadcastChannel | null = null
    try {
      ch = new BroadcastChannel('hardcount-mode')
      ch.onmessage = ev => {
        if (ev.data && typeof ev.data.livemode === 'boolean') {
          apply(ev.data.livemode)
        }
      }
    } catch {
      // Without BroadcastChannel, listen for the localStorage write.
    }
    const onStorage = (ev: StorageEvent) => {
      if (ev.key !== 'hardcount:mode-sync' || !ev.newValue) return
      try {
        const { livemode } = JSON.parse(ev.newValue) as { livemode: boolean }
        if (typeof livemode === 'boolean') apply(livemode)
      } catch {
        // Ignore a value that cannot be read.
      }
    }
    window.addEventListener('storage', onStorage)
    return () => {
      ch?.close()
      window.removeEventListener('storage', onStorage)
    }
  }, [])

  return (
    <AuthContext.Provider value={{ user, loading, checkError, sessionEnded, login, logout, refresh, setMode }}>
      {children}
    </AuthContext.Provider>
  )
}

export function useAuth(): AuthState {
  const ctx = useContext(AuthContext)
  if (!ctx) {
    throw new Error('useAuth must be used within AuthProvider')
  }
  return ctx
}

// Notices that a session has ended while a page is open, for example because it
// expired or someone removed the user. Every request then gives a 401. After
// the first one, ask the server once who is signed in. If that gives a 401 too,
// go to the sign-in, and back to this page afterwards.
//
// Always ask first. One 401 does not mean that the session has ended, and
// signing someone out by mistake would lose their work.
//
// It imports nothing, so that it can be tested alone.

// A 401 from these belongs to signing in or out. whoami is the question itself,
// so it must not start another.
const IGNORED_PATHS = ['/auth/login', '/auth/logout', '/whoami', '/auth/password-reset']

export function isSessionProbePath(path: string): boolean {
  return IGNORED_PATHS.some(p => path.startsWith(p))
}

export interface SessionEndWatcher {
  // Call this for every 401, with the path of the request.
  report: (path: string) => void
}

export function createSessionEndWatcher(deps: {
  isSignedIn: () => boolean
  // Works if the session is still good, and throws if it is not.
  confirm: () => Promise<unknown>
  isUnauthorized: (err: unknown) => boolean
  onEnded: () => void
}): SessionEndWatcher {
  let checking = false
  return {
    report(path: string) {
      if (isSessionProbePath(path)) return
      if (!deps.isSignedIn()) return
      // When a session ends, many requests fail together. Ask once.
      if (checking) return
      checking = true
      deps
        .confirm()
        .then(
          () => undefined,
          err => {
            if (deps.isUnauthorized(err) && deps.isSignedIn()) deps.onEnded()
          },
        )
        .finally(() => {
          checking = false
        })
    },
  }
}

// The watcher of the signed-in pages. The customer's pages have none, so a 401
// there does nothing.
let installed: SessionEndWatcher | null = null

export function installSessionEndWatcher(w: SessionEndWatcher | null): void {
  installed = w
}

export function reportUnauthorized(path: string): void {
  installed?.report(path)
}

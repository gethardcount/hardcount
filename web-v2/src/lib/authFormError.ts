// The line under a form for signing in or setting a password when it fails. It
// has the words of the other pages (lib/errorCopy). A rule for passwords comes
// without its subject ("must be at most 72 bytes …"), so "Password" is put in
// front.
//
// It imports nothing else, so that it can be tested alone.
import { classifyError, errorSentence } from './errorCopy'

export function authFormError(err: unknown): string {
  const kind = classifyError(err)
  if (kind === 'request') {
    const e = err as Error & { field?: string }
    if (e.field === 'password' && e.message.trim()) {
      return errorSentence(Object.assign(new Error(`Password ${e.message.trim()}`), { status: 422 }))
    }
  }
  return errorSentence(err)
}

// The text for a 429 on the sign-in page. After too many wrong passwords
// (login_throttled), the server's sentence says how long to wait. Any other 429
// is for too many requests from one address, and ends within a minute.
export function signInRateLimitMessage(err: { code?: string; message: string }): string {
  if (err.code === 'login_throttled' && err.message.trim()) return err.message.trim()
  return 'Too many attempts. Please wait a moment and try again.'
}

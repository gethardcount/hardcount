// What the dashboard says when a request fails. The page and the message after
// an action use the same words.
//
// The server's own sentence is shown if it is for the person who did something,
// such as a refusal. It is replaced if it is for a programmer ("missing
// credentials …"), says nothing ("an internal error occurred"), or comes from
// the browser ("Failed to fetch"). Details then has the original, for support.
//
// It does not import lib/api, so that it can be tested alone.

export type ErrorKind =
  | 'offline'   // no response: network down, server unreachable, or timed out
  | 'session'   // 401: signed out; the session handler sends them to sign-in
  | 'notfound'  // 404
  | 'rate'      // 429
  | 'server'    // 5xx: a server fault
  | 'request'   // any other 4xx: the server explains what to change
  | 'unknown'   // not an API error at all (a bug in the page)

interface ApiErrorLike {
  message: string
  status: number
  code?: string
  requestId?: string
  method?: string
}

function asApiError(err: unknown): ApiErrorLike | null {
  if (!(err instanceof Error)) return null
  const e = err as Error & Partial<ApiErrorLike>
  if (typeof e.status !== 'number') return null
  return { message: e.message, status: e.status, code: e.code, requestId: e.requestId, method: e.method }
}

// fetch() throws a TypeError if there is no answer. Chrome says "Failed to
// fetch", Safari "Load failed" and Firefox "NetworkError when attempting to
// fetch resource."
function isNetworkFailure(err: unknown): boolean {
  return err instanceof TypeError && /failed to fetch|load failed|networkerror/i.test(err.message)
}

export function classifyError(err: unknown): ErrorKind {
  const api = asApiError(err)
  if (!api) return isNetworkFailure(err) ? 'offline' : 'unknown'
  if (api.status === 0) return 'offline'
  if (api.status === 401) return 'session'
  if (api.status === 404) return 'notfound'
  if (api.status === 429) return 'rate'
  if (api.status >= 500) return 'server'
  return 'request'
}

// sentence starts the server's text with a capital letter.
function sentence(s: string): string {
  const t = s.trim()
  if (!t) return t
  const out = t.charAt(0).toUpperCase() + t.slice(1)
  return /[.!?…)]$/.test(out) ? out : out + '.'
}

export const SESSION_ENDED_MESSAGE = 'Your session ended. Sign in to continue.'

// errorSentence is the sentence for a failed request.
export function errorSentence(err: unknown): string {
  const api = asApiError(err)
  switch (classifyError(err)) {
    case 'offline':
      return api?.code === 'timeout'
        ? "The server didn't respond in time. Check your connection and try again."
        : "Couldn't reach the server. Check your connection and try again."
    case 'session':
      return SESSION_ENDED_MESSAGE
    case 'notfound':
      // The plain not_found names a thing that an operator does not know. A 404
      // with a code of its own says more.
      if (api?.code && api.code !== 'not_found' && api.message) return sentence(api.message)
      return 'It may have been deleted, or it belongs to the other mode (test or live).'
    case 'rate':
      return 'Too many requests. Wait a moment, then try again.'
    case 'server':
      // A 5xx with a code of its own, such as provider_error, has a sentence
      // that helps. internal_error has not.
      if (!api || api.code === 'internal_error' || !api.code || !api.message) {
        return 'Something went wrong on the server. Try again; if it keeps happening, copy the error ID for support.'
      }
      return sentence(api.message)
    case 'request':
      // The server's sentence is about the Idempotency-Key, which an operator
      // does not know.
      if (api!.code === 'conflict_idempotency') return UNANSWERED_MESSAGE
      // The server's sentence tells a programmer to send the request again.
      if (api!.code === 'concurrent_change') return CONCURRENT_CHANGE_MESSAGE
      return sentence(api!.message)
    default:
      // Not from the server. The page threw it on purpose, or it is a bug.
      return err instanceof Error && err.message.trim()
        ? sentence(err.message)
        : 'Something unexpected went wrong. Try again.'
  }
}

export const RATE_LIMIT_RETRYING_MESSAGE = 'Too many requests. Trying again in a moment.'

// loadErrorSentence is errorSentence for a page that could not be loaded. After
// a 429 it is loaded again by itself (lib/rateLimitRetry), so it says that. An
// action is not done again by itself.
export function loadErrorSentence(err: unknown): string {
  return classifyError(err) === 'rate' ? RATE_LIMIT_RETRYING_MESSAGE : errorSentence(err)
}

// rawErrorDetail is the original text for Details, or empty if the sentence
// already is that text.
export function rawErrorDetail(err: unknown): string {
  const raw = err instanceof Error ? err.message.trim() : ''
  if (!raw) return ''
  return sentence(raw) === errorSentence(err) ? '' : raw
}

// errorRequestId is the ID to copy for support, only for a fault of the server.
// After a refusal the sentence says what to do.
export function errorRequestId(err: unknown): string | undefined {
  const api = asApiError(err)
  if (!api || classifyError(err) !== 'server') return undefined
  return api.requestId || undefined
}

// outcomeUnknown says whether an action may have worked although it failed:
//
// - There was no answer.
// - It was a 5xx without a code of its own. The server may be restarting, or
//   its fault came after the change was saved
//   (internal/api/middleware/idempotency.go).
// - Stripe never answered a charge (payment_outcome_unknown).
//
// "Failed to void" would then be a guess, so the message says that the result
// is unknown. A 5xx with its own code, such as provider_error, does say what
// happened.
export function outcomeUnknown(err: unknown): boolean {
  const api = asApiError(err)
  if (!api) return false
  if (api.code === 'payment_outcome_unknown') return true
  if (!api.method || api.method === 'GET' || api.method === 'HEAD') return false
  if (api.status === 0) return true
  return api.status >= 500 && (!api.code || api.code === 'internal_error' || api.code === 'timeout')
}

export const NO_ANSWER_TITLE = 'Result unknown'
export const NO_ANSWER_MESSAGE =
  "The server didn't say whether this went through. Refresh to check before trying again."

// firstTryUnanswered is true if an earlier try with the same Idempotency-Key
// has no stored answer (409 conflict_idempotency). It may still be running.
// Nothing was done twice, and the same key later gets its answer. So keep the
// key, and do not call it a failure.
export function firstTryUnanswered(err: unknown): boolean {
  return asApiError(err)?.code === 'conflict_idempotency'
}

// Do not say that nothing was saved. Credit may already have been used
// (InvoiceDetail).
export const CONCURRENT_CHANGE_MESSAGE = 'Another change ran at the same moment, so this one stopped. Try again.'

export const UNANSWERED_TITLE = 'No answer yet'
export const UNANSWERED_MESSAGE =
  "The first try hasn't answered yet. Wait a moment, then try again here: it won't be done twice."

export interface ErrorToast {
  // False for a 401. The dashboard goes to the sign-in once, so the single
  // requests say nothing.
  show: boolean
  // 'warning' if the action may have worked or is still running. That is not
  // sure, so do not show it as an error.
  tone: 'error' | 'warning'
  title: string
  description?: string
  copyId?: string
}

// errorToast puts the sentence under the title, such as "Couldn't attach
// meter". Without a title, the sentence is the title.
export function errorToast(err: unknown, title?: string): ErrorToast {
  const body = errorSentence(err)
  const copyId = errorRequestId(err)
  const show = classifyError(err) !== 'session'
  if (outcomeUnknown(err)) {
    // Show Stripe's sentence, which says what happens next. In the other cases
    // there is nothing more to say than to check first.
    if (asApiError(err)?.code === 'payment_outcome_unknown') {
      return { show, tone: 'warning', title: 'Payment result unknown', description: body, copyId }
    }
    return { show, tone: 'warning', title: NO_ANSWER_TITLE, description: NO_ANSWER_MESSAGE, copyId }
  }
  // The caller's title would say that it failed.
  if (firstTryUnanswered(err)) return { show, tone: 'warning', title: UNANSWERED_TITLE, description: body, copyId }
  if (!title) return { show, tone: 'error', title: body, copyId }
  return { show, tone: 'error', title, description: body, copyId }
}

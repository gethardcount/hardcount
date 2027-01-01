// What happens after a 429 when data is loaded. Do not try again at once,
// because the page would stay on its skeleton. It shows the error and says that
// it will try again. Then it loads again after the time in Retry-After.
//
// It does not import lib/api, so that it can be tested alone.

// How long to wait without a Retry-After. A proxy may not send one.
export const RATE_LIMIT_DEFAULT_WAIT_MS = 5_000
// Never wait longer than a minute. Our own limit ends within that time, so a
// longer wait would be a mistake.
export const RATE_LIMIT_MAX_WAIT_MS = 60_000
const RATE_LIMIT_MIN_WAIT_MS = 1_000

// parseRetryAfter reads a Retry-After header, a number of seconds or a date,
// and returns milliseconds. It returns undefined if there is none or it cannot
// read it.
// eslint-disable-next-line no-restricted-syntax -- Retry-After is a wall-clock instant from the server
export function parseRetryAfter(value: string | null | undefined, now: number = Date.now()): number | undefined {
  const v = value?.trim()
  if (!v) return undefined
  if (/^\d+$/.test(v)) return Number(v) * 1000
  // A date has letters ("Sat, 31 Oct 2026 09:00:07 GMT"). Check that first,
  // because Date.parse reads "1.5" as a day in 2001.
  if (!/[a-z]/i.test(v)) return undefined
  const at = Date.parse(v)
  if (Number.isNaN(at)) return undefined
  return Math.max(0, at - now)
}

interface RateLimitedLike {
  status: number
  retryAfterMs?: number
}

function asRateLimited(err: unknown): RateLimitedLike | null {
  if (!(err instanceof Error)) return null
  const e = err as Error & Partial<RateLimitedLike>
  return e.status === 429 ? (e as Error & RateLimitedLike) : null
}

export function isRateLimited(err: unknown): boolean {
  return asRateLimited(err) !== null
}

// rateLimitWaitMs says how long to wait after an error, from 1 to 60 seconds.
// It returns undefined if it was not a 429.
export function rateLimitWaitMs(err: unknown): number | undefined {
  const rl = asRateLimited(err)
  if (!rl) return undefined
  const wait = rl.retryAfterMs ?? RATE_LIMIT_DEFAULT_WAIT_MS
  return Math.min(RATE_LIMIT_MAX_WAIT_MS, Math.max(RATE_LIMIT_MIN_WAIT_MS, wait))
}

// retryQuery says whether to try again at once after an error: one time, but
// never after a 429, which waits (scheduleRateLimitRefetch).
export function retryQuery(failureCount: number, err: unknown): boolean {
  if (isRateLimited(err)) return false
  return failureCount < 1
}

// What is needed of a query of React Query: whether a page shows it, and
// whether it is still failed.
interface RefetchableQuery {
  getObserversCount(): number
  state: { status: string }
}

// scheduleRateLimitRefetch loads again after the wait, if the error was a 429.
// It does so only if a page still shows the query and it is still failed. It
// returns the timer, or undefined if there is nothing to wait for.
export function scheduleRateLimitRefetch(
  err: unknown,
  query: RefetchableQuery,
  refetch: () => void,
  setTimer: (fn: () => void, ms: number) => ReturnType<typeof setTimeout> = setTimeout,
): ReturnType<typeof setTimeout> | undefined {
  const wait = rateLimitWaitMs(err)
  if (wait === undefined) return undefined
  return setTimer(() => {
    if (query.getObserversCount() > 0 && query.state.status === 'error') refetch()
  }, wait)
}

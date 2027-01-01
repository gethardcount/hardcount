// The generated hooks call this function for every request. It uses apiRequest,
// so they have the same cookies, errors and request IDs as the requests written
// by hand.
//
// It returns only the body. The status and the headers are not needed, because
// an error is thrown.
import { apiRequest } from './api'

export const orvalClient = async <T>(
  url: string,
  init?: RequestInit,
): Promise<T> => {
  // The generated address starts with /v1, and apiRequest adds that too. So
  // take it off.
  let path = url
  if (path.startsWith('/v1')) {
    path = path.slice('/v1'.length)
  }
  const method = (init?.method ?? 'GET').toUpperCase()
  // The body comes as JSON text, and apiRequest makes it into text itself. So
  // turn it back first.
  let body: unknown
  if (init?.body && typeof init.body === 'string') {
    try {
      body = JSON.parse(init.body)
    } catch {
      body = init.body
    }
  } else if (init?.body) {
    body = init.body
  }
  // Pass on the Idempotency-Key, which a request about money has. apiRequest
  // sets the other headers.
  const idempotencyKey = new Headers(init?.headers).get('Idempotency-Key') ?? undefined
  return apiRequest<T>(method, path, body, { idempotencyKey })
}

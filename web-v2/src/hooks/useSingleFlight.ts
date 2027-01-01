import { useCallback, useRef } from 'react'

// singleFlight wraps fn so that it cannot start again while it is running. A
// call in that time does nothing.
//
// A disabled button is not enough. It is disabled only with the next render,
// and two quick clicks can both come before that. This flag is set at once.
//
// It is apart from the hook so that a test can use it without React
// (tests/singleFlight.test.ts).
export function singleFlight<A extends unknown[]>(
  fn: (...args: A) => Promise<void>,
): (...args: A) => Promise<void> {
  let inFlight = false
  return async (...args: A) => {
    if (inFlight) return
    inFlight = true
    try {
      await fn(...args)
    } finally {
      inFlight = false
    }
  }
}

// useSingleFlight is singleFlight for a component. Use it where a double click
// would really do the work twice, such as sending an email, creating an invoice
// or rotating a key. It is not needed where the server refuses the second
// request, as with voiding. Keep the spinner and the disabled button, which
// show the user that something happens.
export function useSingleFlight<A extends unknown[]>(
  fn: (...args: A) => Promise<void>,
): (...args: A) => Promise<void> {
  const inFlight = useRef(false)
  return useCallback(
    async (...args: A) => {
      if (inFlight.current) return
      inFlight.current = true
      try {
        await fn(...args)
      } finally {
        inFlight.current = false
      }
    },
    [fn],
  )
}

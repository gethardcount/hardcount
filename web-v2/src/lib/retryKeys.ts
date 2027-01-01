// RetryKeys keeps the Idempotency-Key of an action with money, one for each
// target, such as Refund unused credit for an invoice. The page keeps it and
// not the dialog. So a try after the dialog was closed and opened again has the
// same key. The server then returns what the first try did, and does not do it
// again. It remembers a key for 24 hours (docs/api/idempotency.md).
//
// settle removes the key once it is clear what the tries did. The next try is
// then a new action.
//
// markUnknown notes that a try may have worked, and unknown says whether there
// was one. If the next answer is about something else, such as a 429, the
// result is still "unknown".
export interface RetryKeys {
  keyFor: (target: string) => string
  settle: (target: string) => void
  markUnknown: (target: string) => void
  unknown: (target: string) => boolean
}

export function newRetryKeys(): RetryKeys {
  const keys = new Map<string, { key: string; unknown: boolean }>()
  return {
    keyFor: (target) => {
      let entry = keys.get(target)
      if (!entry) {
        entry = { key: crypto.randomUUID(), unknown: false }
        keys.set(target, entry)
      }
      return entry.key
    },
    settle: (target) => { keys.delete(target) },
    // If another try has settled the key already, there is nothing to note. The
    // next try has a new key.
    markUnknown: (target) => {
      const entry = keys.get(target)
      if (entry) entry.unknown = true
    },
    unknown: (target) => keys.get(target)?.unknown ?? false,
  }
}

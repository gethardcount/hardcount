import { useEffect, useState } from 'react'

// useDebouncedValue returns value once it has not changed for delayMs. A search
// box uses it to send one request for each pause in the typing, and not one for
// each key.
export function useDebouncedValue<T>(value: T, delayMs = 300): T {
  const [debounced, setDebounced] = useState(value)
  useEffect(() => {
    const t = setTimeout(() => setDebounced(value), delayMs)
    return () => clearTimeout(t)
  }, [value, delayMs])
  return debounced
}

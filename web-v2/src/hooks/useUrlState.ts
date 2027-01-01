import { useCallback, useMemo, useState } from 'react'
import { useSearchParams } from 'react-router-dom'

// useUrlState keeps the filters, sorting, page and search of a list in the
// address, so that a link or a reload shows the same list. A value that is the
// default is left out, and other parameters stay.
//
// A change does not add an entry to the browser's history. Otherwise Back would
// go through every letter of a search and not to the page before.
export function useUrlState<T extends Record<string, string>>(
  defaults: T,
): [T, (partial: Partial<T>) => void] {
  // Keep the defaults of the first render. The caller often passes a new object
  // each time, which would break every memo that depends on it. Use state,
  // because React does not allow reading a ref during a render.
  const [frozenDefaults] = useState(defaults)
  const [searchParams, setSearchParams] = useSearchParams()

  const state = useMemo(() => {
    const result = { ...frozenDefaults }
    for (const key of Object.keys(frozenDefaults)) {
      const val = searchParams.get(key)
      if (val !== null) {
        ;(result as Record<string, string>)[key] = val
      }
    }
    return result
  }, [searchParams, frozenDefaults])

  const setState = useCallback(
    (partial: Partial<T>) => {
      setSearchParams(
        (current) => {
          const next = new URLSearchParams(current)
          for (const [key, value] of Object.entries(partial)) {
            if (value === undefined) continue
            const isDefault = value === (frozenDefaults as Record<string, string>)[key]
            if (isDefault || value === '') {
              next.delete(key)
            } else {
              next.set(key, value)
            }
          }
          return next
        },
        { replace: true },
      )
    },
    [setSearchParams, frozenDefaults],
  )

  return [state, setState]
}

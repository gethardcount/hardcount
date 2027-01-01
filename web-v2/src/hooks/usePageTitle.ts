import { useEffect } from 'react'

// usePageTitle sets the title of the browser tab, such as "Invoices ·
// Hardcount", so that several open tabs can be told apart. While the name is
// not loaded, pass undefined, and the title is only the app's name.
export function usePageTitle(title?: string) {
  useEffect(() => {
    document.title = title ? `${title} · Hardcount` : 'Hardcount'
    return () => {
      document.title = 'Hardcount'
    }
  }, [title])
}

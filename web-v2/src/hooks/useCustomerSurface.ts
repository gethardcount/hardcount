import { useEffect } from 'react'

// useCustomerSurface marks a page that customers see. It is the seller's page,
// so index.css gives it neutral colors instead of Hardcount's, and the seller's
// brand_color where the page uses it. The class is on <html>, so that dialogs
// have the same colors.
export function useCustomerSurface() {
  useEffect(() => {
    const root = document.documentElement
    root.classList.add('customer-surface')
    return () => {
      root.classList.remove('customer-surface')
    }
  }, [])
}

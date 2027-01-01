import { useSyncExternalStore } from 'react'

// Narrower than Tailwind's sm (640px). A list then draws each row as a small
// block and otherwise as columns, never both. A copy hidden with CSS is still
// in the page, and a search in the browser would find everything twice.
const PHONE = '(max-width: 639.98px)'

function subscribe(onChange: () => void): () => void {
  const mq = window.matchMedia(PHONE)
  mq.addEventListener('change', onChange)
  return () => mq.removeEventListener('change', onChange)
}

export function useIsPhone(): boolean {
  return useSyncExternalStore(subscribe, () => window.matchMedia(PHONE).matches, () => false)
}

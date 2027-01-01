// returnPath returns the page to open after the sign-in, which ProtectedRoute
// has saved as from. It must be a page of the dashboard ("/invoices/x"). An
// address such as "//host" or "https://..." is ignored, so that nobody can make
// a link that leads somewhere else after the sign-in.
export function returnPath(state: unknown): string {
  const from = (state as { from?: unknown } | null)?.from
  if (typeof from !== 'string' || !from.startsWith('/') || from.startsWith('//') || from.startsWith('/\\')) {
    return '/'
  }
  if (from === '/login' || from.startsWith('/login?')) return '/'
  return from
}

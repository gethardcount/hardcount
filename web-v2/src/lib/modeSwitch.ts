// listPathFor returns the list to open when the mode changes on the page of one
// record. A record is only in one mode, so its page could not be loaded in the
// other. It returns null for any other page, which stays open.
const DETAIL_TO_LIST: [RegExp, string][] = [
  [/^\/customers\/[^/]+\/?$/, '/customers'],
  [/^\/invoices\/[^/]+\/?$/, '/invoices'],
  [/^\/plans\/[^/]+\/?$/, '/pricing'],
  [/^\/meters\/[^/]+\/?$/, '/pricing?tab=meters'],
  [/^\/webhooks\/endpoints\/[^/]+\/?$/, '/webhooks'],
]

export function listPathFor(pathname: string): string | null {
  for (const [re, list] of DETAIL_TO_LIST) if (re.test(pathname)) return list
  return null
}

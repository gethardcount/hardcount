import {
  LayoutDashboard, Users, FileText, Tag, Wallet, Settings,
  Receipt, ScrollText, Key, BarChart3, Webhook,
  type LucideIcon,
} from 'lucide-react'

// The pages of the dashboard. The sidebar and the search (Ctrl+K) both use this
// list, so a page is never missing from one of them.
//
// First come the customers and their money, for every day. Then what is set up
// once, such as prices, and then the tools for developers. Every item has its
// own icon.
export interface NavItem {
  to: string
  label: string
  icon: LucideIcon
  // What the operator finds there, shown in the search.
  hint: string
  // Other addresses that belong to this item, such as the pages of single
  // records.
  owns?: string[]
}

export interface NavSection {
  // null for the first block, which has no heading.
  title: string | null
  items: NavItem[]
}

export const NAV_SECTIONS: NavSection[] = [
  {
    title: null,
    items: [
      { to: '/', label: 'Home', icon: LayoutDashboard, hint: 'Revenue and what needs attention' },
    ],
  },
  {
    title: 'Customers and money',
    items: [
      { to: '/customers', label: 'Customers', icon: Users, hint: 'Who you bill, and what each has used' },
      { to: '/credits', label: 'Credit', icon: Wallet, hint: 'What each customer has left' },
      { to: '/usage', label: 'Usage', icon: BarChart3, hint: 'Each usage event your gateway sends' },
      { to: '/invoices', label: 'Invoices', icon: FileText, hint: 'What you billed, and what is paid' },
      { to: '/credit-notes', label: 'Credit notes', icon: Receipt, hint: 'Money given back on paid invoices' },
    ],
  },
  {
    title: 'Setup',
    items: [
      { to: '/pricing', label: 'Pricing', icon: Tag, hint: 'What you charge, and what providers charge you', owns: ['/plans/', '/meters/'] },
    ],
  },
  {
    title: 'Developers',
    items: [
      { to: '/api-keys', label: 'API keys', icon: Key, hint: 'The keys your gateway and server use' },
      { to: '/webhooks', label: 'Webhooks', icon: Webhook, hint: 'Where Hardcount sends events, and what it sent' },
      { to: '/audit-log', label: 'Audit log', icon: ScrollText, hint: 'Who changed what' },
    ],
  },
]

// Settings is at the bottom of the sidebar.
export const SETTINGS_NAV: NavItem = { to: '/settings', label: 'Settings', icon: Settings, hint: 'Business, invoicing, tax, payments, team' }

// allNavItems returns every item with Settings, for the search.
export function allNavItems(): NavItem[] {
  return [...NAV_SECTIONS.flatMap(s => s.items), SETTINGS_NAV]
}

// isNavActive keeps an item marked on the pages of its records: /customers/:id
// marks Customers, and /plans/:id marks Pricing.
export function isNavActive(item: NavItem, pathname: string): boolean {
  if (pathname === item.to) return true
  if (item.to !== '/' && pathname.startsWith(item.to + '/')) return true
  return (item.owns ?? []).some(p => pathname.startsWith(p))
}

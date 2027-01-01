import { useCallback, useState } from 'react'
import { invoiceLabel } from '@/lib/invoiceDocument'
import { useQuery } from '@tanstack/react-query'
import { useNavigate } from 'react-router-dom'
import { useDebouncedValue } from '@/hooks/useDebouncedValue'
import {
  FileText, User, Zap, type LucideIcon,
} from 'lucide-react'
import { allNavItems } from '@/lib/navigation'
import { invoiceStatus } from '@/lib/statusLabels'
import { invoiceRowAmount } from '@/lib/invoiceTerminal'
import { wallClockNow } from '@/lib/effectiveNow'
import { api, type Customer, type Invoice, type Plan } from '@/lib/api'
import {
  Command,
  CommandDialog,
  CommandInput,
  CommandList,
  CommandEmpty,
  CommandGroup,
  CommandItem,
  CommandSeparator,
} from '@/components/ui/command'

interface CommandPaletteProps {
  open: boolean
  onClose: () => void
}

interface NavItem {
  id: string
  title: string
  subtitle: string
  icon: LucideIcon
  href: string
}

// The pages come from the same list as the sidebar, so the two cannot differ.
function navItems(): NavItem[] {
  return allNavItems().map(i => ({
    id: `nav-${i.to}`,
    title: i.label,
    subtitle: i.hint,
    icon: i.icon,
    href: i.to,
  }))
}

export function CommandPalette({ open, onClose }: CommandPaletteProps) {
  const navigate = useNavigate()

  // Without a search, the palette shows the 50 newest rows of each kind. With
  // one, the server searches, so it also finds rows that are not loaded here.
  // Customers are found by name, email or external ID, and invoices by number.
  // The server decrypts customers to search them, and stops after 5,000.
  const [query, setQuery] = useState('')
  const term = useDebouncedValue(query.trim(), 250)
  // Clear the search on every way to close, so that the palette opens empty
  // next time.
  const handleClose = useCallback(() => {
    setQuery('')
    onClose()
  }, [onClose])

  // Load the lists only when the palette is open. placeholderData keeps the
  // last results on screen while the next search runs, so that the list does
  // not flicker.
  const customersQuery = useQuery({
    queryKey: ['command-palette', 'customers', term],
    queryFn: () => api.listCustomers(term ? `search=${encodeURIComponent(term)}&limit=10` : 'limit=50'),
    enabled: open,
    placeholderData: (prev) => prev,
  })
  const invoicesQuery = useQuery({
    queryKey: ['command-palette', 'invoices', term],
    queryFn: () => api.listInvoices(term ? `search=${encodeURIComponent(term)}&limit=10` : 'limit=50'),
    enabled: open,
    placeholderData: (prev) => prev,
  })
  const plansQuery = useQuery({
    queryKey: ['command-palette', 'plans'],
    queryFn: () => api.listPlans(),
    enabled: open,
  })
  const customers: Customer[] = customersQuery.data?.data ?? []
  const invoices: Invoice[] = invoicesQuery.data?.data ?? []
  const plans: Plan[] = plansQuery.data?.data ?? []

  const go = useCallback((href: string) => {
    navigate(href)
    handleClose()
  }, [navigate, handleClose])

  return (
    <CommandDialog open={open} onOpenChange={(isOpen) => { if (!isOpen) handleClose() }} className="sm:max-w-[560px] top-[15%] translate-y-0">
      <Command className="rounded-lg border-none shadow-none">
      <CommandInput
        placeholder="Search customers, invoices, plans..."
        className="h-12 text-base"
        value={query}
        onValueChange={setQuery}
      />
      <CommandList className="max-h-[400px]">
        <CommandEmpty>No results found</CommandEmpty>

        <CommandGroup heading="Navigation">
          {navItems().map(item => {
            const Icon = item.icon
            return (
              <CommandItem
                key={item.id}
                value={item.title}
                onSelect={() => go(item.href)}
                className="py-2.5 px-3 data-selected:bg-accent data-selected:text-accent-foreground"
              >
                <Icon className="mr-2 h-4 w-4" />
                <div className="flex flex-col">
                  <span>{item.title}</span>
                  <span className="text-xs opacity-60">{item.subtitle}</span>
                </div>
              </CommandItem>
            )
          })}
        </CommandGroup>

        {customers.length > 0 && (
          <>
            <CommandSeparator />
            <CommandGroup heading="Customers">
              {customers.slice(0, 10).map(c => (
                <CommandItem
                  key={`cust-${c.id}`}
                  value={`customer ${c.display_name} ${c.external_id} ${c.email || ''} ${c.id}`}
                  onSelect={() => go(`/customers/${c.id}`)}
                  className="py-2.5 px-3 data-selected:bg-accent data-selected:text-accent-foreground"
                >
                  <User className="mr-2 h-4 w-4" />
                  <div className="flex flex-col">
                    <span>{c.display_name}</span>
                    {/* Show the email too, because support often knows only
                        that, and the search may have matched it. */}
                    <span className="text-xs opacity-60">
                      {c.external_id}
                      {c.email ? ` · ${c.email}` : ''}
                    </span>
                  </div>
                </CommandItem>
              ))}
            </CommandGroup>
          </>
        )}

        {invoices.length > 0 && (
          <>
            <CommandSeparator />
            <CommandGroup heading="Invoices">
              {invoices.slice(0, 10).map(inv => (
                <CommandItem
                  key={`inv-${inv.id}`}
                  value={`invoice ${invoiceLabel(inv)} ${inv.status}`}
                  onSelect={() => go(`/invoices/${inv.id}`)}
                  className="py-2.5 px-3 data-selected:bg-accent data-selected:text-accent-foreground"
                >
                  <FileText className="mr-2 h-4 w-4" />
                  <div className="flex flex-col">
                    <span>{invoiceLabel(inv)}</span>
                    <span className="text-xs opacity-60">{invoiceStatus(inv, wallClockNow()).label} · {invoiceRowAmount(inv)}</span>
                  </div>
                </CommandItem>
              ))}
            </CommandGroup>
          </>
        )}

        {plans.length > 0 && (
          <>
            <CommandSeparator />
            <CommandGroup heading="Plans">
              {plans.slice(0, 10).map(p => (
                <CommandItem
                  key={`plan-${p.id}`}
                  value={`plan ${p.name} ${p.code}`}
                  onSelect={() => go(`/plans/${p.id}`)}
                  className="py-2.5 px-3 data-selected:bg-accent data-selected:text-accent-foreground"
                >
                  <Zap className="mr-2 h-4 w-4" />
                  <div className="flex flex-col">
                    <span>{p.name}</span>
                    <span className="text-xs opacity-60">{p.code}</span>
                  </div>
                </CommandItem>
              ))}
            </CommandGroup>
          </>
        )}

      </CommandList>
      </Command>
    </CommandDialog>
  )
}

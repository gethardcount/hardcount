import { useMemo, useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { Combobox } from './Combobox'
import { api } from '@/lib/api'
import type { Customer } from '@/lib/api'
import { useDebouncedValue } from '@/hooks/useDebouncedValue'

interface CustomerComboboxProps {
  value: string
  onChange: (value: string) => void
  placeholder?: string
  disabled?: boolean
  clearable?: boolean
  className?: string
}

function customerOption(c: Customer) {
  const label = c.display_name || c.email || c.external_id || c.id
  return {
    value: c.id,
    label: c.email && c.display_name ? `${c.display_name} — ${c.email}` : label,
  }
}

// A customer picker in which the server searches, by name, email or external
// ID. So it also finds customers that are not loaded here. The server decrypts
// customers to search them, and stops after 5,000.
export function CustomerCombobox({
  value,
  onChange,
  placeholder = 'Select a customer...',
  disabled,
  clearable,
  className,
}: CustomerComboboxProps) {
  const [search, setSearch] = useState('')
  const debounced = useDebouncedValue(search, 300)

  const { data, isLoading } = useQuery({
    queryKey: ['customers-picker', debounced],
    queryFn: () =>
      api.listCustomers(
        debounced ? `search=${encodeURIComponent(debounced)}&limit=20` : 'limit=20',
      ),
    staleTime: 30_000,
  })

  // The chosen customer may not be in the current search results, so load it by
  // ID to show its name.
  const results = useMemo(() => data?.data ?? [], [data])
  const selectedInResults = results.some(c => c.id === value)
  const { data: selectedData } = useQuery({
    queryKey: ['customers-picker-selected', value],
    queryFn: () => api.listCustomers(`ids=${value}&limit=1`),
    enabled: !!value && !selectedInResults,
    staleTime: 60_000,
  })

  const options = useMemo(() => {
    const opts = results.map(customerOption)
    if (value && !selectedInResults) {
      const sel = selectedData?.data?.[0]
      if (sel) opts.unshift(customerOption(sel))
    }
    return opts
  }, [results, value, selectedInResults, selectedData])

  return (
    <Combobox
      value={value}
      onChange={onChange}
      options={options}
      placeholder={isLoading ? 'Loading customers…' : placeholder}
      emptyMessage={debounced ? 'No customers match' : 'Type to search customers'}
      disabled={disabled}
      clearable={clearable}
      className={className}
      serverFiltered
      onSearchChange={setSearch}
    />
  )
}

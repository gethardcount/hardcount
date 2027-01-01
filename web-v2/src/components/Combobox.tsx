import * as React from 'react'
import { Popover as PopoverPrimitive } from '@base-ui/react/popover'
import { Command, CommandEmpty, CommandGroup, CommandInput, CommandItem, CommandList } from '@/components/ui/command'
import { ChevronsUpDown, Check, X } from 'lucide-react'
import { cn } from '@/lib/utils'
import { comboboxFilter, comboboxItem } from '@/lib/comboboxItem'

export interface ComboboxOption {
  value: string
  label: string
  // More words that the search finds, such as an ISO code or a local name.
  keywords?: string[]
  // A small picture before the label, such as a flag or a currency symbol.
  prefix?: React.ReactNode
}

interface ComboboxProps {
  value: string
  onChange: (value: string) => void
  options: ComboboxOption[]
  placeholder?: string
  emptyMessage?: string
  className?: string
  triggerClassName?: string
  disabled?: boolean
  clearable?: boolean
  // Draws the chosen option in the closed box. Without it, the label is shown.
  renderSelected?: (opt: ComboboxOption | undefined) => React.ReactNode
  // Set both when the server does the search. Each keystroke is then reported,
  // so that the parent can load matches, and every option given is shown.
  // Without them, the search finds only what is already loaded, and never a row
  // beyond the first page.
  onSearchChange?: (search: string) => void
  serverFiltered?: boolean
  // Let the list be wider than the box, up to 32rem, for long labels. Never set
  // it inside a dialog, because the list would stick out of the dialog and
  // cover what is below it.
  growToFit?: boolean
}

// A dropdown with a search box. The list is drawn in the page's body (a
// portal), because a Card cuts off what sticks out of it. Base UI places it,
// flips it when there is no room, and closes it on Escape or a click outside.
export function Combobox({
  value,
  onChange,
  options,
  placeholder = 'Select...',
  emptyMessage = 'No results',
  className,
  triggerClassName,
  disabled,
  clearable,
  renderSelected,
  onSearchChange,
  serverFiltered,
  growToFit,
}: ComboboxProps) {
  const [open, setOpen] = React.useState(false)
  const anchorRef = React.useRef<HTMLDivElement>(null)

  // Keep only the first option of each value. Two with the same value would
  // share a React key, and the row would be drawn twice. Some lists do repeat
  // one, such as the time zones.
  const dedupedOptions = React.useMemo(() => {
    const seen = new Map<string, ComboboxOption>()
    for (const o of options) {
      if (!seen.has(o.value)) seen.set(o.value, o)
    }
    return Array.from(seen.values())
  }, [options])

  const selected = dedupedOptions.find(o => o.value === value)

  const handleSelect = (val: string) => {
    onChange(val)
    setOpen(false)
  }

  const handleClear = (e: React.MouseEvent) => {
    e.stopPropagation()
    onChange('')
  }

  return (
    <PopoverPrimitive.Root open={open} onOpenChange={setOpen}>
      <div ref={anchorRef} className={cn('w-full min-w-0', className)}>
        <PopoverPrimitive.Trigger
          render={
            <button
              type="button"
              disabled={disabled}
              className={cn(
                'w-full min-w-0 flex items-center justify-between gap-2 rounded-md border border-input bg-background px-3 py-2 text-sm text-foreground',
                'ring-offset-background focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring focus-visible:ring-offset-2',
                'disabled:cursor-not-allowed disabled:opacity-50',
                !selected && 'text-muted-foreground',
                triggerClassName,
              )}
              aria-haspopup="listbox"
            >
              <span className="flex items-center gap-2 min-w-0 truncate">
                {selected?.prefix}
                <span className="truncate">
                  {renderSelected ? renderSelected(selected) : (selected?.label ?? placeholder)}
                </span>
              </span>
              <span className="flex items-center gap-1 shrink-0">
                {clearable && selected && !disabled && (
                  <span
                    role="button"
                    tabIndex={-1}
                    aria-label="Clear selection"
                    onClick={handleClear}
                    className="h-5 w-5 rounded text-muted-foreground hover:text-foreground hover:bg-accent flex items-center justify-center"
                  >
                    <X size={12} />
                  </span>
                )}
                <ChevronsUpDown size={14} className="text-muted-foreground" />
              </span>
            </button>
          }
        />
      </div>

      <PopoverPrimitive.Portal>
        <PopoverPrimitive.Positioner
          anchor={anchorRef}
          side="bottom"
          align="start"
          sideOffset={4}
          className="isolate z-50 outline-none"
        >
          <PopoverPrimitive.Popup
            // The list is as wide as the box. --available-width is the room in
            // the window and not in the dialog, so a wider list would stick out
            // of a dialog. growToFit allows that outside one.
            //
            // The height is limited to the room that Base UI measured, so a
            // long list scrolls.
            style={{
              minWidth: 'var(--anchor-width)',
              maxWidth: growToFit
                ? 'min(32rem, var(--available-width))'
                : 'var(--anchor-width)',
              maxHeight: 'var(--available-height)',
            }}
            className={cn(
              'flex flex-col overflow-hidden rounded-md border border-border bg-popover text-popover-foreground shadow-md outline-none',
              'data-open:animate-in data-open:fade-in-0 data-open:zoom-in-95 data-closed:animate-out data-closed:fade-out-0 data-closed:zoom-out-95',
            )}
          >
            <Command
              shouldFilter={!serverFiltered}
              filter={comboboxFilter}
              className="flex flex-1 flex-col min-h-0"
            >
              <CommandInput placeholder="Search..." autoFocus onValueChange={onSearchChange} />
              {/* The list scrolls in the room below the search box. Without
                  min-h-0 it would not get smaller than its content. */}
              <CommandList className="flex-1 min-h-0 overflow-y-auto">
                <CommandEmpty>{emptyMessage}</CommandEmpty>
                <CommandGroup>
                  {dedupedOptions.map(opt => (
                    <CommandItem
                      key={opt.value}
                      {...comboboxItem(opt)}
                      onSelect={() => handleSelect(opt.value)}
                    >
                      {/* A long label is cut off, so show all of it in the
                          tooltip. */}
                      <span className="flex items-center gap-2 min-w-0 flex-1 truncate" title={opt.label}>
                        {opt.prefix}
                        <span className="truncate">{opt.label}</span>
                      </span>
                      <Check
                        size={14}
                        className={cn('ml-2', value === opt.value ? 'opacity-100' : 'opacity-0')}
                      />
                    </CommandItem>
                  ))}
                </CommandGroup>
              </CommandList>
            </Command>
          </PopoverPrimitive.Popup>
        </PopoverPrimitive.Positioner>
      </PopoverPrimitive.Portal>
    </PopoverPrimitive.Root>
  )
}

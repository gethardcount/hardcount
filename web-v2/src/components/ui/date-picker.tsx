import * as React from 'react'
import { format, parse, isValid } from 'date-fns'
import { DayPicker } from 'react-day-picker'
import { Popover as PopoverPrimitive } from '@base-ui/react/popover'
import { Calendar, X, ChevronDown } from 'lucide-react'
import { cn } from '@/lib/utils'
import { Button } from '@/components/ui/button'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import { dayAsDate, pickerDays } from '@/lib/datePickerDays'
import type { EffectiveNow } from '@/lib/effectiveNow'

// DatePicker picks a day (yyyy-mm-dd) in the account's zone. Give it that zone
// (useTenantTimezone) and the current time, from useNowFor or wallClockNow().
// From these it knows which day is today. While now is undefined, the field is
// disabled.
interface DatePickerProps {
  value: string                    // yyyy-mm-dd, or ''
  onChange: (value: string) => void
  timeZone: string
  now: EffectiveNow | undefined
  min?: string                     // The first day that can be picked, yyyy-mm-dd
  placeholder?: string
  className?: string
}

// How the user sees a day ("May 4, 2026"). onChange gets yyyy-MM-dd.
const DISPLAY_FORMAT = 'MMM d, yyyy'

// What can be typed, tried in this order. "01-02-2026" fits two of them, and
// the first one wins.
const PARSE_FORMATS = [
  'yyyy-MM-dd',
  'MMM d, yyyy', 'MMM d yyyy',
  'MMMM d, yyyy', 'MMMM d yyyy',
  'd MMM yyyy', 'd MMMM yyyy',
  'M/d/yyyy', 'MM/dd/yyyy',
  'M-d-yyyy', 'MM-dd-yyyy',
] as const

// What came of the typed text. The two errors have different messages: one says
// to fix the format, the other to choose a later day.
type ParseResult =
  | { ok: true; value: string }              // parsed + within range
  | { ok: false; reason: 'format' }          // didn't match any accepted format
  | { ok: false; reason: 'min' }             // parsed fine but earlier than min

// parseTypedDate reads what was typed. It takes several spaces as one, as in a
// pasted "Jul   1,  2026".
function parseTypedDate(input: string, min?: string): ParseResult | { ok: true; value: '' } {
  const trimmed = input.trim().replace(/\s+/g, ' ')
  if (!trimmed) return { ok: true, value: '' }
  for (const f of PARSE_FORMATS) {
    const d = parse(trimmed, f, new Date())
    if (isValid(d)) {
      const day = format(d, 'yyyy-MM-dd')
      // yyyy-mm-dd days compare correctly as text.
      if (min && day < min) return { ok: false, reason: 'min' }
      return { ok: true, value: day }
    }
  }
  return { ok: false, reason: 'format' }
}

export function DatePicker({ value, onChange, timeZone, now, min, placeholder = 'Pick a date', className }: DatePickerProps) {
  const [open, setOpen] = React.useState(false)
  const [inputText, setInputText] = React.useState('')
  const [errorReason, setErrorReason] = React.useState<null | 'format' | 'min'>(null)
  const hasError = errorReason !== null
  // The calendar opens below the whole field, not below the small button.
  const anchorRef = React.useRef<HTMLDivElement>(null)
  const inputRef = React.useRef<HTMLInputElement>(null)
  const errorId = React.useId()

  const selectedDate = value ? dayAsDate(value) : undefined
  const minDate = min ? dayAsDate(min) : undefined

  // When the value changes from outside, show it in the field, but not:
  //
  //   1. While the user is typing, because their text would be lost.
  //   2. While there is an error. Our own commit then cleared the value, and
  //      the user must still see the wrong text to fix it.
  React.useEffect(() => {
    if (inputRef.current && document.activeElement === inputRef.current) return
    if (hasError) return
    setInputText(value ? format(dayAsDate(value), DISPLAY_FORMAT) : '')
  }, [value, hasError])

  // When min changes, clear the error about it, because the day may be valid
  // now. An error about the format stays.
  //
  // Read the error inside setErrorReason and keep it out of the dependencies.
  // Otherwise this would run again when the error is set, and clear it at once.
  React.useEffect(() => {
    setErrorReason(prev => (prev === 'min' ? null : prev))
  }, [min])

  const commitInput = () => {
    const result = parseTypedDate(inputText, min)
    if (!result.ok) {
      // Show the error and clear the parent's value, so that its form cannot be
      // submitted. The wrong text stays in the field, so that the user can fix
      // it.
      setErrorReason(result.reason)
      if (value !== '') onChange('')
      return
    }
    setErrorReason(null)
    if (result.value === '') {
      if (value) onChange('')
    } else if (result.value !== value) {
      onChange(result.value)
      // Show "5/4/2026" as "May 4, 2026" at once. The effect above would do it
      // only after the parent has the value.
      setInputText(format(dayAsDate(result.value), DISPLAY_FORMAT))
    }
  }

  const handleSelect = (day: Date | undefined) => {
    if (day) {
      // Clear the error before onChange. While there is one, the effect above
      // does not update the field, and the wrong text would stay after a day
      // was picked.
      setErrorReason(null)
      onChange(format(day, 'yyyy-MM-dd'))
      setOpen(false)
    }
  }

  const handleClear = () => {
    onChange('')
    setInputText('')
    setErrorReason(null)
    inputRef.current?.focus()
  }

  if (now === undefined) {
    return (
      <div className={cn('relative', className)}>
        <div className="flex h-9 items-center gap-1.5 rounded-md border border-input bg-transparent dark:bg-input/30 px-2.5 opacity-50 cursor-not-allowed">
          <Calendar className="h-4 w-4 text-muted-foreground shrink-0" />
          <input
            type="text"
            value={inputText}
            placeholder={placeholder}
            readOnly
            disabled
            className="flex-1 min-w-0 bg-transparent outline-none text-sm placeholder:text-muted-foreground cursor-not-allowed"
          />
        </div>
      </div>
    )
  }
  const { today, todayAllowed } = pickerDays(now, timeZone, min)
  const todayDate = dayAsDate(today)

  return (
    <PopoverPrimitive.Root open={open} onOpenChange={setOpen}>
      <div ref={anchorRef} className={cn('relative', className)}>
        <div
          className={cn(
            'flex h-9 items-center gap-1.5 rounded-md border bg-transparent dark:bg-input/30 px-2.5 transition-colors cursor-text',
            'has-[input:focus-visible]:border-ring has-[input:focus-visible]:ring-3 has-[input:focus-visible]:ring-ring/50',
            hasError ? 'border-destructive' : 'border-input',
          )}
          onClick={(e) => {
            // A click anywhere in the field puts the cursor in it, except on
            // its buttons.
            if (e.target === e.currentTarget) inputRef.current?.focus()
          }}
        >
          <Calendar className="h-4 w-4 text-muted-foreground shrink-0" />
          <input
            ref={inputRef}
            type="text"
            value={inputText}
            onChange={(e) => { setInputText(e.target.value); if (hasError) setErrorReason(null) }}
            onBlur={commitInput}
            onKeyDown={(e) => {
              if (e.key === 'Enter') {
                e.preventDefault()
                commitInput()
                setOpen(false)
              } else if (e.key === 'ArrowDown' && !open) {
                e.preventDefault()
                setOpen(true)
              }
            }}
            placeholder={placeholder}
            aria-invalid={hasError || undefined}
            aria-describedby={hasError ? errorId : undefined}
            autoComplete="off"
            spellCheck={false}
            className="flex-1 min-w-0 bg-transparent outline-none text-sm placeholder:text-muted-foreground"
          />
          {value && (
            <button
              type="button"
              onClick={handleClear}
              aria-label="Clear date"
              className="p-0.5 rounded-sm hover:bg-muted text-muted-foreground hover:text-foreground transition-colors"
            >
              <X className="h-3.5 w-3.5" />
            </button>
          )}
          {/* This button opens the calendar. Base UI opens and closes it, and
              keeps a dialog around it open when Escape closes only the
              calendar. */}
          <PopoverPrimitive.Trigger
            render={
              <button
                type="button"
                aria-label={open ? 'Close calendar' : 'Open calendar'}
                className="p-0.5 rounded-sm hover:bg-muted text-muted-foreground hover:text-foreground transition-colors"
              >
                <ChevronDown className={cn('h-3.5 w-3.5 transition-transform', open && 'rotate-180')} />
              </button>
            }
          />
        </div>
        {errorReason === 'format' && (
          <p id={errorId} role="alert" className="text-xs text-destructive mt-1">Couldn’t read that date. Try <span className="font-mono">2026-05-04</span> or <span className="font-mono">May 4, 2026</span>.</p>
        )}
        {errorReason === 'min' && minDate && (
          <p id={errorId} role="alert" className="text-xs text-destructive mt-1">
            Date must be on or after <span className="font-mono">{format(minDate, DISPLAY_FORMAT)}</span>.
          </p>
        )}
      </div>

      {/* The calendar is drawn in the page's body (a portal), because a Card
          cuts off what sticks out of it. */}
      <PopoverPrimitive.Portal>
        <PopoverPrimitive.Positioner
          anchor={anchorRef}
          side="bottom"
          align="start"
          sideOffset={6}
          className="isolate z-50 outline-none"
        >
          <PopoverPrimitive.Popup
            // Leave the cursor in the field when the calendar opens. Otherwise
            // the field loses the focus, which reads the typed text. A
            // half-typed "Jul 1" would then be an error and be cleared.
            initialFocus={false}
            className="z-50 rounded-lg border border-border bg-popover p-3 text-popover-foreground shadow-lg ring-1 ring-foreground/10 outline-none data-open:animate-in data-open:fade-in-0 data-open:zoom-in-95 data-closed:animate-out data-closed:fade-out-0 data-closed:zoom-out-95"
          >
            <DayPicker
              mode="single"
              selected={selectedDate}
              onSelect={handleSelect}
              // Today in the account's zone, not the browser's. An empty field
              // opens on its month.
              today={todayDate}
              // An empty field opens on the month of minDate, or else of today.
              // Without this, it would open on January of minDate's year
              // (startMonth below), where no day can be chosen.
              defaultMonth={selectedDate ?? minDate}
              showOutsideDays
              className="hardcount-cal"
              disabled={minDate ? { before: minDate } : undefined}
              // Lists for the month and the year. Otherwise a year far away
              // would take 12 clicks each.
              captionLayout="dropdown"
              // The years in the list. They start with that of minDate, because
              // earlier ones cannot be chosen, or else 5 years ago. They end in
              // 10 years, because a credit can expire that late.
              startMonth={minDate ? new Date(minDate.getFullYear(), 0) : new Date(todayDate.getFullYear() - 5, 0)}
              endMonth={new Date(todayDate.getFullYear() + 10, 11)}
            />
            <style>{`
              .hardcount-cal { --accent: var(--primary); }
              .hardcount-cal .rdp-month_caption { display:flex; align-items:center; justify-content:center; padding:0 0 8px; }
              .hardcount-cal .rdp-caption_label { font-size:14px; font-weight:600; color:var(--foreground); }
              /* Dropdown caption (captionLayout="dropdown"). Native <select>
                 theming differs across browsers; we strip the OS chrome and
                 style a compact pill that matches the rest of the popover.
                 .rdp-dropdowns is the flex row holding both selects; each
                 select is wrapped in a .rdp-dropdown_root span by the lib. */
              .hardcount-cal .rdp-dropdowns { display:flex; gap:6px; align-items:center; }
              .hardcount-cal .rdp-dropdown_root { position:relative; }
              .hardcount-cal .rdp-dropdown { appearance:none; -webkit-appearance:none; background:transparent; border:1px solid var(--border); border-radius:6px; padding:4px 22px 4px 8px; font-size:13px; font-weight:600; color:var(--foreground); cursor:pointer; outline:none; }
              .hardcount-cal .rdp-dropdown:hover { border-color:var(--ring); }
              .hardcount-cal .rdp-dropdown:focus-visible { border-color:var(--ring); box-shadow:0 0 0 3px color-mix(in oklab, var(--ring) 50%, transparent); }
              .hardcount-cal .rdp-dropdown_root::after { content:''; position:absolute; right:8px; top:50%; transform:translateY(-25%); width:0; height:0; border-left:4px solid transparent; border-right:4px solid transparent; border-top:4px solid var(--muted-foreground); pointer-events:none; }
              .hardcount-cal .rdp-caption_label[aria-hidden='true'] { display:none; }
              .hardcount-cal .rdp-button_previous, .hardcount-cal .rdp-button_next { position:absolute; top:12px; padding:6px; border-radius:6px; color:var(--muted-foreground); cursor:pointer; border:none; background:none; display:flex; }
              /* No hand or hover on an end arrow: at the first or last month
                 the library marks it aria-disabled but keeps it in place. */
              .hardcount-cal .rdp-button_previous[aria-disabled='true'], .hardcount-cal .rdp-button_next[aria-disabled='true'] { cursor:default; }
              .hardcount-cal .rdp-button_previous:not([aria-disabled='true']):hover, .hardcount-cal .rdp-button_next:not([aria-disabled='true']):hover { background:var(--accent); color:var(--primary-foreground); }
              .hardcount-cal .rdp-button_previous { left:12px; }
              .hardcount-cal .rdp-button_next { right:12px; }
              .hardcount-cal .rdp-weekday { width:36px; text-align:center; font-size:11px; font-weight:600; color:var(--muted-foreground); padding:4px 0; text-transform:uppercase; letter-spacing:0.05em; }
              .hardcount-cal .rdp-day { width:36px; height:36px; display:flex; align-items:center; justify-content:center; }
              .hardcount-cal .rdp-day_button { width:100%; height:100%; display:flex; align-items:center; justify-content:center; border-radius:8px; cursor:pointer; transition:all 0.15s; border:none; background:none; color:var(--foreground); font-size:13px; }
              /* Hover is a SUBTLE tint so the solid-primary selected day stays
                 unmistakable — previously hover reused --accent (= --primary),
                 making a hovered cell look identical to the selected one. */
              .hardcount-cal .rdp-day_button:hover { background: color-mix(in oklab, var(--primary) 16%, var(--popover)); color: var(--popover-foreground); }
              .hardcount-cal .rdp-selected .rdp-day_button { background:var(--primary); color:var(--primary-foreground); font-weight:700; box-shadow:0 0 0 2px var(--popover), 0 0 0 3px color-mix(in oklab, var(--primary) 45%, transparent); }
              .hardcount-cal .rdp-selected .rdp-day_button:hover { background:var(--primary); color:var(--primary-foreground); opacity:0.92; }
              .hardcount-cal .rdp-today .rdp-day_button { font-weight:700; position:relative; }
              .hardcount-cal .rdp-today .rdp-day_button::after { content:''; position:absolute; bottom:3px; left:50%; transform:translateX(-50%); width:4px; height:4px; border-radius:50%; background:var(--primary); }
              .hardcount-cal .rdp-selected.rdp-today .rdp-day_button::after { background:var(--primary-foreground); }
              .hardcount-cal .rdp-outside .rdp-day_button { color:var(--muted-foreground); opacity:0.4; }
              .hardcount-cal .rdp-disabled .rdp-day_button { opacity:0.25; cursor:not-allowed; }
              .hardcount-cal .rdp-nav { display:flex; gap:4px; }
              .hardcount-cal .rdp-months { display:flex; gap:16px; }
              .hardcount-cal .rdp-weekdays { display:flex; }
              .hardcount-cal .rdp-week { display:flex; }
            `}</style>
            {/* The Today button. It has its own click handler, so it must check
                min too. The calendar above checks it only for its own days. */}
            {(() => {
              const todayBlocked = !todayAllowed
              const todayBtn = (
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  className="text-xs"
                  disabled={todayBlocked}
                  onClick={() => {
                    // Clear the error, as when a day is picked.
                    setErrorReason(null)
                    onChange(today)
                    setOpen(false)
                  }}
                >
                  Today
                </Button>
              )
              return (
                <div className="border-t border-border mt-2 pt-2 flex justify-center">
                  {todayBlocked ? (
                    // Say why the button is disabled. The browser's own title
                    // does not show on a disabled button, so use Tooltip. The
                    // span around the button can take the focus, which a
                    // disabled button cannot.
                    <Tooltip>
                      <TooltipTrigger render={<span className="inline-block cursor-not-allowed" />}>
                        {todayBtn}
                      </TooltipTrigger>
                      <TooltipContent>
                        Today is below the minimum allowed date ({format(minDate!, DISPLAY_FORMAT)}).
                      </TooltipContent>
                    </Tooltip>
                  ) : (
                    todayBtn
                  )}
                </div>
              )
            })()}
          </PopoverPrimitive.Popup>
        </PopoverPrimitive.Positioner>
      </PopoverPrimitive.Portal>
    </PopoverPrimitive.Root>
  )
}

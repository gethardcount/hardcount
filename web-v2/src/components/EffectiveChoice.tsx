import { EFFECTIVE_LABELS, EFFECTIVE_QUESTION, type PriceEffective } from '@/lib/pricingCopy'

// EffectiveChoice asks when a change to a used plan starts: at each customer's
// next billing period, which is the default, or now. hint returns the line
// under a choice, or nothing. For a plan that nobody has used, leave it out,
// because the change then starts at once.
export function EffectiveChoice({ name, question = EFFECTIVE_QUESTION, value, onChange, hint, disabled }: {
  name: string
  question?: string
  value: PriceEffective
  onChange: (e: PriceEffective) => void
  hint?: (e: PriceEffective) => string
  disabled?: boolean
}) {
  return (
    <fieldset className="space-y-2" disabled={disabled}>
      <legend className="text-sm font-medium text-foreground mb-2">{question}</legend>
      {(['next_period', 'from_now'] as const).map(e => (
        <div key={e} className="flex items-start gap-2">
          <input
            type="radio"
            id={`${name}-${e}`}
            name={name}
            checked={value === e}
            onChange={() => onChange(e)}
            aria-describedby={hint ? `${name}-${e}-hint` : undefined}
            className="mt-0.5 h-4 w-4 shrink-0 accent-primary cursor-pointer disabled:cursor-default"
          />
          <div className="space-y-0.5">
            <label htmlFor={`${name}-${e}`} className="block text-sm text-foreground cursor-pointer in-disabled:cursor-default">{EFFECTIVE_LABELS[e]}</label>
            {hint && <p id={`${name}-${e}-hint`} className="text-xs text-muted-foreground">{hint(e)}</p>}
          </div>
        </div>
      ))}
    </fieldset>
  )
}

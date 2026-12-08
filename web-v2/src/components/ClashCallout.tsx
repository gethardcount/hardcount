import { Callout } from '@/components/Callout'
import { waitingRemovalClashCopy } from '@/lib/pricingCopy'

// ClashCallout says a change from now was refused because of a price waiting
// to be removed (lib/pricingCopy waitingRemovalClash), and what to do.
export function ClashCallout({ what, planId, priceId }: { what: 'price' | 'update'; planId: string; priceId: string }) {
  const c = waitingRemovalClashCopy(what, planId, priceId)
  return (
    <Callout
      tone="amber"
      role="alert"
      title={c.title}
      details={
        <div className="space-y-1.5">
          <p>{c.details}</p>
          <code className="block break-all select-all rounded bg-background px-2 py-1 font-mono text-xs text-foreground">{c.call}</code>
        </div>
      }
      detailsLabel="How to remove it from now"
    >
      {c.sentence}
    </Callout>
  )
}

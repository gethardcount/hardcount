import { useSearchParams } from 'react-router-dom'
import { usePageTitle } from '@/hooks/usePageTitle'
import { useCustomerSurface } from '@/hooks/useCustomerSurface'
import { CheckCircle2, AlertCircle, ShieldCheck } from 'lucide-react'
import { Card, CardContent } from '@/components/ui/card'
import { HardcountLogo } from '@/components/HardcountLogo'

// PaymentMethodAddedPage is where Stripe sends a customer after they added a
// card, or canceled that (?status=cancel). Customers have no sign-in, so
// nothing comes after this page (ADR-051).
//
// Do not look up the new card here. Stripe tells Hardcount about it a little
// later, so it may not be there yet.
export default function PaymentMethodAddedPage() {
  useCustomerSurface()
  usePageTitle('Payment method added')
  const [searchParams] = useSearchParams()
  const canceled = searchParams.get('status') === 'cancel'

  return (
    <div className="min-h-screen bg-background flex flex-col">
      <header className="border-b border-border bg-card">
        <div className="max-w-2xl mx-auto px-4 py-4">
          <HardcountLogo />
        </div>
      </header>
      <main className="flex-1 flex items-center justify-center px-4 py-12">
        <Card className="w-full max-w-md">
          <CardContent className="p-8 text-center space-y-4">
            {canceled ? (
              <>
                <AlertCircle className="mx-auto h-12 w-12 text-muted-foreground" />
                <h1 className="text-xl font-semibold text-foreground">Setup canceled</h1>
                <p className="text-sm text-muted-foreground">
                  Your payment method was not added. To add one later, ask
                  your billing contact for a new link.
                </p>
              </>
            ) : (
              <>
                <CheckCircle2 className="mx-auto h-12 w-12 text-emerald-500" />
                <h1 className="text-xl font-semibold text-foreground">Payment method added</h1>
                <p className="text-sm text-muted-foreground">
                  Your card is saved for later payments. You can close this tab.
                </p>
                <div className="flex items-start gap-2 rounded-md bg-muted/50 px-3 py-2 text-left mt-6">
                  <ShieldCheck size={16} className="text-muted-foreground shrink-0 mt-0.5" />
                  <p className="text-xs text-muted-foreground">
                    Your card details went directly to our payment processor (Stripe). We never see, store, or transmit your card number.
                  </p>
                </div>
              </>
            )}
          </CardContent>
        </Card>
      </main>
    </div>
  )
}

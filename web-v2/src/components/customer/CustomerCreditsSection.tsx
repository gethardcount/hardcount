import { useState } from 'react'
import { Link } from 'react-router-dom'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { ChevronDown, ChevronRight } from 'lucide-react'
import { toast } from 'sonner'

import { api, formatCents, formatCentsBare, formatDate, type Customer } from '@/lib/api'
import { creditExpiryLabel } from '@/lib/dates'
import { creditTotalsLine, grantState, grantRevokedLine, grantUsedCents, ledgerEntryLabel, ledgerEntryTitle, splitGrants } from '@/lib/customerCredits'
import { invalidateMoneySurfaces } from '@/lib/invalidateMoney'
import { useCustomerCreditFigure } from '@/hooks/useCustomerCreditFigure'
import { useNowFor } from '@/hooks/useNow'
import { Section } from '@/components/page/Section'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { CreditDialog } from '@/pages/Credits'
import { SellCreditDialog } from '@/components/SellCreditDialog'

// CustomerCreditsSection is the Credits section of the customer page:
//
// - for each currency, the credit that is left, what it is made of, and how far
//   below zero it is (lib/liveCredit);
// - where the credit went: granted, used by invoices, expired, revoked,
//   deducted;
// - every grant, with the finished ones behind a toggle;
// - the newest ledger entries;
// - Sell credit, which the customer pays for, and Grant credit, which is free.
//
// Every amount is in its own currency (ADR-129). currency is only the default
// of the grant dialog. Whether a grant has expired depends on the customer's
// now. Until that is known, a grant with credit left shows as active.
export function CustomerCreditsSection({ customer, currency, readOnly }: {
  customer: Customer
  currency?: string
  readOnly?: boolean
}) {
  const customerId = customer.id
  const qc = useQueryClient()
  const now = useNowFor(customer)
  const [showFinished, setShowFinished] = useState(false)
  const [grantOpen, setGrantOpen] = useState(false)
  const [sellOpen, setSellOpen] = useState(false)

  // The queries of the figure at the top of the page, so each runs once. If one
  // fails, show a dash and Retry, never zero.
  const { figure, live, settled: balance } = useCustomerCreditFigure(customerId)
  const grants = useQuery({
    queryKey: ['credit-grants', customerId, 'all'],
    queryFn: () => api.listCreditGrants(customerId, true),
  })
  // The key starts with 'credits', so that invalidateMoneySurfaces refreshes
  // it.
  const ledger = useQuery({
    queryKey: ['credits', 'customer-recent-ledger', customerId],
    queryFn: () => api.listLedger(customerId, { limit: 5, sort: 'created_at', dir: 'desc' }),
  })

  const split = splitGrants(grants.data?.grants ?? [], now)
  const shown = showFinished ? [...split.active, ...split.finished] : split.active
  // Where the credit of each currency went.
  const totalsBy = new Map((balance.data?.data ?? []).map(b => [b.currency, b]))
  const remaining = new Map((grants.data?.remaining_by_currency ?? []).map(r => [r.currency, r]))

  return (
    <Section
      title="Credit"
      description="Prepaid balance that pays this customer's usage invoices."
      actions={
        !readOnly && (
          <>
            <Button size="sm" onClick={() => setSellOpen(true)}>Sell credit</Button>
            <Button variant="outline" size="sm" onClick={() => setGrantOpen(true)}>Grant credit</Button>
          </>
        )
      }
    >
      <div className="space-y-5">
        <div>
          <p className="text-xs text-muted-foreground">{figure?.label ?? 'Credit left'}</p>
          {live.isError && balance.isError ? (
            <div className="mt-1 flex items-center gap-2">
              <p className="text-xl font-semibold" title="Couldn't load the credit balance">—</p>
              <Button variant="outline" size="xs" onClick={() => { void live.refetch(); void balance.refetch() }}>Retry</Button>
            </div>
          ) : !figure ? (
            <p className="mt-1 text-xl font-semibold tabular-nums">—</p>
          ) : figure.figures.length === 0 ? (
            <p className="mt-1 text-xl font-semibold tabular-nums">{currency ? formatCents(0, currency) : formatCentsBare(0)}</p>
          ) : (
            // One block for each currency, because credit pays only invoices in
            // its own currency.
            <div className="mt-1 flex flex-wrap gap-x-8 gap-y-3">
              {figure.figures.map(f => {
                const t = totalsBy.get(f.currency)
                const totals = t ? creditTotalsLine(t, f.currency) : null
                const r = remaining.get(f.currency)
                return (
                  <div key={f.currency} className="min-w-0">
                    <p className="text-xl font-semibold tabular-nums">{formatCents(f.cents, f.currency)}</p>
                    {f.line && <p className="mt-0.5 text-xs text-muted-foreground tabular-nums">{f.line}</p>}
                    {f.pastZero && <p className="mt-0.5 text-xs text-warning-foreground tabular-nums">{f.pastZero}</p>}
                    {totals && <p className="mt-0.5 text-xs text-muted-foreground tabular-nums">{totals}</p>}
                    {r && (r.commit_remaining_cents > 0 || r.promotional_remaining_cents > 0) && (
                      // Show bought credit and free credit apart. Both are what
                      // is left, so together they are the balance, and not the
                      // granted total above.
                      <p className="mt-0.5 text-xs text-muted-foreground tabular-nums">
                        {r.commit_remaining_cents > 0 && <>Bought credit left {formatCents(r.commit_remaining_cents, f.currency)}</>}
                        {r.commit_remaining_cents > 0 && r.promotional_remaining_cents > 0 && ' · '}
                        {r.promotional_remaining_cents > 0 && <>Promotional credit left {formatCents(r.promotional_remaining_cents, f.currency)}</>}
                      </p>
                    )}
                  </div>
                )
              })}
            </div>
          )}
          {balance.isError && !live.isError && (
            // The credit that is left is known, but not where the rest went.
            <div className="mt-2 flex items-center gap-2">
              <p className="text-xs text-muted-foreground" title="Couldn't load where the credit went">—</p>
              <Button variant="outline" size="xs" onClick={() => balance.refetch()}>Retry</Button>
            </div>
          )}
          {figure?.note && (
            <div className="mt-2 flex flex-wrap items-center gap-2">
              <p className="text-xs text-muted-foreground">{figure.note}</p>
              <Button variant="outline" size="xs" onClick={() => live.refetch()}>Retry</Button>
            </div>
          )}
        </div>

        {(split.active.length > 0 || split.finished.length > 0) && (
          <div>
            <p className="mb-2 text-xs font-medium text-muted-foreground">Grants</p>
            {shown.some(g => g.grant_kind === 'commit' || g.grant_kind === 'promotional') && (
              <p className="mb-2 text-xs text-muted-foreground">
                Bought credit was paid for with a top-up. Promotional credit is free and is used up first.
              </p>
            )}
            {shown.length > 0 && (
              <div className="overflow-x-auto">
                <Table>
                  <TableHeader>
                    <TableRow>
                      <TableHead>Grant</TableHead>
                      <TableHead className="text-right">Granted</TableHead>
                      <TableHead className="text-right">Used</TableHead>
                      <TableHead className="text-right">Left</TableHead>
                      <TableHead>Expiry</TableHead>
                    </TableRow>
                  </TableHeader>
                  <TableBody>
                    {shown.map(g => {
                      const state = grantState(g, now)
                      return (
                        <TableRow key={g.id}>
                          <TableCell className="max-w-[16rem]">
                            <div className="flex items-center gap-2 min-w-0">
                              <span className="truncate text-sm" title={g.description}>{g.description || 'Credit grant'}</span>
                              {g.grant_kind === 'commit' && <Badge variant="info">Bought</Badge>}
                              {g.grant_kind === 'promotional' && <Badge variant="secondary">Promotional</Badge>}
                              {state === 'used_up' && <Badge variant="secondary">Used up</Badge>}
                              {state === 'expired' && <Badge variant="warning">Expired</Badge>}
                              {state === 'revoked' && <Badge variant="secondary">Removed</Badge>}
                              {state === 'deducted' && <Badge variant="secondary">Deducted</Badge>}
                            </div>
                          </TableCell>
                          <TableCell className="text-right text-sm tabular-nums">{formatCents(g.amount_cents, g.currency)}</TableCell>
                          <TableCell className="text-right text-sm tabular-nums">
                            {formatCents(grantUsedCents(g), g.currency)}
                            {grantRevokedLine(g) && (
                              <div className="text-xs text-muted-foreground whitespace-nowrap">{grantRevokedLine(g)}</div>
                            )}
                            {(g.deducted_cents ?? 0) > 0 && (
                              <div className="text-xs text-muted-foreground whitespace-nowrap">Deducted {formatCents(g.deducted_cents, g.currency)}</div>
                            )}
                          </TableCell>
                          <TableCell className="text-right text-sm font-medium tabular-nums">{formatCents(g.remaining_cents, g.currency)}</TableCell>
                          <TableCell className="text-sm text-muted-foreground whitespace-nowrap">{g.expires_at ? creditExpiryLabel(g.expires_at) : 'Never'}</TableCell>
                        </TableRow>
                      )
                    })}
                  </TableBody>
                </Table>
              </div>
            )}
            {split.finished.length > 0 && (
              <button
                type="button"
                aria-expanded={showFinished}
                onClick={() => setShowFinished(v => !v)}
                className="mt-2 inline-flex items-center gap-1 text-xs text-muted-foreground hover:text-foreground"
              >
                {showFinished ? <ChevronDown size={12} /> : <ChevronRight size={12} />}
                {showFinished ? 'Hide' : 'Show'} {split.finished.length} finished {split.finished.length === 1 ? 'grant' : 'grants'}
              </button>
            )}
          </div>
        )}

        {(ledger.data?.data.length ?? 0) > 0 && (
          <div>
            <div className="mb-2 flex items-baseline justify-between gap-3">
              <p className="text-xs font-medium text-muted-foreground">Latest entries</p>
              <Link to={`/credits?customer=${customerId}`} className="text-xs text-primary underline-offset-2 hover:underline">Full ledger</Link>
            </div>
            <ul className="divide-y divide-border rounded-md border border-border">
              {ledger.data!.data.map(e => (
                <li key={e.id} className="flex items-center justify-between gap-3 px-3 py-2 text-sm">
                  <div className="min-w-0">
                    <p className="truncate">
                      {ledgerEntryTitle(e)}
                      {e.invoice_id && (
                        <Link to={`/invoices/${e.invoice_id}`} className="ml-2 text-xs text-primary underline-offset-2 hover:underline">Invoice</Link>
                      )}
                    </p>
                    <p className="text-xs text-muted-foreground">
                      {ledgerEntryTitle(e) === ledgerEntryLabel(e.entry_type) ? '' : `${ledgerEntryLabel(e.entry_type)} · `}{formatDate(e.created_at)}
                    </p>
                  </div>
                  <span className={e.amount_cents < 0 ? 'shrink-0 tabular-nums' : 'shrink-0 tabular-nums text-success-foreground'}>
                    {e.amount_cents > 0 ? '+' : ''}{formatCents(e.amount_cents, e.currency)}
                  </span>
                </li>
              ))}
            </ul>
          </div>
        )}

        {grants.data && split.active.length === 0 && split.finished.length === 0 && (
          <p className="text-sm text-muted-foreground">No credits granted yet.</p>
        )}
      </div>

      {grantOpen && (
        <CreditDialog
          mode="grant"
          customerId={customerId}
          customerName={customer.display_name}
          currency={currency}
          open={grantOpen}
          onOpenChange={setGrantOpen}
          onDone={() => {
            setGrantOpen(false)
            toast.success('Credit granted')
            invalidateMoneySurfaces(qc, { customerId })
          }}
        />
      )}
      {sellOpen && <SellCreditDialog customerId={customerId} open={sellOpen} onOpenChange={setSellOpen} />}
    </Section>
  )
}

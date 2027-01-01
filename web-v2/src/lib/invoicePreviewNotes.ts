// The notes under the total of the Upcoming invoice card. The server writes
// them, for example about usage without a price.
export const NO_INVOICE_EXPECTED = 'No invoice is expected for this period.'

// invoicePreviewNotes returns the server's notes, and empty for an invoice
// without lines. If it is empty and there are no notes, the one note is
// NO_INVOICE_EXPECTED.
export function invoicePreviewNotes(p: { lines: readonly unknown[]; warnings?: readonly string[] | null }): { empty: boolean; notes: string[] } {
  const warnings = (p.warnings ?? []).map(w => w.trim()).filter(w => w !== '')
  const empty = p.lines.length === 0
  if (empty && warnings.length === 0) return { empty, notes: [NO_INVOICE_EXPECTED] }
  return { empty, notes: warnings }
}

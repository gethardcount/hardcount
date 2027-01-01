package tax

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stripe/stripe-go/v82"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/telemetry"
)

// stripeTaxOutcomes counts the times Stripe Tax could not work out a tax, for
// an alert: until it can again, no invoice is finalized and no credit bought.
// Calculations that work are not counted.
//
// outcome is always "refused". reason is credentials_unreadable,
// no_client_for_mode, no_country or api_error.
var stripeTaxOutcomes *prometheus.CounterVec

func init() {
	stripeTaxOutcomes = telemetry.RegisterCounterVec(prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "hardcount_tax_outcome_total",
		Help: "Count of non-happy Stripe tax outcomes, by outcome (refused) and reason.",
	}, []string{"outcome", "reason"}))
}

// StripeClientResolver returns the Stripe client of the tenant and mode on
// ctx. *payment.StripeClients implements it.
type StripeClientResolver interface {
	ResolveCtx(ctx context.Context) (*stripe.Client, error)
}

// StripeTaxProvider works out tax with Stripe Tax, in the account of the
// tenant on ctx. Calculate makes a tax_calculation, which expires after 90
// days. Commit makes a lasting tax_transaction from it, which is what Stripe's
// tax reports count.
//
// When Stripe fails, Calculate returns the error and the request is refused.
// It never uses another rate or zero instead (ADR-041).
type StripeTaxProvider struct {
	clients StripeClientResolver
}

// NewStripeTaxProvider returns a provider that gets its Stripe clients from
// clients. With nil, every Calculate fails.
func NewStripeTaxProvider(clients StripeClientResolver) *StripeTaxProvider {
	return &StripeTaxProvider{clients: clients}
}

func (*StripeTaxProvider) Name() string { return "stripe_tax" }

// clientForCtx returns nil without an error when Stripe is not connected for
// the tenant and mode on ctx, and an error when that could not be read.
func (p *StripeTaxProvider) clientForCtx(ctx context.Context) (*stripe.Client, error) {
	if p.clients == nil {
		return nil, nil
	}
	return p.clients.ResolveCtx(ctx)
}

func (p *StripeTaxProvider) Calculate(ctx context.Context, req Request) (*Result, error) {
	switch req.CustomerStatus {
	case StatusExempt:
		return exemptResult("stripe_tax", req, false, req.CustomerExemptReason), nil
	case StatusReverseCharge:
		return exemptResult("stripe_tax", req, true, ""), nil
	}
	if len(req.LineItems) == 0 {
		return &Result{Provider: "stripe_tax"}, nil
	}

	// Check the connection before the customer's details. With no Stripe
	// connected, the operator must hear that, and not that the customer has no
	// country.
	livemode, err := postgres.Livemode(ctx)
	if err != nil {
		return nil, err
	}
	client, err := p.clientForCtx(ctx)
	if err != nil {
		return p.handleFailure(ctx, livemode, "credentials_unreadable",
			fmt.Errorf("stripe tax: read Stripe credentials for livemode=%v: %w", livemode, err))
	}
	if client == nil {
		return p.handleFailure(ctx, livemode, "no_client_for_mode",
			fmt.Errorf("stripe tax: no Stripe credentials connected for livemode=%v — connect Stripe in Settings → Payments or change tax provider", livemode))
	}

	// Without a country, Stripe cannot tell which tax applies.
	if req.CustomerAddress.Country == "" {
		return p.handleFailure(ctx, livemode, "no_country",
			fmt.Errorf("stripe tax: customer has no country on billing profile"))
	}

	params := p.buildParams(req)

	// Keep what is sent, for the tax_calculations row.
	reqRaw, _ := json.Marshal(params)

	calc, err := client.V1TaxCalculations.Create(ctx, params)
	if err != nil {
		return p.handleFailure(ctx, livemode, "api_error", fmt.Errorf("stripe tax: %w", err))
	}
	// Stripe sends only the first page of a long invoice's lines. Read the
	// others too, so every line gets its tax.
	if calc.LineItems != nil && calc.LineItems.HasMore {
		all := make([]*stripe.TaxCalculationLineItem, 0, len(req.LineItems))
		for li, lerr := range client.V1TaxCalculations.ListLineItems(ctx, &stripe.TaxCalculationListLineItemsParams{Calculation: stripe.String(calc.ID)}) {
			if lerr != nil {
				return p.handleFailure(ctx, livemode, "api_error", fmt.Errorf("stripe tax: list calculation line items: %w", lerr))
			}
			all = append(all, li)
		}
		calc.LineItems.Data, calc.LineItems.HasMore = all, false
	}

	result, err := p.mapResult(calc, req)
	if err != nil {
		return nil, err
	}
	result.RequestRaw = reqRaw
	result.ResponseRaw, _ = json.Marshal(calc)
	return result, nil
}

// handleFailure logs and counts a failed calculation and returns its error, so
// the request is refused. Never fall back to a manual rate or to zero: the
// tenant chose to charge tax, and the invoice would be wrong without anyone
// noticing (ADR-041).
func (p *StripeTaxProvider) handleFailure(ctx context.Context, livemode bool, reason string, failErr error) (*Result, error) {
	slog.WarnContext(ctx, "stripe tax failed, refusing the request",
		"reason", reason, "error", failErr,
		"mode", domain.ModeName(livemode),
	)
	stripeTaxOutcomes.WithLabelValues("refused", reason).Inc()
	return nil, failErr
}

// Commit makes a tax_transaction from an earlier calculation, for an invoice
// that was issued. It can be called again, and never records the tax twice:
//
//   - Within 24 hours Stripe repeats its first answer, because the idempotency
//     key is made from the invoice. So a transaction whose ID was lost is
//     found again.
//   - Later, if there is no transaction, Stripe makes one. That works until
//     the calculation expires, 90 days after it was made.
//   - Later, if there is one, Stripe refuses and names it. Commit reads it
//     and, when its reference is this invoice, returns its ID
//     (existingTransaction).
//
// NextTry keeps the wait between tries under those 24 hours.
func (p *StripeTaxProvider) Commit(ctx context.Context, calcRef, invoiceID string) (CommitResult, error) {
	if calcRef == "" {
		return CommitResult{}, nil
	}
	client, err := p.clientForCtx(ctx)
	if err != nil {
		return CommitResult{}, fmt.Errorf("stripe tax: commit calculation %s for invoice %s: read Stripe credentials: %w", calcRef, invoiceID, err)
	}
	if client == nil {
		// Stripe was connected when the calculation was made, and is not now.
		// Return an error: nothing was recorded, and an empty result would
		// count as done.
		return CommitResult{}, fmt.Errorf("stripe tax: commit calculation %s for invoice %s: no Stripe credentials connected for this mode", calcRef, invoiceID)
	}
	params := &stripe.TaxTransactionCreateFromCalculationParams{
		Calculation: stripe.String(calcRef),
		Reference:   stripe.String(invoiceID),
	}
	params.IdempotencyKey = stripe.String("hardcount_tax_commit_" + invoiceID)
	txn, err := client.V1TaxTransactions.CreateFromCalculation(ctx, params)
	if err != nil {
		if id := existingTransaction(ctx, client, err, calcRef, invoiceID); id != "" {
			return CommitResult{TransactionID: id, Lines: transactionLines(ctx, client, id, invoiceID)}, nil
		}
		return CommitResult{}, fmt.Errorf("stripe tax: commit calculation %s for invoice %s: %w", calcRef, invoiceID, err)
	}
	return CommitResult{TransactionID: txn.ID, Lines: transactionLines(ctx, client, txn.ID, invoiceID)}, nil
}

// transactionLines reads the lines of a transaction, for credit notes to
// reverse line by line. It returns nil when it cannot; notes then reverse one
// amount for the whole.
//
// It is a request of its own. Asking for the lines within the commit would
// change that request, and Stripe refuses a changed request under the same
// idempotency key.
func transactionLines(ctx context.Context, client *stripe.Client, txnID, invoiceID string) []domain.TaxTransactionLine {
	params := &stripe.TaxTransactionListLineItemsParams{Transaction: stripe.String(txnID)}
	params.Limit = stripe.Int64(100)
	var lines []domain.TaxTransactionLine
	for li, err := range client.V1TaxTransactions.ListLineItems(ctx, params) {
		if err != nil {
			slog.WarnContext(ctx, "stripe tax: the committed transaction's lines could not be read; its credit notes will be reversed as flat amounts",
				"invoice_id", invoiceID, "tax_transaction_id", txnID, "error", err)
			return nil
		}
		lines = append(lines, domain.TaxTransactionLine{
			ID:          li.ID,
			Ref:         li.Reference,
			AmountCents: li.Amount,
			TaxCents:    li.AmountTax,
			Inclusive:   li.TaxBehavior == stripe.TaxTransactionLineItemTaxBehaviorInclusive,
		})
	}
	return lines
}

// alreadyCommitted finds the transaction's ID in Stripe's refusal to commit a
// calculation twice.
var alreadyCommitted = regexp.MustCompile(`already created tax transaction (tax_[A-Za-z0-9]+)`)

// existingTransaction returns the ID of the transaction that Stripe named when
// it refused a commit, or "". It is the one an earlier commit made and whose
// ID was lost. Without the ID, a later void or credit note could not reverse
// the tax.
//
// Stripe's message only says where to look. The transaction is read, and must
// have this invoice as its reference. Anything else returns "", and the commit
// fails and is tried again.
func existingTransaction(ctx context.Context, client *stripe.Client, createErr error, calcRef, invoiceID string) string {
	var se *stripe.Error
	if !errors.As(createErr, &se) || se.Type != stripe.ErrorTypeInvalidRequest {
		return ""
	}
	m := alreadyCommitted.FindStringSubmatch(se.Msg)
	if m == nil || !strings.Contains(se.Msg, "from tax calculation "+calcRef) {
		return ""
	}
	txn, err := client.V1TaxTransactions.Retrieve(ctx, m[1], nil)
	if err != nil || txn == nil || txn.Reference != invoiceID {
		slog.WarnContext(ctx, "stripe tax: a refused commit named an existing transaction that could not be confirmed as this invoice's",
			"invoice_id", invoiceID, "named_transaction", m[1], "error", err)
		return ""
	}
	slog.InfoContext(ctx, "stripe tax: adopted the tax transaction an earlier commit made",
		"invoice_id", invoiceID, "tax_transaction_id", txn.ID)
	return txn.ID
}

// Reverse undoes a recorded transaction, all or a part. It can be called again
// with the same reference and never reverses twice: Stripe allows each
// reference once in an account.
func (p *StripeTaxProvider) Reverse(ctx context.Context, req ReversalRequest) (*ReversalResult, error) {
	if req.OriginalTransactionID == "" {
		return nil, fmt.Errorf("stripe tax: reverse: original transaction id required")
	}
	ref := req.Reference
	if ref == "" {
		ref = req.CreditNoteID
	}
	if ref == "" {
		return nil, fmt.Errorf("stripe tax: reverse: reference required")
	}
	client, err := p.clientForCtx(ctx)
	if err != nil {
		return nil, fmt.Errorf("stripe tax: reverse: read Stripe credentials: %w", err)
	}
	if client == nil {
		return nil, fmt.Errorf("stripe tax: reverse: no Stripe credentials connected for this mode")
	}
	mode := req.Mode
	if mode == "" {
		mode = ReversalModeFull
	}
	params := &stripe.TaxTransactionCreateReversalParams{
		OriginalTransaction: stripe.String(req.OriginalTransactionID),
		Reference:           stripe.String(ref),
		Mode:                stripe.String(string(mode)),
	}
	switch {
	case len(req.Lines) > 0 && mode != ReversalModePartial:
		return nil, fmt.Errorf("stripe tax: reverse: lines need partial mode")
	case len(req.Lines) > 0:
		// Stripe wants negative amounts.
		for _, l := range req.Lines {
			params.LineItems = append(params.LineItems, &stripe.TaxTransactionCreateReversalLineItemParams{
				OriginalLineItem: stripe.String(l.OriginalLineID),
				Reference:        stripe.String(l.Reference),
				Amount:           stripe.Int64(-l.AmountCents),
				AmountTax:        stripe.Int64(-l.TaxCents),
			})
		}
	case mode == ReversalModePartial:
		if req.GrossAmountCents <= 0 {
			return nil, fmt.Errorf("stripe tax: reverse: partial mode requires positive gross amount")
		}
		// Stripe wants a negative amount.
		params.FlatAmount = stripe.Int64(-req.GrossAmountCents)
	}
	// Make the idempotency key from the reference, so a repeat within 24 hours
	// gets the first answer. After that Stripe refuses it, and
	// existingReversal finds the transaction.
	params.IdempotencyKey = stripe.String("hardcount_tax_rev_" + ref)
	txn, err := client.V1TaxTransactions.CreateReversal(ctx, params)
	if err != nil {
		if id := existingReversal(ctx, client, err, req.OriginalTransactionID, ref); id != "" {
			return &ReversalResult{TransactionID: id}, nil
		}
		return nil, fmt.Errorf("stripe tax: reverse transaction %s for credit note %s: %w",
			req.OriginalTransactionID, req.CreditNoteID, err)
	}
	return &ReversalResult{TransactionID: txn.ID}, nil
}

// referenceTaken finds the transaction's ID in Stripe's refusal to use a
// reference twice.
var referenceTaken = regexp.MustCompile(`already created a tax transaction (tax_[A-Za-z0-9]+) with the reference`)

// existingReversal returns the ID of the transaction that Stripe named when it
// refused a reversal, or "". It is an earlier reversal whose answer was lost,
// or one someone made in Stripe with the same reference. Stripe never makes a
// second, so without the ID the reversal would be tried for ever.
//
// The transaction is read, and must be a reversal of originalTxnID with the
// reference ref. Anything else returns "", and the reversal fails.
func existingReversal(ctx context.Context, client *stripe.Client, createErr error, originalTxnID, ref string) string {
	var se *stripe.Error
	if !errors.As(createErr, &se) || se.Type != stripe.ErrorTypeInvalidRequest {
		return ""
	}
	m := referenceTaken.FindStringSubmatch(se.Msg)
	if m == nil {
		return ""
	}
	txn, err := client.V1TaxTransactions.Retrieve(ctx, m[1], nil)
	if err != nil || txn == nil || txn.Type != stripe.TaxTransactionTypeReversal || txn.Reference != ref ||
		txn.Reversal == nil || txn.Reversal.OriginalTransaction != originalTxnID {
		slog.WarnContext(ctx, "stripe tax: a refused reversal named an existing transaction that could not be confirmed as this reversal",
			"reference", ref, "original_transaction", originalTxnID, "named_transaction", m[1], "error", err)
		return ""
	}
	slog.InfoContext(ctx, "stripe tax: adopted the reversal that already holds this reference",
		"reference", ref, "tax_transaction_id", txn.ID)
	return txn.ID
}

func (p *StripeTaxProvider) buildParams(req Request) *stripe.TaxCalculationCreateParams {
	taxBehavior := "exclusive"
	if req.TaxInclusive {
		taxBehavior = "inclusive"
	}

	lineItems := make([]*stripe.TaxCalculationCreateLineItemParams, len(req.LineItems))
	for i, li := range req.LineItems {
		ref := li.Ref
		if ref == "" {
			ref = fmt.Sprintf("line_%d", i)
		}
		code := li.TaxCode
		if code == "" {
			code = req.DefaultTaxCode
		}
		params := &stripe.TaxCalculationCreateLineItemParams{
			Amount:      stripe.Int64(li.AmountCents),
			Quantity:    stripe.Int64(max(li.Quantity, 1)),
			Reference:   stripe.String(ref),
			TaxBehavior: stripe.String(taxBehavior),
		}
		if code != "" {
			params.TaxCode = stripe.String(code)
		}
		lineItems[i] = params
	}

	params := &stripe.TaxCalculationCreateParams{
		Currency: stripe.String(strings.ToLower(req.Currency)),
		CustomerDetails: &stripe.TaxCalculationCreateCustomerDetailsParams{
			AddressSource: stripe.String("billing"),
			Address: &stripe.AddressParams{
				Country:    stripe.String(req.CustomerAddress.Country),
				PostalCode: stripe.String(req.CustomerAddress.PostalCode),
			},
		},
		LineItems: lineItems,
	}
	if req.CustomerAddress.Line1 != "" {
		params.CustomerDetails.Address.Line1 = stripe.String(req.CustomerAddress.Line1)
	}
	if req.CustomerAddress.Line2 != "" {
		params.CustomerDetails.Address.Line2 = stripe.String(req.CustomerAddress.Line2)
	}
	if req.CustomerAddress.City != "" {
		params.CustomerDetails.Address.City = stripe.String(req.CustomerAddress.City)
	}
	if req.CustomerAddress.State != "" {
		params.CustomerDetails.Address.State = stripe.String(req.CustomerAddress.State)
	}

	// With the tax ID, Stripe can apply reverse charge by itself.
	if req.CustomerTaxID != "" && req.CustomerTaxIDType != "" {
		params.CustomerDetails.TaxIDs = []*stripe.TaxCalculationCreateCustomerDetailsTaxIDParams{{
			Type:  stripe.String(req.CustomerTaxIDType),
			Value: stripe.String(req.CustomerTaxID),
		}}
	}

	// Ask for the tax of each line. Do not ask for each line's tax_breakdown:
	// with a single rate Stripe leaves it empty, and mapResult takes the rate
	// from the whole invoice's (docRate).
	params.AddExpand("line_items")
	return params
}

func (p *StripeTaxProvider) mapResult(calc *stripe.TaxCalculation, req Request) (*Result, error) {
	totalTax := calc.TaxAmountExclusive
	if req.TaxInclusive {
		totalTax = calc.TaxAmountInclusive
	}

	subtotal := int64(0)
	for _, li := range req.LineItems {
		subtotal += li.AmountCents
	}
	effectiveRate := float64(0)
	if subtotal > 0 {
		effectiveRate = float64(totalTax) * 100 / float64(subtotal)
	}

	taxName := ""
	taxCountry := ""
	reverseCharge := false
	lastReason := ""
	var breakdowns []Breakdown
	for _, tb := range calc.TaxBreakdown {
		if tb == nil {
			continue
		}
		name := ""
		rate := float64(0)
		juris := ""
		if tb.TaxRateDetails != nil {
			// The invoice's breakdown has no display_name, so use the tax
			// type's name.
			name = taxTypeDisplayName("", string(tb.TaxRateDetails.TaxType))
			if tb.TaxRateDetails.Country != "" {
				juris = tb.TaxRateDetails.Country
				if tb.TaxRateDetails.State != "" {
					juris = tb.TaxRateDetails.Country + "-" + tb.TaxRateDetails.State
				}
				if taxCountry == "" {
					taxCountry = tb.TaxRateDetails.Country
				}
			}
			if pct := tb.TaxRateDetails.PercentageDecimal; pct != "" {
				rate = parseStripeRate(pct)
			}
		}
		if taxName == "" {
			taxName = name
		}
		if tb.TaxabilityReason == "reverse_charge" {
			reverseCharge = true
		}
		lastReason = string(tb.TaxabilityReason)
		breakdowns = append(breakdowns, Breakdown{
			Jurisdiction: juris,
			Name:         name,
			Rate:         rate,
			AmountCents:  tb.Amount,
		})
	}

	// docRate is the invoice's one tax rate, for the lines: Stripe gives the
	// exact rate and place for the whole invoice, and often leaves each line's
	// empty. Without it a line would show a rounded rate and no place.
	//
	// With several rates there is no telling which is a line's. Those lines
	// use their own breakdown, if Stripe sent one.
	docRate, docJuris, docReason := float64(0), "", ""
	if len(breakdowns) == 1 {
		docRate, docJuris, docReason = breakdowns[0].Rate, breakdowns[0].Jurisdiction, lastReason
	}

	// Match Stripe's lines to the request's by Ref, whatever their order.
	lines := make([]ResultLine, len(req.LineItems))
	for i, li := range req.LineItems {
		lines[i] = ResultLine{
			Ref:            li.Ref,
			NetAmountCents: li.AmountCents, // default; overwritten for inclusive below
			TaxRate:        effectiveRate,
			TaxName:        taxName,
		}
	}
	indexByRef := make(map[string]int, len(req.LineItems))
	for i, li := range req.LineItems {
		indexByRef[li.Ref] = i
	}
	// Fail when a line got no result. It would keep zero tax while the total
	// includes its tax, and a credit note on it would reverse too little.
	mapped := make([]bool, len(lines))
	if calc.LineItems != nil {
		for _, sli := range calc.LineItems.Data {
			if sli == nil {
				continue
			}
			idx, ok := indexByRef[sli.Reference]
			if !ok {
				idx = parseLineRef(sli.Reference)
			}
			if idx < 0 || idx >= len(lines) {
				continue // unrecognised reference: its requested line stays unmapped and fails below
			}
			mapped[idx] = true
			lines[idx].TaxAmountCents = sli.AmountTax
			if req.TaxInclusive {
				// Stripe's amount includes the tax, so take it off.
				lines[idx].NetAmountCents = sli.Amount - sli.AmountTax
			}
			if len(sli.TaxBreakdown) > 0 {
				bd := sli.TaxBreakdown[0]
				if bd.TaxRateDetails != nil {
					if n := taxTypeDisplayName(bd.TaxRateDetails.DisplayName, string(bd.TaxRateDetails.TaxType)); n != "" {
						lines[idx].TaxName = n
					}
					if bd.TaxRateDetails.PercentageDecimal != "" {
						lines[idx].TaxRate = parseStripeRate(bd.TaxRateDetails.PercentageDecimal)
					}
				}
				if bd.Jurisdiction != nil && bd.Jurisdiction.Country != "" {
					if bd.Jurisdiction.State != "" {
						lines[idx].Jurisdiction = bd.Jurisdiction.Country + "-" + bd.Jurisdiction.State
					} else {
						lines[idx].Jurisdiction = bd.Jurisdiction.Country
					}
				}
				// Keep the reason. Two lines with zero tax can need different
				// text on the PDF: reverse_charge needs a notice,
				// not_collecting needs none.
				lines[idx].TaxabilityReason = string(bd.TaxabilityReason)
			} else {
				if docRate > 0 && sli.AmountTax != 0 {
					// The line has no breakdown, so give it the invoice's one
					// rate and place.
					lines[idx].TaxRate = docRate
					if docJuris != "" {
						lines[idx].Jurisdiction = docJuris
					}
				}
				// Copy the reason whatever the rate is: the reasons for zero
				// tax come with a rate of 0, and they are the ones that matter
				// here.
				if docReason != "" {
					lines[idx].TaxabilityReason = docReason
				}
			}
			if li := req.LineItems[idx]; li.TaxCode != "" {
				lines[idx].TaxCode = li.TaxCode
			} else if req.DefaultTaxCode != "" {
				lines[idx].TaxCode = req.DefaultTaxCode
			}
		}
	}
	for i, ok := range mapped {
		if !ok {
			return nil, fmt.Errorf("stripe tax: calculation %s returned no line for requested line %q (%d of %d mapped)", calc.ID, lines[i].Ref, countTrue(mapped), len(mapped))
		}
	}

	return &Result{
		Provider:      "stripe_tax",
		CalculationID: calc.ID,
		TotalTaxCents: totalTax,
		EffectiveRate: effectiveRate,
		TaxName:       taxName,
		TaxCountry:    taxCountry,
		ReverseCharge: reverseCharge,
		Lines:         lines,
		Breakdowns:    breakdowns,
	}, nil
}

// parseStripeRate returns Stripe's percentage_decimal, such as "8.875", as a
// number. It returns 0 for text that is not one.
func parseStripeRate(pct string) float64 {
	if pct == "" {
		return 0
	}
	v, err := strconv.ParseFloat(pct, 64)
	if err != nil {
		return 0
	}
	return v
}

// stripeTaxTypeNames are the names of Stripe's tax types to print on an
// invoice, so it does not say "sales_tax". Stripe sends a name only with a
// line's breakdown, which is often empty.
var stripeTaxTypeNames = map[string]string{
	"amusement_tax":       "Amusement Tax",
	"communications_tax":  "Communications Tax",
	"gst":                 "GST",
	"hst":                 "HST",
	"igst":                "IGST",
	"jct":                 "JCT",
	"lease_tax":           "Lease Tax",
	"pst":                 "PST",
	"qst":                 "QST",
	"retail_delivery_fee": "Retail Delivery Fee",
	"rst":                 "RST",
	"sales_tax":           "Sales Tax",
	"service_tax":         "Service Tax",
	"vat":                 "VAT",
}

// taxTypeDisplayName returns the name of a tax to print: Stripe's own, else
// the one in stripeTaxTypeNames, else the tax type with its words in capitals,
// for a type Stripe adds later. It returns "" when both inputs are empty.
func taxTypeDisplayName(displayName, taxType string) string {
	if displayName != "" {
		return displayName
	}
	if n, ok := stripeTaxTypeNames[taxType]; ok {
		return n
	}
	if taxType == "" {
		return ""
	}
	parts := strings.Split(taxType, "_")
	for i, p := range parts {
		if p != "" {
			parts[i] = strings.ToUpper(p[:1]) + p[1:]
		}
	}
	return strings.Join(parts, " ")
}

// parseLineRef returns the index in a reference such as "line_2". It is for an
// answer whose reference is not one that was sent, which Stripe should never
// give.
func parseLineRef(ref string) int {
	if !strings.HasPrefix(ref, "line_") {
		return -1
	}
	n, err := strconv.Atoi(ref[5:])
	if err != nil {
		return -1
	}
	return n
}

func countTrue(bs []bool) int {
	n := 0
	for _, b := range bs {
		if b {
			n++
		}
	}
	return n
}

package tax

import "context"

// NoneProvider is for a tenant who collects no tax. Its tax is always zero, so
// the callers need no special case.
type NoneProvider struct{}

func NewNoneProvider() *NoneProvider { return &NoneProvider{} }

func (*NoneProvider) Name() string { return "none" }

func (*NoneProvider) Calculate(_ context.Context, req Request) (*Result, error) {
	// Keep the customer's status in the result. The invoice must print the
	// exemption or reverse-charge notice even when the seller collects no tax.
	switch req.CustomerStatus {
	case StatusExempt:
		return exemptResult("none", req, false, req.CustomerExemptReason), nil
	case StatusReverseCharge:
		return exemptResult("none", req, true, ""), nil
	}
	lines := make([]ResultLine, len(req.LineItems))
	for i, li := range req.LineItems {
		lines[i] = ResultLine{Ref: li.Ref, NetAmountCents: li.AmountCents}
	}
	return &Result{Provider: "none", Lines: lines}, nil
}

func (*NoneProvider) Commit(_ context.Context, _, _ string) (CommitResult, error) {
	return CommitResult{}, nil
}

// Reverse does nothing: there is no tax to reverse. The empty result says
// there is nothing to save.
func (*NoneProvider) Reverse(_ context.Context, _ ReversalRequest) (*ReversalResult, error) {
	return &ReversalResult{}, nil
}

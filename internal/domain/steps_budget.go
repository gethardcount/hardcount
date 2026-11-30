package domain

import "time"

// StepsBudget bounds the steps a request runs after a commit, on a context
// its client cannot cancel: a refund's Stripe call, or a Checkout expiry.
// 5 minutes is above three Stripe calls at their limit (3 × 92 s), so a call
// that can still succeed is not cut.
//
// The invoice and creditnote packages take their stepsBudget from it. The
// Idempotency-Key guard (internal/api/middleware) sets its orphan age above
// it, so a request still inside its budget is never answered "unresolved".
const StepsBudget = 5 * time.Minute

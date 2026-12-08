package errs

// SafeMessageError is an error that carries its own text for an operator,
// such as a Stripe card decline with its decline code (ADR-026).
// respond.FromError, for an error with no kind, and a billing failure's
// stored text show OperatorSafeMessage in place of Error(). Return from it
// only text already fit for an operator: never a raw provider string, SQL, a
// stack or a panic.
type SafeMessageError interface {
	error
	OperatorSafeMessage() string
}

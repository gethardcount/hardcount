package postgres

import (
	"context"
	"database/sql"
	"fmt"
)

// The advisory locks. Each is held until its transaction ends, so it also
// works behind a pooler.
//
//   - LockKeyBootstrap is a fixed number. Only one bootstrap runs at a time.
//   - All others are a text, hashed with hashtextextended(key, 0):
//     "payment_methods:tenant:customer" (internal/paymentmethods),
//     "customer_rules:tenant:customer" (LockCustomerRulesTx),
//     "tenant:customer" (internal/credit) and "tenant:invoice"
//     (internal/creditnote). Give a new one its own prefix, so that it differs
//     from these. If two hashes are ever the same, one waits for the other and
//     nothing else happens.
//
// goose has a lock of its own for migrations (4097083626, ADR-125).
//
// Never use 76540001 to 76540005, 76540007 or 76540008 again. Older versions,
// which may still run beside this one, take them.
const (
	LockKeyBootstrap int64 = 76540006
)

// LockCustomerRulesTx takes the lock on one customer's rules until tx ends.
// Take it before a write that could break a rule between a customer and their
// subscription: one currency, no new business for an archived customer, and an
// update that is read and written as one step. Read what the rule checks only
// after you have the lock.
//
// These take it: a customer update, a write of the billing profile, and a
// change or end of the customer's plan. Creating a customer does not, because
// nobody else can see the customer yet.
//
// Take it before plans, invoices, credit notes, the tenant's number row, the
// credit ledger's lock and the payment-method lock (ADR-130). Usage and
// foreign-key checks do not wait for it.
func LockCustomerRulesTx(ctx context.Context, tx *sql.Tx, tenantID, customerID string) error {
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		"customer_rules:"+tenantID+":"+customerID); err != nil {
		return fmt.Errorf("acquire customer rules lock: %w", err)
	}
	return nil
}

// Package doctor looks in a Hardcount database for money that does not add up.
// It only reads.
//
// A wrong row causes no error, so tests and walks through the product do not
// find it. ADR-111 records one that was found months later.
//
// A check may ship only if no correct database can fail it
// (docs/dev/records/product-stability-plan.md). After a false alarm, nobody
// would believe the next one. When you fix a new kind of money bug, add its
// check here.
package doctor

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// Check is one rule, as a query that returns the rows that break it. It reads
// all tenants (beginRead).
type Check struct {
	// Name identifies the check. Do not change it later.
	Name string
	// Domain groups the checks in the output, such as invoices or
	// credit-ledger.
	Domain string
	// Why says in one sentence what the rule is and what a broken one means
	// for the money.
	Why string
	// SQL must return the row's ID as its first column, named id. The others
	// help to find the cause.
	SQL string
}

// Violation is one row that breaks a check's rule.
type Violation struct {
	Check  Check
	RowID  string
	Detail string // remaining selected columns, "col=val" joined
}

// Result is what one run of all checks found.
type Result struct {
	Started    time.Time
	Duration   time.Duration
	Checks     int
	Violations []Violation
	// Errors are the reasons why the run cannot say that the database is fine:
	// a check that failed to run, or a read that saw no customers and no
	// invoices.
	Errors []error
}

// Run runs every check on db. Each transaction is read-only, so a mistake in a
// check cannot write. It also adds an error when it cannot see the tenants'
// rows (coverage).
func Run(ctx context.Context, db *sql.DB, checks []Check) Result {
	res := Result{Started: time.Now()}
	if err := coverage(ctx, db); err != nil {
		res.Errors = append(res.Errors, fmt.Errorf("read coverage: %w", err))
	}
	for _, c := range checks {
		res.Checks++
		if err := runOne(ctx, db, c, &res); err != nil {
			res.Errors = append(res.Errors, fmt.Errorf("check %s: %w", c.Name, err))
		}
	}
	res.Duration = time.Since(res.Started)
	return res
}

// beginRead opens a read-only transaction that sees the rows of all tenants.
// Without TxBypass, row-level security would hide them even from the tables'
// owner.
func beginRead(ctx context.Context, db *sql.DB) (*sql.Tx, error) {
	tx, err := postgres.NewDB(db).BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return nil, err
	}
	// Do this after the bypass is set. From here on the transaction refuses
	// every write.
	if _, err := tx.ExecContext(ctx, `SET TRANSACTION READ ONLY`); err != nil {
		postgres.Rollback(tx)
		return nil, err
	}
	return tx, nil
}

// coverage returns an error when there are tenants but the run sees no
// customers and no invoices. It would then find nothing wrong, whatever the
// data. The tenants table has no row-level security, so it can always be
// counted.
func coverage(ctx context.Context, db *sql.DB) error {
	tx, err := beginRead(ctx, db)
	if err != nil {
		return err
	}
	defer postgres.Rollback(tx)

	var tenants int64
	var customers, invoices bool
	if err := tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM tenants),
		EXISTS (SELECT 1 FROM customers), EXISTS (SELECT 1 FROM invoices)`).Scan(&tenants, &customers, &invoices); err != nil {
		return err
	}
	if tenants > 0 && !customers && !invoices {
		return fmt.Errorf("%d tenant(s) exist, but the doctor read no customers and no invoices. "+
			"Either the DATABASE_URL user cannot read the rows, or no account has a customer yet. "+
			"The doctor reports OK only over rows it has read", tenants)
	}
	return nil
}

func runOne(ctx context.Context, db *sql.DB, c Check, res *Result) error {
	tx, err := beginRead(ctx, db)
	if err != nil {
		return err
	}
	defer postgres.Rollback(tx)

	rows, err := tx.QueryContext(ctx, c.SQL)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	cols, err := rows.Columns()
	if err != nil {
		return err
	}
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return err
		}
		v := Violation{Check: c, RowID: str(vals[0])}
		for i := 1; i < len(cols); i++ {
			if v.Detail != "" {
				v.Detail += " "
			}
			v.Detail += cols[i] + "=" + str(vals[i])
		}
		res.Violations = append(res.Violations, v)
	}
	return rows.Err()
}

func str(v any) string {
	switch t := v.(type) {
	case nil:
		return "NULL"
	case []byte:
		return string(t)
	case time.Time:
		return t.UTC().Format(time.RFC3339)
	default:
		return fmt.Sprint(t)
	}
}

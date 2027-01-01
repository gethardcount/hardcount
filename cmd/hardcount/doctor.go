package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/gethardcount/hardcount/internal/config"
	"github.com/gethardcount/hardcount/internal/doctor"
)

// doctorLimit bounds one run of the doctor: its reads of every table.
const doctorLimit = 5 * time.Minute

// runDoctor looks in the database for money that does not add up
// (internal/doctor). It only reads. It exits 1 if it finds something, and 2 if
// a check failed or there was nothing to read.
//
// DATABASE_URL can be any user that can read the tables. The doctor turns
// row-level security off for its own transactions. If there are tenants but it
// sees no customers and no invoices, it exits 2, because it cannot say that
// all is well.
func runDoctor() {
	dsn := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if dsn == "" {
		fmt.Fprintln(os.Stderr, "hardcount doctor: DATABASE_URL is required")
		os.Exit(2)
	}
	if err := config.CheckDatabaseURL("DATABASE_URL", dsn); err != nil {
		fmt.Fprintf(os.Stderr, "hardcount doctor: %v\n", err)
		os.Exit(2)
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		fmt.Fprintf(os.Stderr, "hardcount doctor: open: %v\n", err)
		os.Exit(2)
	}
	defer func() { _ = db.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), doctorLimit) //nolint:forbidigo // ctx-root: a command
	defer cancel()

	res := doctor.Run(ctx, db, doctor.Checks)

	fmt.Printf("hardcount doctor: %d checks in %s\n", res.Checks, res.Duration.Round(time.Millisecond))
	for _, e := range res.Errors {
		fmt.Printf("  CHECK-ERROR %v\n", e)
	}
	if len(res.Violations) == 0 && len(res.Errors) == 0 {
		fmt.Println("  OK — no invariant violations")
		return
	}
	byCheck := map[string]int{}
	for _, v := range res.Violations {
		byCheck[v.Check.Name]++
		fmt.Printf("  VIOLATION [%s/%s] %s  %s\n      why: %s\n",
			v.Check.Domain, v.Check.Name, v.RowID, v.Detail, v.Check.Why)
	}
	fmt.Printf("hardcount doctor: %d violation(s) across %d check(s)\n", len(res.Violations), len(byCheck))
	if len(res.Errors) > 0 {
		os.Exit(2)
	}
	os.Exit(1)
}

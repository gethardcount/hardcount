// hardcount-bench-seed prepares a database for a benchmark of usage ingest and
// prints what the load generator needs (scripts/bench-rig/ingest.js). It
// creates a tenant, customers, a meter and an API key. It sends no load.
//
// Usage:
//
//	DATABASE_URL="postgres://hardcount:hardcount@localhost:5432/hardcount?sslmode=disable" \
//	  go run ./cmd/hardcount-bench-seed
//
// Prints a JSON object to stdout:
//
//	{"api_key":"hc_…","event_name":"bench_tokens",
//	 "customer_count":"200","customer_id_prefix":"hc_cus_bench_",
//	 "external_customer_id_prefix":"bench-customer-",
//	 "external_customer_id":"bench-customer-000","customer_id":"hc_cus_bench_000"}
//
// It creates BENCH_CUSTOMERS customers, 200 by default. With only one, all
// events would belong to that customer. Reading their usage would then read
// the whole table, which no real tenant does, and the result would look worse
// than it is. The customers are numbered, so the load generator can choose one.
//
// Everything is in the mode of BENCH_LIVEMODE, live by default. It can run
// again on the same database: what exists is kept, and the key is new.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"log/slog"
	"os"
	"strconv"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/config"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

const (
	benchTenant                 = "hc_ten_bench"
	benchMeter                  = "hc_mtr_bench"
	benchMeterKey               = "bench_tokens"
	benchCustomerIDPrefix       = "hc_cus_bench_"
	benchCustomerExternalPrefix = "bench-customer-"
	defaultBenchCustomers       = 200
)

func benchLivemode() bool {
	switch os.Getenv("BENCH_LIVEMODE") {
	case "", "true", "1", "live":
		return true
	case "false", "0", "test":
		return false
	}
	log.Fatalf("BENCH_LIVEMODE must be true|false, got %q", os.Getenv("BENCH_LIVEMODE"))
	return true
}

func benchCustomerCount() int {
	if v := os.Getenv("BENCH_CUSTOMERS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
		log.Fatalf("BENCH_CUSTOMERS must be a positive integer, got %q", v)
	}
	return defaultBenchCustomers
}

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})))

	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	pool, err := config.OpenPostgres(cfg.DB)
	if err != nil {
		log.Fatalf("open db: %v", err)
	}
	defer func() { _ = pool.Close() }()

	db := postgres.NewDB(pool)

	// BENCH_LIVEMODE chooses the mode, live by default, as in production. No
	// money moves, because the database is only for this.
	livemode := benchLivemode()
	// This sets the key's mode. The customers and the meter get theirs in
	// bootstrapFixtures.
	ctx := postgres.WithLivemode(context.Background(), livemode) //nolint:forbidigo // ctx-root: a command

	n := benchCustomerCount()
	bootstrapFixtures(ctx, db, n, livemode)

	out := map[string]string{
		"api_key":                     mintBenchAPIKey(ctx, db, livemode),
		"livemode":                    strconv.FormatBool(livemode),
		"event_name":                  benchMeterKey,
		"customer_count":              strconv.Itoa(n),
		"customer_id_prefix":          benchCustomerIDPrefix,
		"external_customer_id_prefix": benchCustomerExternalPrefix,
		// The first customer, for a caller that needs only one.
		// /v1/usage-events/aggregate?customer_id= takes the internal ID.
		"external_customer_id": fmt.Sprintf("%s%03d", benchCustomerExternalPrefix, 0),
		"customer_id":          fmt.Sprintf("%s%03d", benchCustomerIDPrefix, 0),
	}
	if err := json.NewEncoder(os.Stdout).Encode(out); err != nil {
		log.Fatalf("write credentials: %v", err)
	}
}

// bootstrapFixtures creates the tenant, the customers and the meter, if they
// do not exist. It uses TxBypass, because it also creates the tenant.
func bootstrapFixtures(ctx context.Context, db *postgres.DB, customers int, livemode bool) {
	tx, err := db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		log.Fatalf("begin bootstrap: %v", err)
	}
	defer postgres.Rollback(tx)

	// Set app.livemode here. A trigger on customers and meters gives each new
	// row this mode, whatever the INSERT says, and refuses it without one
	// (migration 00213). BeginTx sets it only for a TxTenant, so the mode in
	// ctx has no effect.
	//
	// On a second run the statements below only update, and then the trigger
	// does not run. So a wrong mode here shows only on a new database.
	mode := "off"
	if livemode {
		mode = "on"
	}
	if _, err = tx.ExecContext(ctx, `SELECT set_config('app.livemode', $1, true)`, mode); err != nil {
		log.Fatalf("set livemode on bootstrap tx: %v", err)
	}

	if _, err = tx.ExecContext(ctx, `
		INSERT INTO tenants (id, name, status) VALUES ($1, 'hardcount-bench', 'active')
		ON CONFLICT (id) DO NOTHING
	`, benchTenant); err != nil {
		log.Fatalf("upsert tenant: %v", err)
	}

	// One statement for all customers, not a loop of round trips.
	if _, err = tx.ExecContext(ctx, `
		INSERT INTO customers (id, tenant_id, external_id, display_name, email, livemode)
		SELECT $1 || lpad(g::text, 3, '0'),
		       $2,
		       $3 || lpad(g::text, 3, '0'),
		       'Bench Customer ' || g,
		       'bench-' || g || '@hardcount.local',
		       $5
		FROM generate_series(0, $4 - 1) g
		ON CONFLICT (id) DO UPDATE SET livemode = $5
	`, benchCustomerIDPrefix, benchTenant, benchCustomerExternalPrefix, customers, livemode); err != nil {
		log.Fatalf("upsert customers: %v", err)
	}

	if _, err = tx.ExecContext(ctx, `
		INSERT INTO meters (id, tenant_id, name, event_name, unit, livemode)
		VALUES ($1, $2, 'Bench Tokens', $3, 'tokens', $4)
		ON CONFLICT (id) DO UPDATE SET livemode = $4
	`, benchMeter, benchTenant, benchMeterKey, livemode); err != nil {
		log.Fatalf("upsert meter: %v", err)
	}

	if err := tx.Commit(); err != nil {
		log.Fatalf("commit bootstrap: %v", err)
	}
}

// mintBenchAPIKey creates a secret key for the tenant in the given mode, and
// returns it. It uses auth's own code, so the stored hash always fits.
func mintBenchAPIKey(ctx context.Context, db *postgres.DB, livemode bool) string {
	svc := auth.NewService(db, audit.NewLogger(db))
	// Use the mode of the customers, or the key would not see them.
	res, err := svc.CreateKey(postgres.WithLivemode(ctx, livemode), benchTenant, auth.CreateKeyInput{
		Name: "hardcount-bench", KeyType: auth.KeyTypeSecret,
	})
	if err != nil {
		log.Fatalf("mint bench api key: %v", err)
	}
	return res.RawKey
}

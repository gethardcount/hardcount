package customer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/crypto"
	"github.com/gethardcount/hardcount/internal/platform/listorder"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

type PostgresStore struct {
	db  *postgres.DB
	enc *crypto.Encryptor
}

func NewPostgresStore(db *postgres.DB) *PostgresStore {
	return &PostgresStore{db: db}
}

// SetEncryptor sets the key that encrypts personal data: a customer's email,
// other emails and name, and a billing profile's legal name, email, phone and
// tax ID. Without one they are stored as plain text.
func (s *PostgresStore) SetEncryptor(enc *crypto.Encryptor) {
	s.enc = enc
}

// encryptCustomer encrypts a customer's personal data, before a write.
func (s *PostgresStore) encryptCustomer(c domain.Customer) (domain.Customer, error) {
	if s.enc == nil {
		return c, nil
	}
	var err error
	if c.Email, err = s.enc.Encrypt(c.Email); err != nil {
		return c, fmt.Errorf("encrypt customer email: %w", err)
	}
	if c.DisplayName, err = s.enc.Encrypt(c.DisplayName); err != nil {
		return c, fmt.Errorf("encrypt customer display_name: %w", err)
	}
	return c, nil
}

// decryptCustomer decrypts it, after a read.
func (s *PostgresStore) decryptCustomer(c domain.Customer) (domain.Customer, error) {
	if s.enc == nil {
		return c, nil
	}
	var err error
	if c.Email, err = s.enc.Decrypt(c.Email); err != nil {
		return c, fmt.Errorf("decrypt customer email: %w", err)
	}
	if c.DisplayName, err = s.enc.Decrypt(c.DisplayName); err != nil {
		return c, fmt.Errorf("decrypt customer display_name: %w", err)
	}
	return c, nil
}

// additionalEmailsStored returns the other email addresses as the column
// stores them: a JSON array, encrypted like the email, or "" for none. The
// database cannot check encrypted text, so the service must check the list.
func (s *PostgresStore) additionalEmailsStored(list []string) (string, error) {
	if len(list) == 0 {
		return "", nil
	}
	raw, err := json.Marshal(list)
	if err != nil {
		return "", fmt.Errorf("marshal additional_emails: %w", err)
	}
	if s.enc == nil {
		return string(raw), nil
	}
	ct, err := s.enc.Encrypt(string(raw))
	if err != nil {
		return "", fmt.Errorf("encrypt additional_emails: %w", err)
	}
	return ct, nil
}

// additionalEmailsLoaded reads what additionalEmailsStored wrote. Plain text
// from before encryption works too.
func (s *PostgresStore) additionalEmailsLoaded(stored string) ([]string, error) {
	if stored == "" {
		return nil, nil
	}
	if s.enc != nil {
		pt, err := s.enc.Decrypt(stored)
		if err != nil {
			return nil, fmt.Errorf("decrypt additional_emails: %w", err)
		}
		stored = pt
	}
	var out []string
	if err := json.Unmarshal([]byte(stored), &out); err != nil {
		return nil, fmt.Errorf("decode additional_emails: %w", err)
	}
	return out, nil
}

// encryptBillingProfile encrypts a billing profile's personal data, before a
// write.
func (s *PostgresStore) encryptBillingProfile(bp domain.CustomerBillingProfile) (domain.CustomerBillingProfile, error) {
	if s.enc == nil {
		return bp, nil
	}
	var err error
	if bp.LegalName, err = s.enc.Encrypt(bp.LegalName); err != nil {
		return bp, fmt.Errorf("encrypt billing legal_name: %w", err)
	}
	if bp.Phone, err = s.enc.Encrypt(bp.Phone); err != nil {
		return bp, fmt.Errorf("encrypt billing phone: %w", err)
	}
	if bp.TaxID, err = s.enc.Encrypt(bp.TaxID); err != nil {
		return bp, fmt.Errorf("encrypt billing tax_id: %w", err)
	}
	return bp, nil
}

// decryptBillingProfile decrypts it, after a read.
func (s *PostgresStore) decryptBillingProfile(bp domain.CustomerBillingProfile) (domain.CustomerBillingProfile, error) {
	if s.enc == nil {
		return bp, nil
	}
	var err error
	if bp.LegalName, err = s.enc.Decrypt(bp.LegalName); err != nil {
		return bp, fmt.Errorf("decrypt billing legal_name: %w", err)
	}
	if bp.Phone, err = s.enc.Decrypt(bp.Phone); err != nil {
		return bp, fmt.Errorf("decrypt billing phone: %w", err)
	}
	if bp.TaxID, err = s.enc.Decrypt(bp.TaxID); err != nil {
		return bp, fmt.Errorf("decrypt billing tax_id: %w", err)
	}
	return bp, nil
}

func (s *PostgresStore) Create(ctx context.Context, tenantID string, c domain.Customer) (domain.Customer, error) {
	return s.CreateAudited(ctx, tenantID, c, nil)
}

// CreateAudited implements Store. emit runs only after the INSERT has returned
// the row, so no audit row can name a customer that was not created. Its error
// is returned as it is, so a refused plan keeps its own answer.
func (s *PostgresStore) CreateAudited(ctx context.Context, tenantID string, c domain.Customer, emit func(tx *sql.Tx, out domain.Customer) error) (domain.Customer, error) {
	enc, err := s.encryptCustomer(c)
	if err != nil {
		return domain.Customer{}, err
	}

	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.Customer{}, err
	}
	defer postgres.Rollback(tx)

	id := postgres.NewID("hc_cus")
	now := clock.Now(ctx)

	storedCC, err := s.additionalEmailsStored(c.AdditionalEmails)
	if err != nil {
		return domain.Customer{}, err
	}
	err = tx.QueryRowContext(ctx, `
		INSERT INTO customers (id, tenant_id, external_id, display_name, email, additional_emails, status, created_at, updated_at, stop_when_credit_runs_out)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $8, $9)
		RETURNING id, tenant_id, external_id, display_name, email, status, created_at, updated_at
	`, id, tenantID, c.ExternalID, enc.DisplayName, enc.Email,
		storedCC, domain.CustomerStatusActive, now, c.StopWhenCreditRunsOut,
	).Scan(&c.ID, &c.TenantID, &c.ExternalID, &c.DisplayName, &c.Email, &c.Status, &c.CreatedAt, &c.UpdatedAt)

	if err != nil {
		if postgres.IsUniqueViolation(err) {
			return domain.Customer{}, errs.AlreadyExists("external_id", fmt.Sprintf("customer with external_id %q already exists", c.ExternalID))
		}
		return domain.Customer{}, err
	}

	c, err = s.decryptCustomer(c)
	if err != nil {
		return domain.Customer{}, err
	}

	// Pass the row that was saved, not the input.
	if emit != nil {
		if err := emit(tx, c); err != nil {
			return domain.Customer{}, err
		}
	}

	if err := tx.Commit(); err != nil {
		return domain.Customer{}, err
	}
	return c, nil
}

// activePlanIDCol is the customer's plan, NULL without one. A customer has at
// most one active subscription (migration 00283).
const activePlanIDCol = `(SELECT s.plan_id FROM subscriptions s
			WHERE s.customer_id = customers.id AND s.status = 'active')`

// customerFullCols are the columns of a whole customer, which scanCustomerFull
// reads. Every read of one uses them, so all return the same fields.
const customerFullCols = `id, tenant_id, external_id, display_name, COALESCE(email, ''), status,
			COALESCE(stripe_customer_id, ''),
			additional_emails,
			stop_when_credit_runs_out,
			created_at, updated_at, ` + activePlanIDCol

// scanCustomerFull reads one row of customerFullCols and decrypts it.
func (s *PostgresStore) scanCustomerFull(row interface{ Scan(...any) error }) (domain.Customer, error) {
	var c domain.Customer
	var storedCC string
	var planID sql.NullString
	if err := row.Scan(&c.ID, &c.TenantID, &c.ExternalID, &c.DisplayName, &c.Email, &c.Status,
		&c.StripeCustomerID,
		&storedCC,
		&c.StopWhenCreditRunsOut,
		&c.CreatedAt, &c.UpdatedAt, &planID); err != nil {
		return domain.Customer{}, err
	}
	c.PlanID = nullablePlanID(planID)
	var err error
	if c.AdditionalEmails, err = s.additionalEmailsLoaded(storedCC); err != nil {
		return domain.Customer{}, err
	}
	return s.decryptCustomer(c)
}

// customerListCols are the columns of the customer list, which
// scanCustomerListRow reads.
const customerListCols = `id, tenant_id, external_id, display_name, COALESCE(email, ''), status,
			stop_when_credit_runs_out, created_at, updated_at, ` + activePlanIDCol

func (s *PostgresStore) scanCustomerListRow(row interface{ Scan(...any) error }) (domain.Customer, error) {
	var c domain.Customer
	var planID sql.NullString
	if err := row.Scan(&c.ID, &c.TenantID, &c.ExternalID, &c.DisplayName, &c.Email, &c.Status,
		&c.StopWhenCreditRunsOut, &c.CreatedAt, &c.UpdatedAt, &planID); err != nil {
		return domain.Customer{}, err
	}
	c.PlanID = nullablePlanID(planID)
	return s.decryptCustomer(c)
}

func nullablePlanID(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	return &v.String
}

func (s *PostgresStore) Get(ctx context.Context, tenantID, id string) (domain.Customer, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.Customer{}, err
	}
	defer postgres.Rollback(tx)
	return s.GetTx(ctx, tx, id)
}

// GetTx is Get on the caller's transaction, which must be a TxTenant.
func (s *PostgresStore) GetTx(ctx context.Context, tx *sql.Tx, id string) (domain.Customer, error) {
	c, err := s.scanCustomerFull(tx.QueryRowContext(ctx,
		`SELECT `+customerFullCols+` FROM customers WHERE id = $1`, id))
	if err == sql.ErrNoRows {
		return domain.Customer{}, errs.ErrNotFound
	}
	if err != nil {
		return domain.Customer{}, err
	}
	return c, nil
}

// GetMany returns the customers with the given IDs, as Get does, in no
// particular order. An unknown ID is left out and is not an error.
func (s *PostgresStore) GetMany(ctx context.Context, tenantID string, ids []string) ([]domain.Customer, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	rows, err := tx.QueryContext(ctx,
		`SELECT `+customerFullCols+` FROM customers WHERE id = ANY($1::text[])`, ids)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []domain.Customer
	for rows.Next() {
		c, err := s.scanCustomerFull(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// SetStripeCustomerID links a customer to their Stripe customer. The link is
// set once. Setting the same ID again does nothing, and another ID is refused
// with ErrStripeCustomerAlreadySet, for two reasons:
//
//   - Two requests at once can each create a Stripe customer. The second is
//     refused here, and its caller uses the first one's.
//   - A saved card belongs to the Stripe customer it was added to. With
//     another ID, every charge of that card would fail.
func (s *PostgresStore) SetStripeCustomerID(ctx context.Context, tenantID, customerID, stripeCustomerID string) error {
	return s.SetStripeCustomerIDAudited(ctx, tenantID, customerID, stripeCustomerID, nil)
}

// ErrStripeCustomerAlreadySet means that the customer is linked to another
// Stripe customer (SetStripeCustomerID).
var ErrStripeCustomerAlreadySet = errs.InvalidState("this customer is already linked to a different Stripe customer").WithCode("stripe_customer_already_set")

// SetStripeCustomerIDAudited is SetStripeCustomerID that also runs emit, which
// writes the audit row, in the same transaction (ADR-090).
func (s *PostgresStore) SetStripeCustomerIDAudited(ctx context.Context, tenantID, customerID, stripeCustomerID string, emit func(tx *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return err
	}
	defer postgres.Rollback(tx)

	res, err := tx.ExecContext(ctx, `
		UPDATE customers
		SET stripe_customer_id = $1, updated_at = $2
		WHERE id = $3 AND tenant_id = $4
		  AND (stripe_customer_id IS NULL OR stripe_customer_id = '' OR stripe_customer_id = $1)
	`, stripeCustomerID, clock.Now(ctx), customerID, tenantID)
	if err != nil {
		return fmt.Errorf("set stripe_customer_id: %w", err)
	}
	// No row changed, so write no audit row and return an error. The two
	// callers treat ErrNotFound differently. Setting up a card fails, so that
	// nobody gets a Stripe page for a customer who does not exist. The webhook
	// of a finished setup accepts it, because Stripe would otherwise send the
	// event again without end.
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("set stripe_customer_id: rows affected: %w", err)
	}
	if n == 0 {
		// The customer does not exist, or is linked to another Stripe
		// customer.
		var exists bool
		if err := tx.QueryRowContext(ctx,
			`SELECT EXISTS (SELECT 1 FROM customers WHERE id = $1 AND tenant_id = $2)`, customerID, tenantID,
		).Scan(&exists); err != nil {
			return fmt.Errorf("set stripe_customer_id: check customer: %w", err)
		}
		if exists {
			return ErrStripeCustomerAlreadySet
		}
		return errs.ErrNotFound
	}
	if emit != nil {
		if err := emit(tx); err != nil {
			return fmt.Errorf("audit emission: %w", err)
		}
	}
	return tx.Commit()
}

// SetCostDashboardToken implements Store. It takes the token and stores only
// its hash. If callers had to pass the hash, one could pass the token by
// mistake.
func (s *PostgresStore) SetCostDashboardToken(ctx context.Context, tenantID, customerID, token string) error {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return err
	}
	defer postgres.Rollback(tx)

	result, err := tx.ExecContext(ctx, `
		UPDATE customers SET cost_dashboard_token_hash = $1, updated_at = now()
		WHERE id = $2
	`, HashCostDashboardToken(token), customerID)
	if err != nil {
		return fmt.Errorf("set cost_dashboard_token_hash: %w", err)
	}
	n, _ := result.RowsAffected()
	if n == 0 {
		return errs.ErrNotFound
	}
	return tx.Commit()
}

// GetByCostDashboardToken implements Store. It reads across tenants
// (TxBypass), because only the token says whose page it is.
func (s *PostgresStore) GetByCostDashboardToken(ctx context.Context, token string) (domain.Customer, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return domain.Customer{}, err
	}
	defer postgres.Rollback(tx)

	var c domain.Customer
	err = tx.QueryRowContext(ctx, `
		SELECT id, tenant_id, external_id, display_name, COALESCE(email, ''), status,
			livemode,
			created_at, updated_at
		FROM customers WHERE cost_dashboard_token_hash = $1
	`, HashCostDashboardToken(token)).Scan(&c.ID, &c.TenantID, &c.ExternalID, &c.DisplayName, &c.Email, &c.Status,
		&c.Livemode,
		&c.CreatedAt, &c.UpdatedAt)

	if err == sql.ErrNoRows {
		return domain.Customer{}, errs.ErrNotFound
	}
	if err != nil {
		return domain.Customer{}, err
	}
	return s.decryptCustomer(c)
}

func (s *PostgresStore) GetByExternalID(ctx context.Context, tenantID, externalID string) (domain.Customer, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.Customer{}, err
	}
	defer postgres.Rollback(tx)

	c, err := s.scanCustomerFull(tx.QueryRowContext(ctx,
		`SELECT `+customerFullCols+` FROM customers WHERE external_id = $1`, externalID))
	if err == sql.ErrNoRows {
		return domain.Customer{}, errs.ErrNotFound
	}
	return c, err
}

// GetByStripeCustomerID returns the customer who is linked to a Stripe
// customer. The webhook of a saved card uses it when the card was added
// outside Hardcount and names no Hardcount customer. An empty ID finds nobody.
func (s *PostgresStore) GetByStripeCustomerID(ctx context.Context, tenantID, stripeCustomerID string) (domain.Customer, error) {
	if stripeCustomerID == "" {
		return domain.Customer{}, errs.ErrNotFound
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.Customer{}, err
	}
	defer postgres.Rollback(tx)

	var c domain.Customer
	err = tx.QueryRowContext(ctx, `
		SELECT id, tenant_id, external_id, display_name, COALESCE(email, ''), status,
			created_at, updated_at
		FROM customers WHERE stripe_customer_id = $1
	`, stripeCustomerID).Scan(&c.ID, &c.TenantID, &c.ExternalID, &c.DisplayName, &c.Email, &c.Status,
		&c.CreatedAt, &c.UpdatedAt)

	if err == sql.ErrNoRows {
		return domain.Customer{}, errs.ErrNotFound
	}
	if err != nil {
		return domain.Customer{}, err
	}
	return s.decryptCustomer(c)
}

func (s *PostgresStore) List(ctx context.Context, filter ListFilter) ([]domain.Customer, int, error) {
	if strings.TrimSpace(filter.Search) != "" {
		return s.listSearch(ctx, filter)
	}
	// Postgres cannot sort by an encrypted column, so sort those in Go.
	// Without encryption, the SQL below can.
	if k := filter.Sort; (k == "display_name" || k == "name" || k == "email") && s.enc != nil && s.enc.IsEnabled() {
		return s.listSortedByEncryptedColumn(ctx, filter)
	}

	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, filter.TenantID)
	if err != nil {
		return nil, 0, err
	}
	defer postgres.Rollback(tx)

	// 50 rows unless the caller says otherwise, and 100 at most.
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	} else if limit > 100 {
		limit = 100
	}

	where, args := buildCustomerWhere(filter)

	var total int
	countQuery := `SELECT COUNT(*) FROM customers` + where
	if err := tx.QueryRowContext(ctx, countQuery, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	orderBy, err := customerOrderBy(filter.Sort, filter.SortDir)
	if err != nil {
		return nil, 0, err
	}
	query := `SELECT ` + customerListCols + `
		FROM customers` + where +
		` ORDER BY ` + orderBy +
		` LIMIT $` + fmt.Sprintf("%d", len(args)+1) + ` OFFSET $` + fmt.Sprintf("%d", len(args)+2)
	args = append(args, limit, filter.Offset)

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	var customers []domain.Customer
	for rows.Next() {
		c, err := s.scanCustomerListRow(rows)
		if err != nil {
			return nil, 0, err
		}
		customers = append(customers, c)
	}
	return customers, total, rows.Err()
}

// searchScanCap is how many customers a search or a sort by name or email
// reads. Those columns are encrypted, so the rows must be decrypted and
// compared in Go. A tenant with more customers would need an index for this,
// not a higher limit.
const searchScanCap = 5000

// SearchIDsByNameOrEmail returns the IDs of the customers whose name or email
// contains q, in any case, for the invoice search. It looks only at the
// searchScanCap newest customers. An empty q finds none.
func (s *PostgresStore) SearchIDsByNameOrEmail(ctx context.Context, tenantID, q string) ([]string, error) {
	q = strings.ToLower(strings.TrimSpace(q))
	if q == "" {
		return nil, nil
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	rows, err := tx.QueryContext(ctx, `
		SELECT id, display_name, COALESCE(email, '') FROM customers
		ORDER BY created_at DESC, id DESC LIMIT $1`, searchScanCap)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var ids []string
	for rows.Next() {
		var c domain.Customer
		if err := rows.Scan(&c.ID, &c.DisplayName, &c.Email); err != nil {
			return nil, err
		}
		if c, err = s.decryptCustomer(c); err != nil {
			return nil, err
		}
		if strings.Contains(strings.ToLower(c.DisplayName), q) || strings.Contains(strings.ToLower(c.Email), q) {
			ids = append(ids, c.ID)
		}
	}
	return ids, rows.Err()
}

// listSearch is List with a search. It reads up to searchScanCap customers
// that fit the other filters, decrypts them and compares them in Go. The total
// and the page are counted after that, so they are right for the search.
func (s *PostgresStore) listSearch(ctx context.Context, filter ListFilter) ([]domain.Customer, int, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, filter.TenantID)
	if err != nil {
		return nil, 0, err
	}
	defer postgres.Rollback(tx)

	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	} else if limit > 100 {
		limit = 100
	}

	where, args := buildCustomerWhere(filter)
	orderBy, err := customerOrderBy(filter.Sort, filter.SortDir)
	if err != nil {
		return nil, 0, err
	}
	query := `SELECT ` + customerListCols + `
		FROM customers` + where +
		` ORDER BY ` + orderBy +
		` LIMIT $` + fmt.Sprintf("%d", len(args)+1)
	args = append(args, searchScanCap)

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	q := strings.ToLower(strings.TrimSpace(filter.Search))
	var matched []domain.Customer
	for rows.Next() {
		c, err := s.scanCustomerListRow(rows)
		if err != nil {
			return nil, 0, err
		}
		if strings.Contains(strings.ToLower(c.DisplayName), q) ||
			strings.Contains(strings.ToLower(c.Email), q) ||
			strings.Contains(strings.ToLower(c.ExternalID), q) ||
			strings.Contains(strings.ToLower(c.ID), q) {
			matched = append(matched, c)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	// SQL sorted the encrypted text, so sort by name or email again.
	sortCustomersByPlaintext(matched, filter.Sort, filter.SortDir)

	total := len(matched)
	start := filter.Offset
	if start < 0 {
		start = 0
	}
	if start > total {
		start = total
	}
	end := start + limit
	if end > total {
		end = total
	}
	return matched[start:end], total, nil
}

// sortCustomersByPlaintext sorts decrypted customers by name or email, and by
// ID when those are equal, as customerOrderBy does. For any other key it does
// nothing.
func sortCustomersByPlaintext(customers []domain.Customer, key, dir string) {
	if key != "display_name" && key != "name" && key != "email" {
		return
	}
	desc := dir != "asc"
	val := func(c domain.Customer) string {
		if key == "email" {
			return strings.ToLower(c.Email)
		}
		return strings.ToLower(c.DisplayName)
	}
	sort.SliceStable(customers, func(i, j int) bool {
		a, b := val(customers[i]), val(customers[j])
		if a != b {
			if desc {
				return a > b
			}
			return a < b
		}
		if desc {
			return customers[i].ID > customers[j].ID
		}
		return customers[i].ID < customers[j].ID
	})
}

// listSortedByEncryptedColumn is List sorted by name or email. It decrypts the
// searchScanCap newest customers and sorts them in Go. With more customers
// than that, the older ones are missing.
func (s *PostgresStore) listSortedByEncryptedColumn(ctx context.Context, filter ListFilter) ([]domain.Customer, int, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, filter.TenantID)
	if err != nil {
		return nil, 0, err
	}
	defer postgres.Rollback(tx)

	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	} else if limit > 100 {
		limit = 100
	}

	where, args := buildCustomerWhere(filter)
	// The searchScanCap newest customers.
	query := `SELECT ` + customerListCols + `
		FROM customers` + where +
		` ORDER BY created_at DESC, id DESC LIMIT $` + fmt.Sprintf("%d", len(args)+1)
	args = append(args, searchScanCap)

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	var customers []domain.Customer
	for rows.Next() {
		c, err := s.scanCustomerListRow(rows)
		if err != nil {
			return nil, 0, err
		}
		customers = append(customers, c)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	sortCustomersByPlaintext(customers, filter.Sort, filter.SortDir)

	total := len(customers)
	start := filter.Offset
	if start < 0 {
		start = 0
	}
	if start > total {
		start = total
	}
	end := start + limit
	if end > total {
		end = total
	}
	return customers[start:end], total, nil
}

func (s *PostgresStore) WithCustomerRulesLock(ctx context.Context, tenantID, id string, fn func(tx *sql.Tx, locked domain.Customer) error) error {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return err
	}
	defer postgres.Rollback(tx)

	if err := postgres.LockCustomerRulesTx(ctx, tx, tenantID, id); err != nil {
		return err
	}
	locked, err := s.scanCustomerFull(tx.QueryRowContext(ctx,
		`SELECT `+customerFullCols+` FROM customers WHERE id = $1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return errs.ErrNotFound
	}
	if err != nil {
		return err
	}
	if err := fn(tx, locked); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *PostgresStore) UpdateTx(ctx context.Context, tx *sql.Tx, c domain.Customer) (domain.Customer, error) {
	enc, err := s.encryptCustomer(c)
	if err != nil {
		return domain.Customer{}, err
	}
	storedCC, err := s.additionalEmailsStored(c.AdditionalEmails)
	if err != nil {
		return domain.Customer{}, err
	}
	out, err := s.scanCustomerFull(tx.QueryRowContext(ctx, `
		UPDATE customers SET display_name = $1, email = $2,
			additional_emails = $3, status = $4, updated_at = $5, stop_when_credit_runs_out = $7
		WHERE id = $6
		RETURNING `+customerFullCols,
		enc.DisplayName, enc.Email, storedCC, c.Status,
		clock.Now(ctx), c.ID, c.StopWhenCreditRunsOut,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Customer{}, errs.ErrNotFound
	}
	if err != nil {
		return domain.Customer{}, err
	}
	return out, nil
}

// Update is UpdateTx in a transaction of its own, for a test fixture. It
// checks no rule; Service.Update does.
func (s *PostgresStore) Update(ctx context.Context, tenantID string, c domain.Customer) (domain.Customer, error) {
	var out domain.Customer
	err := s.WithCustomerRulesLock(ctx, tenantID, c.ID, func(tx *sql.Tx, _ domain.Customer) error {
		var err error
		out, err = s.UpdateTx(ctx, tx, c)
		return err
	})
	return out, err
}

// UpsertBillingProfile is UpsertBillingProfileTx in a transaction of its own,
// for a test fixture. It checks no currency; Service.UpsertBillingProfile
// does.
func (s *PostgresStore) UpsertBillingProfile(ctx context.Context, tenantID string, bp domain.CustomerBillingProfile) (domain.CustomerBillingProfile, error) {
	var out domain.CustomerBillingProfile
	err := s.WithCustomerRulesLock(ctx, tenantID, bp.CustomerID, func(tx *sql.Tx, _ domain.Customer) error {
		var err error
		out, err = s.UpsertBillingProfileTx(ctx, tx, tenantID, bp)
		return err
	})
	return out, err
}

func (s *PostgresStore) UpsertBillingProfileTx(ctx context.Context, tx *sql.Tx, tenantID string, bp domain.CustomerBillingProfile) (domain.CustomerBillingProfile, error) {
	enc, err := s.encryptBillingProfile(bp)
	if err != nil {
		return domain.CustomerBillingProfile{}, err
	}

	now := clock.Now(ctx)
	status := string(bp.TaxStatus)
	if status == "" {
		status = "standard"
	}
	err = tx.QueryRowContext(ctx, `
		INSERT INTO customer_billing_profiles (customer_id, tenant_id, legal_name, phone,
			address_line1, address_line2, city, state, postal_code, country, currency,
			tax_status, tax_exempt_reason, tax_id, tax_id_type,
			profile_status, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $17)
		ON CONFLICT (tenant_id, customer_id) DO UPDATE SET
			legal_name = EXCLUDED.legal_name, phone = EXCLUDED.phone,
			address_line1 = EXCLUDED.address_line1, address_line2 = EXCLUDED.address_line2,
			city = EXCLUDED.city, state = EXCLUDED.state, postal_code = EXCLUDED.postal_code,
			country = EXCLUDED.country, currency = EXCLUDED.currency,
			tax_status = EXCLUDED.tax_status,
			tax_exempt_reason = EXCLUDED.tax_exempt_reason,
			tax_id = EXCLUDED.tax_id, tax_id_type = EXCLUDED.tax_id_type,
			profile_status = EXCLUDED.profile_status, updated_at = EXCLUDED.updated_at
		RETURNING customer_id, tenant_id, COALESCE(legal_name,''), COALESCE(phone,''),
			COALESCE(address_line1,''), COALESCE(address_line2,''), COALESCE(city,''), COALESCE(state,''),
			COALESCE(postal_code,''), COALESCE(country,''), COALESCE(currency,''),
			tax_status, COALESCE(tax_exempt_reason,''),
			COALESCE(tax_id,''), COALESCE(tax_id_type,''),
			profile_status, created_at, updated_at
	`, bp.CustomerID, tenantID, postgres.NullableString(enc.LegalName),
		postgres.NullableString(enc.Phone), postgres.NullableString(bp.AddressLine1),
		postgres.NullableString(bp.AddressLine2), postgres.NullableString(bp.City),
		postgres.NullableString(bp.State), postgres.NullableString(bp.PostalCode),
		postgres.NullableString(bp.Country), postgres.NullableString(bp.Currency),
		status, bp.TaxExemptReason, enc.TaxID, bp.TaxIDType,
		bp.ProfileStatus, now,
	).Scan(
		&bp.CustomerID, &bp.TenantID, &bp.LegalName, &bp.Phone,
		&bp.AddressLine1, &bp.AddressLine2, &bp.City, &bp.State, &bp.PostalCode,
		&bp.Country, &bp.Currency, &bp.TaxStatus, &bp.TaxExemptReason,
		&bp.TaxID, &bp.TaxIDType,
		&bp.ProfileStatus, &bp.CreatedAt, &bp.UpdatedAt,
	)
	if err != nil {
		return domain.CustomerBillingProfile{}, err
	}

	bp, err = s.decryptBillingProfile(bp)
	if err != nil {
		return domain.CustomerBillingProfile{}, err
	}
	return bp, nil
}

func (s *PostgresStore) GetBillingProfile(ctx context.Context, tenantID, customerID string) (domain.CustomerBillingProfile, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.CustomerBillingProfile{}, err
	}
	defer postgres.Rollback(tx)
	return s.GetBillingProfileTx(ctx, tx, customerID)
}

// GetBillingProfileTx is GetBillingProfile on the caller's transaction.
func (s *PostgresStore) GetBillingProfileTx(ctx context.Context, tx *sql.Tx, customerID string) (domain.CustomerBillingProfile, error) {
	var bp domain.CustomerBillingProfile
	err := tx.QueryRowContext(ctx, `
		SELECT customer_id, tenant_id, COALESCE(legal_name,''), COALESCE(phone,''),
			COALESCE(address_line1,''), COALESCE(address_line2,''), COALESCE(city,''), COALESCE(state,''),
			COALESCE(postal_code,''), COALESCE(country,''), COALESCE(currency,''),
			tax_status, COALESCE(tax_exempt_reason,''),
			COALESCE(tax_id,''), COALESCE(tax_id_type,''),
			profile_status, created_at, updated_at
		FROM customer_billing_profiles WHERE customer_id = $1
	`, customerID).Scan(
		&bp.CustomerID, &bp.TenantID, &bp.LegalName, &bp.Phone,
		&bp.AddressLine1, &bp.AddressLine2, &bp.City, &bp.State, &bp.PostalCode,
		&bp.Country, &bp.Currency, &bp.TaxStatus, &bp.TaxExemptReason,
		&bp.TaxID, &bp.TaxIDType,
		&bp.ProfileStatus, &bp.CreatedAt, &bp.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return domain.CustomerBillingProfile{}, errs.ErrNotFound
	}
	if err != nil {
		return domain.CustomerBillingProfile{}, err
	}
	return s.decryptBillingProfile(bp)
}

// customerSort holds the sort keys of the customer list. The first is the
// default, and any other is refused with a 422.
var customerSort = listorder.New(
	listorder.Key{Name: "created_at", Column: "created_at"},
	listorder.Key{Name: "display_name", Column: "display_name"},
	listorder.Key{Name: "name", Column: "display_name"},
	listorder.Key{Name: "email", Column: "email"},
	listorder.Key{Name: "external_id", Column: "external_id"},
	listorder.Key{Name: "status", Column: "status"},
)

// customerOrderBy returns the ORDER BY of the customer list. Equal rows are
// sorted by ID.
func customerOrderBy(sortBy, dir string) (string, error) {
	return customerSort.OrderBy(sortBy, dir, "id")
}

func buildCustomerWhere(f ListFilter) (string, []any) {
	var clauses []string
	var args []any
	idx := 1

	if f.Status != "" {
		clauses = append(clauses, fmt.Sprintf("status = $%d", idx))
		args = append(args, f.Status)
		idx++
	}
	if f.ExternalID != "" {
		clauses = append(clauses, fmt.Sprintf("external_id = $%d", idx))
		args = append(args, f.ExternalID)
		idx++
	}
	if len(f.IDs) > 0 {
		// The IDs go in as one array, so a long list does not hit the limit on
		// parameters.
		clauses = append(clauses, fmt.Sprintf("id = ANY($%d::text[])", idx))
		args = append(args, f.IDs)
	}
	if f.NoPlan {
		clauses = append(clauses, activePlanIDCol+" IS NULL")
	}
	if f.Failing {
		clauses = append(clauses, `EXISTS (SELECT 1 FROM subscriptions s
			WHERE s.customer_id = customers.id AND `+domain.SubscriptionBillingFailingSQL("s")+`)`)
	}

	if len(clauses) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(clauses, " AND "), args
}

// StreamForExport passes every customer created between from and to to fn, one
// by one, for the CSV export. It is one query in one transaction, so the file
// shows a single moment. Read page by page, a customer created meanwhile would
// shift the rows, and one could be in the file twice.
//
// It has its own list of columns, because the file's columns must not change
// when the list's do.
func (s *PostgresStore) StreamForExport(ctx context.Context, tenantID string, from, to time.Time, fn func(domain.Customer) error) error {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return err
	}
	defer postgres.Rollback(tx)

	// Row-level security limits the rows to the tenant and the mode, as in
	// List.
	where := ""
	var args []any
	if !from.IsZero() {
		args = append(args, from)
		where += fmt.Sprintf(" AND created_at >= $%d", len(args))
	}
	if !to.IsZero() {
		args = append(args, to)
		where += fmt.Sprintf(" AND created_at <= $%d", len(args))
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT id, tenant_id, external_id, display_name, COALESCE(email, ''),
			status, created_at, updated_at
		FROM customers
		WHERE TRUE`+where+`
		ORDER BY created_at DESC, id DESC`, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var c domain.Customer
		if err := rows.Scan(&c.ID, &c.TenantID, &c.ExternalID, &c.DisplayName, &c.Email,
			&c.Status, &c.CreatedAt, &c.UpdatedAt); err != nil {
			return err
		}
		c, err = s.decryptCustomer(c)
		if err != nil {
			return err
		}
		if err := fn(c); err != nil {
			return err
		}
	}
	return rows.Err()
}

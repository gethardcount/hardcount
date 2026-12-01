package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/email"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/crypto"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// An SMTP bounce (bounceReporterAdapter.ReportBounce) has no caller to
// return an error to, and nothing sends it again. The bounced status and its
// customer.email_bounced event commit together, so a failed event insert
// loses both. The ERROR log line is then the only record of the bounce.

var errBounceOutboxDown = errors.New("webhook outbox insert failed: connection reset")

// downOutbox fails every webhook-event insert, as a dropped connection does.
type downOutbox struct{}

func (downOutbox) Enqueue(context.Context, *sql.Tx, string, string, map[string]any) (string, error) {
	return "", errBounceOutboxDown
}

// deleteBeforeBounce is the real customer store, except that the customer
// row is deleted just before the bounce write. That is a customer deleted
// between the blind-index lookup and the write.
type deleteBeforeBounce struct {
	*customer.PostgresStore
	db *postgres.DB
}

func (s *deleteBeforeBounce) MarkEmailBounced(ctx context.Context, tenantID, customerID, reason string) error {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return err
	}
	defer postgres.Rollback(tx)
	if _, err := tx.ExecContext(ctx, `DELETE FROM customers WHERE id = $1`, customerID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return s.PostgresStore.MarkEmailBounced(ctx, tenantID, customerID, reason)
}

func TestReportBounce_EventInsertFails_LogsTheLostBounce(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx, cancel := context.WithTimeout(postgres.WithLivemode(context.Background(), false), 15*time.Second)
	defer cancel()

	blinder, err := crypto.NewBlinder(strings.Repeat("ab", 32))
	if err != nil {
		t.Fatalf("blinder: %v", err)
	}
	const addr = "ap@bounce-log.test"

	newRig := func(t *testing.T, name string, wrap func(*customer.PostgresStore) customer.Store) (string, domain.Customer, *customer.PostgresStore, *bounceReporterAdapter) {
		t.Helper()
		tenantID := testutil.CreateTestTenant(t, db, name)
		tctx := auth.WithTenantID(ctx, tenantID)
		store := customer.NewPostgresStore(db)
		store.SetBlinder(blinder)
		store.SetOutboxEnqueuer(downOutbox{})
		svc := customer.NewService(wrap(store))
		c, err := svc.Create(tctx, tenantID, customer.CreateInput{
			ExternalID: "bounce-log", DisplayName: "Bounce Log Co", Email: addr,
		})
		if err != nil {
			t.Fatalf("create customer: %v", err)
		}
		return tenantID, c, store, &bounceReporterAdapter{store: store, svc: svc}
	}

	t.Run("event insert fails: the lost bounce is logged at ERROR", func(t *testing.T) {
		tenantID, c, store, a := newRig(t, "Bounce Log Insert Fails", func(s *customer.PostgresStore) customer.Store { return s })
		logs := captureSlog(t)

		a.ReportBounce(ctx, tenantID, addr, "550 5.1.1 mailbox does not exist")

		got, err := store.Get(auth.WithTenantID(ctx, tenantID), tenantID, c.ID)
		if err != nil {
			t.Fatalf("get customer: %v", err)
		}
		if got.EmailStatus != domain.EmailStatusUnknown {
			t.Fatalf("email_status %s, want %s: the event insert failed, so the bounce rolled back with it", got.EmailStatus, domain.EmailStatusUnknown)
		}
		out := logs.String()
		for _, want := range []string{
			"level=ERROR",
			"tenant_id=" + tenantID,
			"customer_id=" + c.ID,
			"event_type=" + domain.EventCustomerEmailBounced,
			errBounceOutboxDown.Error(),
		} {
			if !strings.Contains(out, want) {
				t.Errorf("log lacks %q: nothing redelivers an SMTP bounce, so this line is its only record\nlog:\n%s", want, out)
			}
		}
	})

	t.Run("customer deleted before the write: nothing is logged", func(t *testing.T) {
		tenantID, _, _, a := newRig(t, "Bounce Log Customer Gone", func(s *customer.PostgresStore) customer.Store {
			return &deleteBeforeBounce{PostgresStore: s, db: db}
		})
		logs := captureSlog(t)

		a.ReportBounce(ctx, tenantID, addr, "550 5.1.1 mailbox does not exist")

		if out := logs.String(); strings.Contains(out, "level=ERROR") {
			t.Errorf("a customer deleted after the lookup is not a lost bounce, yet ERROR was logged:\n%s", out)
		}
	})
}

// The sender skips an address that bounced, in any letter case, and only in the
// account and mode it bounced in. (An email queued in a transaction has its own
// test: TestE2E_InvoiceSettlement_BouncedAddressGetsNoReceipt.)
func TestSender_SkipsABouncedAddress(t *testing.T) {
	t.Setenv("HARDCOUNT_EMAIL_BIDX_KEY", strings.Repeat("ab", 32))
	// A relay that refuses the connection: an email that is not skipped fails.
	t.Setenv("SMTP_HOST", "127.0.0.1")
	t.Setenv("SMTP_PORT", "1")
	t.Setenv("SMTP_TLS", "none")
	db := testutil.SetupTestDB(t)
	srv := NewServer(db, clock.Real(), nil)
	tenantID := testutil.CreateTestTenant(t, db, "Sender Skips")
	otherTenant := testutil.CreateTestTenant(t, db, "Sender Skips Other")
	blinder, err := crypto.NewBlinder(strings.Repeat("ab", 32))
	if err != nil {
		t.Fatal(err)
	}
	store := customer.NewPostgresStore(db)
	store.SetBlinder(blinder)
	recorder := &bounceReporterAdapter{store: store, svc: customer.NewService(store)}
	mode := func(live bool) context.Context {
		return postgres.WithLivemode(context.Background(), live)
	}
	const addr = "Mixed.Case@sender-skips.test"
	for _, at := range []struct {
		tenant string
		live   bool
	}{{tenantID, false}, {tenantID, true}, {otherTenant, false}} {
		if _, err := store.Create(mode(at.live), at.tenant, domain.Customer{ExternalID: "skips", DisplayName: "Skips", Email: addr}); err != nil {
			t.Fatal(err)
		}
	}
	recorder.ReportBounce(mode(false), tenantID, addr, "mailbox gone")

	for _, tc := range []struct {
		name    string
		ctx     context.Context
		tenant  string
		to      string
		skipped bool
	}{
		{"as it was written", mode(false), tenantID, addr, true},
		{"in lower case", mode(false), tenantID, strings.ToLower(addr), true},
		{"another address", mode(false), tenantID, "other@sender-skips.test", false},
		{"another account", mode(false), otherTenant, addr, false},
		{"the other mode", mode(true), tenantID, addr, false},
	} {
		err := srv.EmailSender.SendMemberInvite(tc.ctx, tc.tenant, tc.to, "owner@sender-skips.test", "Sender Skips", "https://example.test/invite", false)
		if err == nil || errors.Is(err, email.ErrRecipientSuppressed) != tc.skipped {
			t.Errorf("%s: %v, want skipped %v", tc.name, err, tc.skipped)
		}
	}
}

// A bounce is recorded for the account it belongs to, however many customers
// of other accounts share the address.
func TestReportBounce_RecordedBesideManySharedAddresses(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	blinder, err := crypto.NewBlinder(strings.Repeat("ab", 32))
	if err != nil {
		t.Fatal(err)
	}
	store := customer.NewPostgresStore(db)
	store.SetBlinder(blinder)
	recorder := &bounceReporterAdapter{store: store, svc: customer.NewService(store)}
	create := func(tenantID, externalID string) domain.Customer {
		t.Helper()
		c, err := store.Create(ctx, tenantID, domain.Customer{ExternalID: externalID, DisplayName: "Shared", Email: "ap@shared.test"})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	status := func(c domain.Customer) domain.CustomerEmailStatus {
		t.Helper()
		got, err := store.Get(ctx, c.TenantID, c.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got.EmailStatus
	}
	others := testutil.CreateTestTenant(t, db, "Shared Others")
	var foreign domain.Customer
	for i := range 11 {
		foreign = create(others, fmt.Sprintf("shared-%d", i))
	}
	mine := testutil.CreateTestTenant(t, db, "Shared Mine")
	first, second := create(mine, "first"), create(mine, "second")

	recorder.ReportBounce(ctx, mine, "ap@shared.test", "mailbox gone")
	if a, b, c := status(first), status(second), status(foreign); a != domain.EmailStatusBounced || b != domain.EmailStatusBounced || c != domain.EmailStatusUnknown {
		t.Errorf("after a bounce: the account's two customers %s and %s, another account's %s; want bounced, bounced, unknown", a, b, c)
	}
	if err := recorder.SuppressComplained(ctx, mine, "ap@shared.test", "spam"); err != nil {
		t.Fatal(err)
	}
	if a, c := status(first), status(foreign); a != domain.EmailStatusComplained || c != domain.EmailStatusUnknown {
		t.Errorf("after a complaint: %s, another account's %s; want complained, unknown", a, c)
	}
}

package email

import (
	"context"
	"errors"
	"github.com/gethardcount/hardcount/internal/platform/leader"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
)

// recordingDeliverer counts sends per type; every send succeeds.
type recordingDeliverer struct{ sent []string }

func (r *recordingDeliverer) SendInvoice(_ context.Context, _, _ string, _ []string, _, _ string, _ int64, _ string, _ []byte, _ string, _, _ bool) error {
	r.sent = append(r.sent, TypeInvoice)
	return nil
}
func (r *recordingDeliverer) SendTopupOffer(_ context.Context, _, _ string, _ []string, _ string, _ domain.TopupPay, _ domain.TopupCredit, _, _ string) error {
	r.sent = append(r.sent, TypeTopupOffer)
	return nil
}
func (r *recordingDeliverer) SendPaymentReceipt(_ context.Context, _, _ string, _ []string, _, _ string, _ int64, _, _ string, _ *domain.TopupCredit) error {
	r.sent = append(r.sent, TypePaymentReceipt)
	return nil
}
func (r *recordingDeliverer) SendPaymentFailed(_ context.Context, _, _ string, _ []string, _, _, _, _ string, _ domain.DeclineAsk) error {
	r.sent = append(r.sent, TypePaymentFailed)
	return nil
}
func (r *recordingDeliverer) SendPaymentSetupLink(_ context.Context, _, _, _, _, _ string) error {
	r.sent = append(r.sent, TypePaymentSetupLink)
	return nil
}
func (r *recordingDeliverer) SendPasswordReset(_ context.Context, _, _, _, _ string) error {
	r.sent = append(r.sent, TypePasswordReset)
	return nil
}
func (r *recordingDeliverer) SendMemberInvite(_ context.Context, _, _, _, _, _ string, _ bool) error {
	r.sent = append(r.sent, TypeMemberInvite)
	return nil
}
func (r *recordingDeliverer) SendCreditNote(_ context.Context, _, _ string, _ []string, _, _, _ string, _, _ int64, _ bool, _ string, _ []byte) error {
	r.sent = append(r.sent, TypeCreditNote)
	return nil
}

// recordingChecker records consults and returns a scripted answer.
type recordingChecker struct {
	consulted []string
	// state is the terminal state to report: "" = live, else
	// paid/voided/uncollectible/gone.
	state string
	err   error
}

func (c *recordingChecker) InvoiceTerminalState(_ context.Context, _, invoiceNumber string) (string, error) {
	c.consulted = append(c.consulted, invoiceNumber)
	return c.state, c.err
}

func (c *recordingChecker) InvoiceTerminalStateByID(_ context.Context, _, invoiceID string) (string, error) {
	c.consulted = append(c.consulted, invoiceID)
	return c.state, c.err
}

func rowOf(emailType string) OutboxRow {
	return OutboxRow{
		ID: "emob_1", TenantID: "t1", EmailType: emailType,
		Payload: map[string]any{"to": "c@x.test", "customer_name": "C", "invoice_number": "NIM-9"},
	}
}

// TestDispatcherStalenessGate locks the 2026-07-19 FLOW E finding: an
// action-required email whose invoice settled while queued (SMTP outage)
// must be SKIPPED, not delivered — "update your payment method" after the
// customer paid erodes trust. A receipt and a credit note always deliver, and a
// checker failure fails OPEN (a DB blip must never eat customer mail).
func TestDispatcherStalenessGate(t *testing.T) {
	ctx := context.Background()

	t.Run("obsolete action-required row returns ErrEmailObsolete, nothing sent", func(t *testing.T) {
		for _, st := range []string{"paid", "voided", "uncollectible", "gone"} {
			sender := &recordingDeliverer{}
			d := NewDispatcher(nil, sender, DispatcherConfig{}, leader.AlwaysLead{})
			d.SetSettledChecker(&recordingChecker{state: st})
			err := d.handle(ctx, rowOf(TypePaymentFailed))
			if !errors.Is(err, ErrEmailObsolete) {
				t.Errorf("%s invoice: want ErrEmailObsolete, got %v", st, err)
			}
			if len(sender.sent) != 0 {
				t.Errorf("%s invoice: obsolete row was SENT — the exact bug this gate closes", st)
			}
		}
	})

	t.Run("a top-up's offer is dropped once the top-up is paid or withdrawn", func(t *testing.T) {
		// The offer names no number: the gate reads the top-up by its id.
		offer := OutboxRow{ID: "emob_2", TenantID: "t1", EmailType: TypeTopupOffer,
			Payload: map[string]any{"to": "c@x.test", "customer_name": "C", "invoice_id": "hc_inv_topup", "amount_cents": 9000, "credit_cents": 10000}}
		for _, st := range []string{"paid", "voided"} {
			sender := &recordingDeliverer{}
			checker := &recordingChecker{state: st}
			d := NewDispatcher(nil, sender, DispatcherConfig{}, leader.AlwaysLead{})
			d.SetSettledChecker(checker)
			if err := d.handle(ctx, offer); !errors.Is(err, ErrEmailObsolete) {
				t.Errorf("offer on a %s top-up: want ErrEmailObsolete, got %v", st, err)
			}
			if len(sender.sent) != 0 || len(checker.consulted) != 1 || checker.consulted[0] != "hc_inv_topup" {
				t.Errorf("offer on a %s top-up: sent %v, consulted %v; want nothing sent, the top-up read by id", st, sender.sent, checker.consulted)
			}
		}
		sender := &recordingDeliverer{}
		d := NewDispatcher(nil, sender, DispatcherConfig{}, leader.AlwaysLead{})
		d.SetSettledChecker(&recordingChecker{state: ""})
		if err := d.handle(ctx, offer); err != nil || len(sender.sent) != 1 {
			t.Errorf("offer on an unpaid top-up: %v, sent %v; want it sent", err, sender.sent)
		}
	})

	t.Run("live invoice sends normally", func(t *testing.T) {
		sender := &recordingDeliverer{}
		d := NewDispatcher(nil, sender, DispatcherConfig{}, leader.AlwaysLead{})
		d.SetSettledChecker(&recordingChecker{state: ""})
		if err := d.handle(ctx, rowOf(TypePaymentFailed)); err != nil {
			t.Fatalf("send: %v", err)
		}
		if len(sender.sent) != 1 {
			t.Error("live action-required row must send")
		}
	})

	t.Run("checker error fails OPEN — the email still sends", func(t *testing.T) {
		sender := &recordingDeliverer{}
		d := NewDispatcher(nil, sender, DispatcherConfig{}, leader.AlwaysLead{})
		d.SetSettledChecker(&recordingChecker{err: errors.New("db blip")})
		if err := d.handle(ctx, rowOf(TypePaymentFailed)); err != nil {
			t.Fatalf("fail-open send: %v", err)
		}
		if len(sender.sent) != 1 {
			t.Error("checker error must not eat customer mail")
		}
	})

	t.Run("an invoice email is skipped only when the invoice is voided", func(t *testing.T) {
		for _, c := range []struct {
			name    string
			checker recordingChecker
			skipped bool
		}{
			{"voided", recordingChecker{state: "voided"}, true},
			{"paid", recordingChecker{state: "paid"}, false},
			{"uncollectible", recordingChecker{state: "uncollectible"}, false},
			{"open", recordingChecker{}, false},
			{"state read failed", recordingChecker{err: errors.New("db blip")}, false},
		} {
			sender := &recordingDeliverer{}
			d := NewDispatcher(nil, sender, DispatcherConfig{}, leader.AlwaysLead{})
			d.SetSettledChecker(&c.checker)
			err := d.handle(ctx, rowOf(TypeInvoice))
			if got := errors.Is(err, ErrEmailObsolete); got != c.skipped || (err != nil && !got) {
				t.Errorf("%s: handle = %v, want skipped %v", c.name, err, c.skipped)
			}
			if sent := len(sender.sent) == 1; sent == c.skipped {
				t.Errorf("%s: sent %v, want skipped %v", c.name, sender.sent, c.skipped)
			}
		}
	})

	t.Run("informational types never consult the checker", func(t *testing.T) {
		for _, typ := range []string{TypePaymentReceipt, TypeCreditNote} {
			sender := &recordingDeliverer{}
			checker := &recordingChecker{state: "paid"}
			d := NewDispatcher(nil, sender, DispatcherConfig{}, leader.AlwaysLead{})
			d.SetSettledChecker(checker)
			if err := d.handle(ctx, rowOf(typ)); err != nil {
				t.Fatalf("%s: %v", typ, err)
			}
			if len(checker.consulted) != 0 {
				t.Errorf("%s: informational mail must deliver regardless of settlement", typ)
			}
			if len(sender.sent) != 1 {
				t.Errorf("%s: not sent", typ)
			}
		}
	})

	t.Run("nil checker leaves the pre-gate behavior", func(t *testing.T) {
		sender := &recordingDeliverer{}
		d := NewDispatcher(nil, sender, DispatcherConfig{}, leader.AlwaysLead{})
		if err := d.handle(ctx, rowOf(TypePaymentFailed)); err != nil {
			t.Fatalf("nil checker: %v", err)
		}
		if len(sender.sent) != 1 {
			t.Error("nil checker must send as before")
		}
	})
}

// TestSkipReasonOf: the skip mark stores the state an obsolete row's
// invoice reached, and stores nothing for a state the CHECK does not list,
// so the mark itself can never be refused and leave the row re-claimed
// forever.
func TestSkipReasonOf(t *testing.T) {
	for _, r := range SkipReasons() {
		if got := skipReasonOf(&ObsoleteError{InvoiceNumber: "NIM-1", State: r}); got != r {
			t.Errorf("state %q: stored %v", r, got)
		}
	}
	if got := skipReasonOf(&ObsoleteError{State: "archived"}); got != nil {
		t.Errorf("a state outside the CHECK: stored %v, want NULL", got)
	}
	if got := skipReasonOf(ErrEmailObsolete); got != nil {
		t.Errorf("a bare ErrEmailObsolete: stored %v, want NULL", got)
	}
	err := error(&ObsoleteError{InvoiceNumber: "NIM-1", State: SkipReasonVoided})
	if !errors.Is(err, ErrEmailObsolete) {
		t.Error("an ObsoleteError is not ErrEmailObsolete")
	}
	if got, want := err.Error(), "email outbox: obsolete — invoice settled before delivery: invoice NIM-1 reached voided before delivery"; got != want {
		t.Errorf("error text %q, want the text rows were written with before, %q", got, want)
	}
}

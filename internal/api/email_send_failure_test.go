package api

import (
	"fmt"
	"testing"

	"github.com/gethardcount/hardcount/internal/email"
	"github.com/gethardcount/hardcount/internal/platform/activity"
)

// A failed email's stored error names its failure in plain words. A row
// refused as suppressed before migration 00275 keeps that line, though
// nothing refuses an address now; an error with no plain words, or a row
// that did not fail, names none.
func TestEmailSendFailure(t *testing.T) {
	for _, c := range []struct {
		status, lastError, want string
	}{
		{"failed", fmt.Sprintf("send: %v", email.ErrSMTPNotConfigured), activity.SendFailureSMTPNotConfigured},
		{"failed", "check recipient: email: recipient suppressed (bounced or complained)", activity.SendFailureRecipientSuppressed},
		{"failed", fmt.Sprintf("send: %v (the To address)", email.ErrInvalidRecipient), activity.SendFailureInvalidRecipient},
		{"failed", "smtp data: 451 try later", ""},
		{"pending", "email: recipient suppressed (bounced or complained)", ""},
	} {
		if got := emailSendFailure(c.status, c.lastError); got != c.want {
			t.Errorf("%s %q: %q, want %q", c.status, c.lastError, got, c.want)
		}
	}
}

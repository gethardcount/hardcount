package domain

import (
	"fmt"
	"net/mail"
	"strings"

	"github.com/gethardcount/hardcount/internal/errs"
)

// maxAdditionalEmails caps a customer's CC list (ADR-082). The service layer
// enforces it, because the column stores ciphertext and no database CHECK
// can count the entries.
const maxAdditionalEmails = 10

// ValidateEmail checks an email address and returns it as it must be stored
// and sent to. Every address Hardcount accepts goes through it.
//
// It must be one bare address, so that what is used is what was typed. The Go
// parser also takes a name ("Bob <bob@x.com>"), a comment or quotes, and
// returns something else than it was given. Those are refused.
//
// The domain needs a dot. `foo@bar` is valid by the standard, but no mail gets
// there.
func ValidateEmail(field, email string) (string, error) {
	email = strings.TrimSpace(email)
	addr, err := mail.ParseAddress(email)
	if err != nil {
		return "", errs.Invalid(field, "invalid email")
	}
	if addr.Address != email {
		return "", errs.Invalid(field, "invalid email: enter one address, such as name@example.com, with no name, quotes or angle brackets")
	}
	// net/mail always returns local@domain.
	domainPart := addr.Address[strings.LastIndex(addr.Address, "@")+1:]
	if !strings.Contains(domainPart, ".") || strings.HasSuffix(domainPart, ".") {
		return "", errs.Invalid(field, "invalid email: domain must contain a dot")
	}
	return addr.Address, nil
}

// NormalizeAdditionalEmails checks a list of copied-in addresses and returns
// it clean (ADR-082): each checked by ValidateEmail, in lower case, without
// repeats. It refuses the customer's main address and a list that is too long.
// An empty list returns nil. The stored list and one given for a single email
// both go through it.
func NormalizeAdditionalEmails(list []string, primaryEmail string) ([]string, error) {
	if len(list) == 0 {
		return nil, nil
	}
	primary := strings.ToLower(strings.TrimSpace(primaryEmail))
	seen := make(map[string]bool, len(list))
	out := make([]string, 0, len(list))
	for _, raw := range list {
		e := strings.TrimSpace(raw)
		if e == "" {
			continue
		}
		addr, err := ValidateEmail("additional_emails", e)
		if err != nil {
			return nil, err
		}
		norm := strings.ToLower(addr)
		if norm == primary && primary != "" {
			return nil, errs.Invalid("additional_emails", "must not repeat the primary email — it always receives billing emails")
		}
		if seen[norm] {
			continue
		}
		seen[norm] = true
		out = append(out, norm)
	}
	if len(out) > maxAdditionalEmails {
		return nil, errs.Invalid("additional_emails", fmt.Sprintf("at most %d additional emails are allowed", maxAdditionalEmails))
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

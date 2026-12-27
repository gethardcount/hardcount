package main

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/config"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/weblink"
	"github.com/gethardcount/hardcount/internal/session"
	"github.com/gethardcount/hardcount/internal/user"
)

// passwordLinkLimit bounds one run of password-link: a few short queries.
const passwordLinkLimit = 30 * time.Second

// passwordLink prints a link that sets a new password for the person whose
// email is the one argument, and returns the exit code. It is the way back in
// when no reset email can be sent. Whoever holds DATABASE_URL can change the
// password with SQL anyway, so it asks for nothing more.
//
// The link goes to out only. Anyone who has it can set the password, so it
// is never logged and never part of an error.
func passwordLink(args []string, out, errOut io.Writer) int {
	if len(args) != 1 || strings.TrimSpace(args[0]) == "" || strings.HasPrefix(args[0], "-") {
		_, _ = fmt.Fprintln(errOut, "usage: hardcount password-link EMAIL")
		return 1
	}
	link, address, err := makePasswordLink(strings.TrimSpace(args[0]))
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "No link made: %v\n", err)
		return 1
	}
	if _, err := fmt.Fprintf(out, "Password link for %s (workspace %s):\n\n%s\n\n"+
		"It works once, until %s UTC. Whoever opens it can set the password, so send it only to them.\n",
		link.Email, link.Workspace, address, link.ExpiresAt.UTC().Format("15:04")); err != nil {
		_, _ = fmt.Fprintf(errOut, "The link could not be printed; run the command again: %v\n", err)
		return 1
	}
	return 0
}

// makePasswordLink returns the link's token and details, and its address. It
// checks the settings first, so a missing one leaves no unused token.
func makePasswordLink(email string) (user.PasswordLink, string, error) {
	base, err := config.LoadDashboardBaseURL()
	if err != nil {
		return user.PasswordLink{}, "", err
	}
	pool, err := openOwnerPool()
	if err != nil {
		return user.PasswordLink{}, "", err
	}
	defer func() { _ = pool.Close() }() // the process exits next

	ctx, cancel := context.WithTimeout(context.Background(), passwordLinkLimit) //nolint:forbidigo // ctx-root: a command
	defer cancel()
	db := postgres.NewDB(pool)
	users := user.NewService(user.NewPostgresStore(db), clock.Real(), session.NewService(session.NewPostgresStore(db)), audit.NewLogger(db))
	link, err := users.IssuePasswordLink(ctx, email)
	if err != nil {
		return user.PasswordLink{}, "", err
	}
	address, err := weblink.Build(base, url.Values{"token": {link.Token}}, "reset-password")
	return link, address, err
}

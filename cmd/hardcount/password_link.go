package main

import (
	"context"
	"flag"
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

const passwordLinkUsage = "usage: hardcount password-link EMAIL\n" +
	"       hardcount password-link --add [--workspace ID] EMAIL"

// passwordLink prints a link that sets a new password for the person whose
// email is the argument, and returns the exit code. It is the way back in
// when no reset email can be sent. With --add it first makes the person a
// member of the workspace, which is the only way to add one. Whoever holds
// DATABASE_URL can do both with SQL anyway, so it asks for nothing more.
//
// The link goes to out only. Anyone who has it can set the password, so it
// is never logged and never part of an error.
func passwordLink(args []string, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("hardcount password-link", flag.ContinueOnError)
	fs.SetOutput(io.Discard) // the usage below says it
	add := fs.Bool("add", false, "")
	workspace := fs.String("workspace", "", "")
	if err := fs.Parse(args); err != nil || fs.NArg() != 1 || strings.TrimSpace(fs.Arg(0)) == "" || (*workspace != "" && !*add) {
		_, _ = fmt.Fprintln(errOut, passwordLinkUsage)
		return 1
	}
	var joined bool
	link, address, err := makePasswordLink(func(ctx context.Context, users *user.Service) (link user.PasswordLink, err error) {
		email := strings.TrimSpace(fs.Arg(0))
		if !*add {
			return users.IssuePasswordLink(ctx, email)
		}
		link, joined, err = users.AddMember(ctx, email, *workspace)
		return link, err
	})
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "No link made: %v\n", err)
		return 1
	}
	var added string
	switch {
	case joined:
		added = fmt.Sprintf("Added %s to the workspace %s.\n\n", link.Email, link.Workspace)
	case *add:
		added = fmt.Sprintf("%s is already a member of the workspace. Their password is unchanged.\n\n", link.Email)
	}
	if _, err := fmt.Fprintf(out, "%sPassword link for %s (workspace %s):\n\n%s\n\n"+
		"It works once, until %s UTC. Whoever opens it can set the password, so send it only to them.\n",
		added, link.Email, link.Workspace, address, link.ExpiresAt.UTC().Format("15:04")); err != nil {
		_, _ = fmt.Fprintf(errOut, "The link could not be printed; run the command again: %v\n", err)
		return 1
	}
	return 0
}

// makePasswordLink runs issue on the user service and returns the link it
// made, and the link's address. It checks the settings first, so a missing
// one leaves no unused token.
func makePasswordLink(issue func(context.Context, *user.Service) (user.PasswordLink, error)) (user.PasswordLink, string, error) {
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
	link, err := issue(ctx, users)
	if err != nil {
		return user.PasswordLink{}, "", err
	}
	address, err := weblink.Build(base, url.Values{"token": {link.Token}}, "reset-password")
	return link, address, err
}

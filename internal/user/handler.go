package user

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/request"
	"github.com/gethardcount/hardcount/internal/platform/weblink"
	"github.com/gethardcount/hardcount/internal/session"
)

// Handler serves signing in to the dashboard (ADR-011), under /v1/auth:
//
//	POST /login                     sign in with email and password
//	POST /logout                    end the session
//	POST /mode                      switch between test and live mode
//	POST /password-reset/request    send a reset link
//	GET  /password-reset/check      ask whether a reset link still works
//	POST /password-reset/confirm    set a new password
type Handler struct {
	users            *Service
	cookie           session.CookieConfig
	email            EmailSender // required
	dashboardBaseURL string      // canonical dashboard origin for reset links; never from request headers. empty => reset emails disabled
	smtpConfigured   bool        // SMTP wired at boot (email.Sender.IsConfigured); drives the email_delivery hint
	auditLogger      AuditLogger
	throttle         *LoginThrottle // nil only in unit tests that build a bare handler
}

// SetLoginThrottle sets the limit on sign-in attempts. Without one, every
// password is checked. The server always sets it, which an e2e test in
// internal/api checks.
func (h *Handler) SetLoginThrottle(t *LoginThrottle) { h.throttle = t }

// AuditLogger writes the audit row of a password-reset request. Without one,
// as in some unit tests, no row is written.
type AuditLogger interface {
	Log(ctx context.Context, tenantID, action, resourceType, resourceID, resourceLabel string, metadata map[string]any) error
}

// SetAuditLogger sets the audit logger, which writes one row here: that
// somebody asked for a password reset. Service writes the rows of signing in, signing out, switching the mode and finishing
// a reset, each with its change. A failed sign-in writes none: it belongs to
// no workspace, and a row would say that the address has an account. It is
// only logged.
func (h *Handler) SetAuditLogger(a AuditLogger) { h.auditLogger = a }

// auditResetRequest writes the audit row of a password-reset request for an
// account. It names no actor, because anyone can ask for a reset. The request
// has no session and so no mode; like every row about an account, this one is
// in test mode. An error is only logged.
func (h *Handler) auditResetRequest(ctx context.Context, tenantID, userID string) {
	if h.auditLogger == nil || tenantID == "" {
		return
	}
	ctx = postgres.WithLivemode(ctx, false)
	if err := h.auditLogger.Log(ctx, tenantID, "password_reset_requested", "user", userID, "", nil); err != nil {
		slog.ErrorContext(ctx, "audit: password reset request row not written", "tenant_id", tenantID, "error", err)
	}
}

// EmailSender sends the password-reset email. *email.OutboxSender implements
// it. An error is only logged, because the answer must not say whether the
// address has an account.
type EmailSender interface {
	SendPasswordReset(ctx context.Context, tenantID, to, displayName, resetURL string) error
}

// NewHandler returns the handler. emailSender is required. dashboardBaseURL is
// the dashboard's address, which reset links are built from. It is never taken
// from the request, because an attacker can choose the Host header
// (buildResetLink). When it is empty, no reset email is sent.
func NewHandler(users *Service, cookie session.CookieConfig, emailSender EmailSender, dashboardBaseURL string, smtpConfigured bool) *Handler {
	return &Handler{
		users:            users,
		cookie:           cookie,
		email:            emailSender,
		dashboardBaseURL: strings.TrimSpace(dashboardBaseURL),
		smtpConfigured:   smtpConfigured,
	}
}

// Routes returns the routes for /v1/auth. They are outside the session
// middleware: some are called before there is a session, and the others read
// the cookie themselves.
func (h *Handler) Routes() chi.Router {
	r := chi.NewRouter()
	r.Post("/login", h.login)
	r.Post("/logout", h.logout)
	r.Post("/mode", h.setMode)
	r.Post("/password-reset/request", h.requestPasswordReset)
	r.Post("/password-reset/confirm", h.confirmPasswordReset)
	// This only asks, and does not use up the token.
	r.Get("/password-reset/check", h.checkPasswordResetToken)
	return r
}

type LoginReq struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

// LoginResponse is the answer to a sign-in.
type LoginResponse struct {
	UserID    string `json:"user_id"`
	TenantID  string `json:"tenant_id"`
	Email     string `json:"email"`
	Livemode  bool   `json:"livemode"`
	ExpiresAt string `json:"expires_at"`
}

// login checks the email and password and sets the session cookie. A wrong
// password and an unknown email get the same 401 after the same time, so the
// answer does not say whether the address has an account (Service.Login).
func (h *Handler) login(w http.ResponseWriter, r *http.Request) {
	var req LoginReq
	if !respond.DecodeStrict(w, r, &req) {
		return
	}
	if req.Email == "" {
		respond.ValidationField(w, r, "email", "email is required")
		return
	}
	if req.Password == "" {
		respond.ValidationField(w, r, "password", "password is required")
		return
	}

	// The address that TrustedClientIP found. Everything here uses it, and
	// nothing reads a header that the client could have written.
	ip := request.Of(r.Context()).ClientIP()

	// Count the attempt before looking at the account or the password. A
	// refused one then costs little, and an unknown email is refused in the
	// same way.
	var verdict ThrottleVerdict
	if h.throttle != nil {
		var err error
		verdict, err = h.throttle.Reserve(r, req.Email)
		if err != nil {
			// Refuse the sign-in. It needs the database anyway.
			slog.ErrorContext(r.Context(), "auth: sign-in throttle failed; sign-in refused", "ip", ip, "error", err)
			recordLogin("error")
			respond.Error(w, r, http.StatusServiceUnavailable, "authentication_unavailable",
				"Sign-in is unavailable right now. Try again in a minute.")
			return
		}
		if !verdict.Allowed {
			slog.WarnContext(r.Context(), "auth: sign-in throttled",
				"account", verdict.Account, "ip", ip, "retry_after_s", retryAfterSeconds(verdict.RetryAfter))
			recordLogin("throttled")
			writeLoginThrottled(w, r, verdict.RetryAfter)
			return
		}
	}

	// The new cookie replaces the old one in this browser, so its session ends
	// with the sign-in.
	var oldSession string
	if c, err := r.Cookie(session.CookieName); err == nil {
		oldSession = c.Value
	}
	res, err := h.users.Login(r.Context(), LoginInput{
		Email:         req.Email,
		Password:      req.Password,
		IP:            ip,
		SessionCookie: oldSession,
	})
	if err != nil {
		if errors.Is(err, ErrBadCredentials) {
			// Log it, because many of these mean that someone guesses
			// passwords. It cannot go to the audit log (SetAuditLogger). The
			// line names the account, or else the limit's key for the email,
			// but never the email itself: nobody could erase it from the log.
			slog.WarnContext(r.Context(), "auth: failed login attempt",
				"account", verdict.Account, "user_id", wrongPasswordUserID(err), "ip", ip, "reason", "bad_credentials")
			recordLogin("bad_credentials")
			respond.Unauthorized(w, r, "invalid email or password")
			return
		}
		// Count a 5xx as an error and anything else as a refusal, such as the
		// 409 for a user who was removed from their workspace.
		rec := &statusRecorder{ResponseWriter: w}
		respond.FromError(rec, r, err, "user")
		if rec.status >= http.StatusInternalServerError {
			recordLogin("error")
		} else {
			recordLogin("refused")
		}
		return
	}

	if h.throttle != nil {
		// Remember this browser and clear its counts (LoginThrottle.SignedIn).
		// That comes after the commit, so that a sign-in that failed clears
		// nothing. If it fails here, the user is signed in anyway, and the
		// counts end within a day.
		if err := h.throttle.SignedIn(w, r, req.Email, verdict); err != nil {
			slog.ErrorContext(r.Context(), "auth: sign-in throttle not cleared after a sign-in", "user_id", res.User.ID, "error", err)
		}
	}

	recordLogin("ok")
	h.cookie.SetCookie(w, res.RawSessionID, res.Session.ExpiresAt)
	respond.JSON(w, http.StatusOK, LoginResponse{
		UserID:    res.User.ID,
		TenantID:  res.TenantID,
		Email:     res.User.Email,
		Livemode:  res.Session.Livemode,
		ExpiresAt: res.Session.ExpiresAt.Format("2006-01-02T15:04:05Z07:00"),
	})
}

// SetModeReq is the body of POST /v1/auth/mode. Livemode is a pointer, so that
// a missing value is not taken for false.
type SetModeReq struct {
	Livemode *bool `json:"livemode"`
}

// setMode switches the session between test and live mode. Without a session
// that works, it answers 401. If the audit row cannot be written, the mode
// does not change and the answer is 500 (Service.SetMode).
func (h *Handler) setMode(w http.ResponseWriter, r *http.Request) {
	c, err := r.Cookie(session.CookieName)
	if err != nil || c.Value == "" {
		respond.Unauthorized(w, r, "missing session — sign in at /login")
		return
	}

	var req SetModeReq
	if !respond.DecodeStrict(w, r, &req) {
		return
	}
	if req.Livemode == nil {
		respond.ValidationField(w, r, "livemode", "livemode is required")
		return
	}

	sess, found, err := h.users.SetMode(r.Context(), c.Value, *req.Livemode)
	if err != nil {
		// The mode has not changed.
		slog.ErrorContext(r.Context(), "mode switch failed; the session keeps its mode", "error", err)
		respond.InternalError(w, r)
		return
	}
	if !found {
		respond.Unauthorized(w, r, "invalid or expired session")
		return
	}
	session.NameActor(r.Context(), sess)

	respond.JSON(w, http.StatusOK, map[string]any{
		"livemode": sess.Livemode,
	})
}

// logout ends the session and clears the cookie. If the session cannot be
// ended, it answers 500 and leaves the cookie, so that no browser looks signed
// out while its session still works. If the session had ended already, it only
// clears the cookie. Without a cookie it changes nothing.
func (h *Handler) logout(w http.ResponseWriter, r *http.Request) {
	if !respond.NoBody(w, r) {
		return
	}
	c, err := r.Cookie(session.CookieName)
	if err != nil || c.Value == "" {
		// Without a cookie there is nothing to record. Say so, or the check
		// for missing audit rows would report this request.
		audit.MarkSkip(r.Context())
		// Do not clear the cookie here. Browsers leave it out of a request
		// from another website (SameSite=Lax), so the browser may still have
		// one. Clearing it would let any website sign the user out of the
		// dashboard.
		w.WriteHeader(http.StatusNoContent)
		return
	}

	sess, found, err := h.users.Logout(r.Context(), c.Value)
	if err != nil {
		// The session still works, so leave the cookie.
		slog.ErrorContext(r.Context(), "sign-out failed; the session is still signed in", "error", err)
		respond.InternalError(w, r)
		return
	}
	if found {
		session.NameActor(r.Context(), sess)
	} else {
		// The session had ended already, so there is nothing to record.
		audit.MarkSkip(r.Context())
	}

	h.cookie.ClearCookie(w)
	w.WriteHeader(http.StatusNoContent)
}

type RequestResetReq struct {
	Email string `json:"email"`
}

// requestPasswordReset emails a reset link if the address has an account. It
// always gives the same 200, so the answer does not say whether it does.
func (h *Handler) requestPasswordReset(w http.ResponseWriter, r *http.Request) {
	var req RequestResetReq
	if !respond.DecodeStrict(w, r, &req) {
		return
	}
	if req.Email == "" {
		respond.ValidationField(w, r, "email", "email is required")
		return
	}

	plaintext, tenantID, targetUserID, err := h.users.IssueResetToken(r.Context(), req.Email)
	switch {
	case errors.Is(err, ErrResetSendCapped):
		// This account has had enough emails for now, so none is sent. Go on
		// to the same answer as always. Only an address with an account can
		// reach this limit, so any other answer would say that there is one.
		// It is normal, so it is a warning and not an error.
		slog.WarnContext(r.Context(), "password reset throttled — send skipped", "reason", "per-account cap")
	case err != nil:
		slog.ErrorContext(r.Context(), "password reset issue failed", "error", err)
		// The answer stays the same.
	}

	if plaintext != "" && tenantID != "" {
		// An error is only logged, because the answer must stay the same.
		resetLink, err := h.buildResetLink(plaintext)
		switch {
		case errors.Is(err, errNoDashboardBaseURL):
			// Without DASHBOARD_BASE_URL, send nothing. Never take the address
			// from the request (buildResetLink).
			slog.ErrorContext(r.Context(), "password reset email not sent: DASHBOARD_BASE_URL is unset; refusing to build a reset link from request headers", "tenant_id", tenantID)
		case err != nil:
			slog.ErrorContext(r.Context(), "password reset link not built", "tenant_id", tenantID, "error", err)
		default:
			// Nobody is signed in, so ctx has no mode, and the outbox refuses
			// an email without one. Like everything about an account, it is in
			// test mode.
			sendCtx := postgres.WithLivemode(r.Context(), false)
			// The email greets the user by their address.
			if sendErr := h.email.SendPasswordReset(sendCtx, tenantID, req.Email, req.Email, resetLink); sendErr != nil {
				slog.ErrorContext(r.Context(), "password reset email send failed", "error", sendErr)
			}
		}
		// Record the request in the account's workspace. That happens only
		// when there is an account, and the answer does not show it. The row
		// names the user by ID, not by email, because an audit row cannot be
		// deleted.
		h.auditResetRequest(r.Context(), tenantID, targetUserID)
	} else {
		// Nothing was changed, and a row would say that the address has no
		// account. Say so, or the check for missing audit rows would report
		// this request.
		audit.MarkSkip(r.Context())
	}

	// Tell whether this server can send reset emails at all. It is the same
	// for every address, so it says nothing about accounts. The page can then
	// say so, instead of promising an email that never comes.
	emailDelivery := "ok"
	if h.dashboardBaseURL == "" || !h.smtpConfigured {
		emailDelivery = "not_configured"
	}
	respond.JSON(w, http.StatusOK, map[string]string{
		"message":        "if an account exists for that email, a password-reset link has been sent",
		"email_delivery": emailDelivery,
	})
}

type ConfirmResetReq struct {
	Token    string `json:"token"`
	Password string `json:"password"`
}

// checkPasswordResetToken answers 200 when a reset link still works, and a 422
// invalid_or_expired otherwise. It does not use the link up. The page asks
// before it shows the form.
func (h *Handler) checkPasswordResetToken(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")
	if err := h.users.CheckResetToken(r.Context(), token); err != nil {
		respond.ValidationCoded(w, r, "token", "invalid_or_expired", "the reset link is unknown, expired or already used")
		return
	}
	respond.JSON(w, http.StatusOK, map[string]any{"valid": true})
}

// confirmPasswordReset sets a new password from a reset link and ends all of
// the user's sessions (Service.ConfirmReset). The 422 names password for one
// that is refused, and token for a link that no longer works.
func (h *Handler) confirmPasswordReset(w http.ResponseWriter, r *http.Request) {
	var req ConfirmResetReq
	if !respond.DecodeStrict(w, r, &req) {
		return
	}
	if req.Token == "" {
		respond.ValidationField(w, r, "token", "token is required")
		return
	}
	if req.Password == "" {
		respond.ValidationField(w, r, "password", "password is required")
		return
	}

	u, err := h.users.ConfirmReset(r.Context(), req.Token, req.Password)
	if err != nil {
		respond.FromError(w, r, err, "password_reset")
		return
	}

	// The user can read the account's email, so remember this browser. Someone
	// who was held out by another person's guesses can then sign in from here.
	// Other browsers stay held (LoginThrottle.InboxProved). An error is only
	// logged, because the password has been changed.
	if h.throttle != nil {
		if err := h.throttle.InboxProved(w, r, u.Email); err != nil {
			slog.ErrorContext(r.Context(), "auth: sign-in throttle did not mark the browser after a password reset", "user_id", u.ID, "error", err)
		}
	}

	respond.JSON(w, http.StatusOK, map[string]string{
		"message": "password updated — sign in with your new password",
	})
}

// writeLoginThrottled answers 429 and says how long to wait. An unknown email
// gets the same answer.
func writeLoginThrottled(w http.ResponseWriter, r *http.Request, wait time.Duration) {
	secs := retryAfterSeconds(wait)
	minutes := (secs + 59) / 60
	unit := "minutes"
	if minutes == 1 {
		unit = "minute"
	}
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	respond.Error(w, r, http.StatusTooManyRequests, "login_throttled",
		fmt.Sprintf("Too many sign-in attempts. Try again in %d %s.", minutes, unit))
}

// statusRecorder remembers the status of a response, for the sign-in metric.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

// retryAfterSeconds returns a wait in whole seconds, rounded up, and at least
// 1.
func retryAfterSeconds(wait time.Duration) int {
	secs := int((wait + time.Second - 1) / time.Second)
	if secs < 1 {
		secs = 1
	}
	return secs
}

// buildResetLink returns the link to the page where a user sets a new
// password. It uses DASHBOARD_BASE_URL and never the request. An attacker can
// choose the request's Host header, and the user would then get a link that
// gives the token to the attacker. Without DASHBOARD_BASE_URL it returns
// errNoDashboardBaseURL.
func (h *Handler) buildResetLink(token string) (string, error) {
	if h.dashboardBaseURL == "" {
		return "", errNoDashboardBaseURL
	}
	return weblink.Build(h.dashboardBaseURL, url.Values{"token": {token}}, "reset-password")
}

// errNoDashboardBaseURL means that DASHBOARD_BASE_URL is not set, so there is
// no link.
var errNoDashboardBaseURL = errors.New("DASHBOARD_BASE_URL is unset")

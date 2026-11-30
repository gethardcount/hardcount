package middleware

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/logging"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/request"
	"github.com/gethardcount/hardcount/internal/version"
)

// statusPending is the status_code of a reserved key whose request has not
// stored its answer yet. A stored answer's status is always above it.
const statusPending = 0

const (
	// idempotencyOrphanAfter is the age past which a retry is told the first
	// request's outcome is unknown: the server stopped, or the store failed,
	// before the request stored its answer. Its change may have committed, so
	// the key is never freed for a second run. domain.IdempotencyOrphanAfter
	// says which requests can outlast it.
	idempotencyOrphanAfter = domain.IdempotencyOrphanAfter

	// keyQueryTimeout bounds each transaction on idempotency_keys.
	keyQueryTimeout = 2 * time.Second
)

// Idempotency returns the middleware that makes a retried write safe.
//
// It guards a POST, PUT or PATCH that a tenant sends with an Idempotency-Key.
// Every other request passes through, and so does a request that ignore
// returns true for: it runs as if no key was sent. A nil ignore matches
// nothing. The server passes keepsNoKey (internal/api) as ignore.
//
// ignore is asked before the handler runs. After it, freesKey says whether
// the answer is kept.
//
// A key is kept per tenant and mode for 24 hours, the expires_at default on
// idempotency_keys. A request is the same request as the one that first used
// the key when its caller (the API key, or the dashboard user), method, path,
// query string and body match:
//
//   - The first request runs, to its end even if its client hangs up, and
//     its handler's answer is stored, unless freesKey says the answer frees
//     the key: then the next request with the key runs.
//   - The same request again gets the stored answer replayed, with
//     Idempotent-Replayed: true. While the first still runs, it gets 409
//     conflict_idempotency at once, and the client retries with the key.
//   - Any other request with the key gets 422 idempotency_error at once,
//     finished or not. So a stored answer goes only to its own caller, never
//     to another key or user of the account.
//
// Its other answers are in docs/architecture.md, "Where a refusal comes from".
func Idempotency(db *postgres.DB, ignore func(*http.Request) bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return IdempotencyGuard{db: db, ignore: ignore, next: next}
	}
}

// IdempotencyGuard makes a retried write safe. Idempotency makes it; its doc
// has the rules.
type IdempotencyGuard struct {
	db     *postgres.DB
	ignore func(*http.Request) bool
	next   http.Handler
}

func (g IdempotencyGuard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	writes := r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	tenantID := auth.TenantID(r.Context())
	if !writes || (g.ignore != nil && g.ignore(r)) || key == "" {
		g.next.ServeHTTP(w, r)
		return
	}
	// Refuse a key Postgres can't store; otherwise reserveKey fails and the
	// client gets a 503 "retry" that fails the same way every time:
	//   - over 255 characters (the cap on a usage event's idempotency_key);
	//   - not valid UTF-8 (Go accepts raw bytes in a header; Postgres text doesn't).
	if utf8.RuneCountInString(key) > domain.MaxIdempotencyKeyLen {
		respond.ValidationField(w, r, "Idempotency-Key",
			fmt.Sprintf("Idempotency-Key is longer than %d characters", domain.MaxIdempotencyKeyLen))
		return
	}
	if !utf8.ValidString(key) {
		respond.ValidationField(w, r, "Idempotency-Key", "Idempotency-Key must be UTF-8 text")
		return
	}

	// Authentication runs first and leaves a caller and its tenant. Anything
	// else means the router is wired wrong; the answer would be kept for no
	// caller.
	caller, ok := requestCaller(r.Context())
	if !ok || tenantID == "" {
		slog.ErrorContext(r.Context(), "idempotency: no caller on the request context; authentication must run before this middleware",
			"path", request.Of(r.Context()).Route().Pattern)
		respond.InternalError(w, r)
		return
	}

	// Refuse a request with no mode (test or live) on its context. Without
	// one, reserveKey's transaction fails and the client gets a 503 "retry"
	// that fails the same way every time.
	if _, err := postgres.Livemode(r.Context()); err != nil {
		respond.FromError(w, r, err, "idempotency")
		return
	}

	// The body is read before the key is reserved, so a body that cannot be
	// read, such as one over the router's cap (413), stores nothing.
	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		if !respond.BodyTooLarge(w, r, err) {
			respond.BadRequest(w, r, "failed to read body")
		}
		return
	}
	_ = r.Body.Close()
	r.Body = io.NopCloser(bytes.NewReader(bodyBytes))

	fingerprint := fingerprintRequest(r.Method, r.URL.RequestURI(), caller, bodyBytes)

	claimed, err := reserveKey(r.Context(), g.db, tenantID, key,
		r.Method, r.URL.Path, fingerprint)
	if err != nil {
		// Running the handler unreserved would let the client's retry run
		// the action a second time. A refused request is safe to retry.
		idempotencyKeyErrors.WithLabelValues("reserve").Inc()
		slog.Log(r.Context(), logging.ErrorLevel(r.Context(), err), "idempotency reserve failed; refusing the request (503) rather than running it unprotected",
			"path", request.Of(r.Context()).Route().Pattern, "error", err)
		w.Header().Set("Retry-After", "1")
		respond.Error(w, r, http.StatusServiceUnavailable, "idempotency_unavailable", "could not record the idempotency key — retry the request with the same key")
		return
	}
	if !claimed {
		replayExistingKey(w, r, g.db, tenantID, key, fingerprint)
		return
	}

	recorder := &responseRecorder{
		ResponseWriter: w,
		statusCode:     http.StatusOK,
		body:           &bytes.Buffer{},
	}
	// Run the handler on a context the client cannot cancel, so the request
	// finishes even if the client hangs up. With the client's context, the
	// hang-up would fail the handler's writes, and the 500 would be stored
	// under the key for 24 hours and replayed to every retry.
	// The route's time limit, mounted inside this middleware, still ends a
	// slow request, and its context ends when the handler returns.
	ctx, bodyRefused := respond.TrackBodyRefusal(context.WithoutCancel(r.Context()))
	// A handler that panics never returns here. The deferred call stores a
	// 500 under the key (storeAfterPanic), and the panic goes on up to the
	// Recoverer, which logs it.
	req := r.WithContext(ctx)
	returned := false
	defer func() {
		if !returned {
			g.storeAfterPanic(req, tenantID, key)
		}
	}()
	g.next.ServeHTTP(recorder, req)
	returned = true

	// Store or free the key on the handler's context. The client cannot
	// cancel it, so the answer is kept for the retry even if the client hung
	// up after the change committed. It has no deadline of its own: the
	// route's time limit sits on a child context, and each key statement
	// sets its own (keyQueryTimeout).
	if freesKey(recorder.statusCode, bodyRefused()) {
		releaseKey(ctx, g.db, tenantID, key, recorder.statusCode)
		return
	}
	finalizeKey(ctx, g.db, tenantID, key,
		recorder.statusCode, recorder.body.Bytes())
}

// storeAfterPanic stores a 500 internal_error under the key of a handler that
// panicked, whatever the handler had already written. A retry gets the 500 at
// once and runs nothing.
//
// A panic means the handler's own answer cannot be trusted:
//   - part of a 2xx is not the answer, so it is not replayed;
//   - a 401, 403, 409, 422 or 503 does not free the key (freesKey): the
//     handler may have changed something after it.
//
// The client's answer is the Recoverer's to write. It writes this same body,
// request id included, when the handler had written nothing. After
// http.ErrAbortHandler the client gets no answer, and the 500 is stored too.
//
// If the store fails, the key stays pending, and finalizeKey logs it.
func (g IdempotencyGuard) storeAfterPanic(r *http.Request, tenantID, key string) {
	answer := &responseRecorder{ResponseWriter: noClient{}, body: &bytes.Buffer{}}
	respond.InternalError(answer, r)
	finalizeKey(r.Context(), g.db, tenantID, key, answer.statusCode, answer.body.Bytes())
}

// noClient is a ResponseWriter that sends nothing, for an answer that is only
// stored.
type noClient struct{}

func (noClient) Header() http.Header         { return http.Header{} }
func (noClient) Write(b []byte) (int, error) { return len(b), nil }
func (noClient) WriteHeader(int)             {}

// freesKey reports whether the handler's answer frees its key instead of
// being stored, so the next request with the key runs. bodyRefused is true
// when the handler refused the body (respond.WriteBodyError).
func freesKey(status int, bodyRefused bool) bool {
	switch {
	case bodyRefused:
		// Answered before anything changed.
		return true
	case status == http.StatusUnauthorized, status == http.StatusForbidden:
		// A refusal of the caller comes before any change (errs.Forbidden),
		// so another caller's request with the key may run.
		return true
	case status == http.StatusConflict, status == http.StatusUnprocessableEntity:
		// Nothing changed, so free the key:
		//   - 409: the same request may succeed on a retry;
		//   - 422: the client corrects the body and sends it under the same
		//     key. A stored answer would refuse that as a different request.
		return true
	case status == http.StatusServiceUnavailable:
		// A handler answers 503 only when a second run is safe
		// (errs.Unavailable).
		return true
	}
	// Every other answer is stored. A 500 keeps a retry from running again a
	// change that may have committed. A 400 that is not a refused body is
	// stored too: the handler may have written before it answered.
	return false
}

// fingerprintRequest hashes what makes two requests the same request: the
// method, the path with its query string (uri), the caller (requestCaller)
// and the body. A zero byte between the parts keeps a byte moved across a
// boundary from hashing equal: uri "/v1/a" with caller "bc" is not uri
// "/v1/ab" with caller "c".
func fingerprintRequest(method, uri, caller string, body []byte) []byte {
	h := sha256.New()
	h.Write([]byte(method))
	h.Write([]byte{0})
	h.Write([]byte(uri))
	h.Write([]byte{0})
	h.Write([]byte(caller))
	h.Write([]byte{0})
	h.Write(body)
	return h.Sum(nil)
}

// requestCaller names who is calling, as Caller.Actor names it: the API key's
// id, or the dashboard user's id for a session. It is the user and not the
// session, so a person who signs in again and retries is the same caller. ok
// is false when there is no caller.
func requestCaller(ctx context.Context) (caller string, ok bool) {
	switch actorType, id := auth.CallerOf(ctx).Actor(); actorType {
	case "api_key":
		return "key:" + id, true
	case "user":
		return "user:" + id, true
	}
	return "", false
}

// Every statement on idempotency_keys runs on a tenant transaction, whose
// row-level security confines it to the request's tenant and mode, so the
// statements below name only the tenant and the key.

type keyRow struct {
	StatusCode  int
	Body        []byte
	Fingerprint []byte
	ReservedAt  time.Time
}

// reserveKey claims key and reports whether this request won.
//
// Its one statement inserts a pending row, or takes over the row of an
// expired key, which the IdempotencyCleaner has not deleted yet. The row's
// created_at and expires_at come from the column defaults (now, and 24 hours
// on), and a BEFORE INSERT trigger (set_livemode) sets its livemode from the
// transaction's mode, so the conflict on (tenant_id, livemode, key) is in the
// request's mode.
//
// The race: of the requests that send the key at once, exactly one inserts
// and runs, and the others go to replayExistingKey. Of two requests on one
// expired row, the second waits on the first's row lock, then finds the row
// unexpired.
func reserveKey(ctx context.Context, db *postgres.DB, tenantID, key, method, path string, fingerprint []byte) (claimed bool, err error) {
	_, err = inKeyTx(ctx, db, tenantID, "insert", func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`INSERT INTO idempotency_keys (key, tenant_id, http_method, http_path, request_fingerprint, status_code, response_body)
			VALUES ($1, $2, $3, $4, $5, $6, ''::bytea)
			ON CONFLICT (tenant_id, livemode, key) DO UPDATE SET
				http_method = EXCLUDED.http_method,
				http_path = EXCLUDED.http_path,
				request_fingerprint = EXCLUDED.request_fingerprint,
				status_code = EXCLUDED.status_code,
				response_body = EXCLUDED.response_body,
				created_at = EXCLUDED.created_at,
				expires_at = EXCLUDED.expires_at
			WHERE idempotency_keys.expires_at <= now()`,
			key, tenantID, method, path, fingerprint, statusPending,
		)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		claimed = n > 0
		return err
	})
	return claimed && err == nil, err
}

// finalizeKey stores the answer on this request's pending row, which no other
// request can take while it runs. A failure leaves the key pending, so every
// retry with it gets 409 for the rest of its 24 hours and never this answer:
// each one is counted and logged.
func finalizeKey(ctx context.Context, db *postgres.DB, tenantID, key string, statusCode int, body []byte) {
	stage, err := inKeyTx(ctx, db, tenantID, "update", func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`UPDATE idempotency_keys SET status_code = $3, response_body = $4
			WHERE tenant_id = $1 AND key = $2`,
			tenantID, key, statusCode, body)
		return err
	})
	if err != nil {
		idempotencyKeyErrors.WithLabelValues("finalize").Inc()
		slog.ErrorContext(ctx, "idempotency finalize failed; response not stored, key stays pending and retries with it get 409",
			"stage", stage, "tenant_id", tenantID, "status_code", statusCode, "error", err)
	}
}

// releaseKey deletes this request's pending row, freeing the key. A failure
// leaves the key pending, as in finalizeKey, and is counted and logged with
// answerStatus, the status the request answered.
func releaseKey(ctx context.Context, db *postgres.DB, tenantID, key string, answerStatus int) {
	stage, err := inKeyTx(ctx, db, tenantID, "delete", func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`DELETE FROM idempotency_keys WHERE tenant_id = $1 AND key = $2 AND status_code = $3`,
			tenantID, key, statusPending)
		return err
	})
	if err != nil {
		idempotencyKeyErrors.WithLabelValues("release").Inc()
		slog.ErrorContext(ctx, "idempotency release failed; key stays pending and retries with it get 409 instead of running again",
			"stage", stage, "tenant_id", tenantID, "status_code", answerStatus, "error", err)
	}
}

// readKey loads key's row. found is false when its owner released it. It
// runs only after reserveKey found the row unexpired, so it applies no expiry
// rule of its own.
func readKey(ctx context.Context, db *postgres.DB, tenantID, key string) (row keyRow, found bool, err error) {
	_, err = inKeyTx(ctx, db, tenantID, "select", func(ctx context.Context, tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx,
			`SELECT status_code, response_body, request_fingerprint, created_at FROM idempotency_keys
			WHERE tenant_id = $1 AND key = $2`,
			tenantID, key,
		).Scan(&row.StatusCode, &row.Body, &row.Fingerprint, &row.ReservedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		found = err == nil
		return err
	})
	if err != nil {
		return keyRow{}, false, err
	}
	return row, found, nil
}

// inKeyTx runs statement on a tenant transaction bounded by keyQueryTimeout,
// and commits it. On a failure it names the stage that failed: "begin",
// stage (the statement's) or "commit".
func inKeyTx(ctx context.Context, db *postgres.DB, tenantID, stage string, statement func(context.Context, *sql.Tx) error) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, keyQueryTimeout)
	defer cancel()

	tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return "begin", err
	}
	defer postgres.Rollback(tx)

	if err := statement(ctx, tx); err != nil {
		return stage, err
	}
	if err := tx.Commit(); err != nil {
		return "commit", err
	}
	return "", nil
}

// replayExistingKey answers a request whose key another request holds. It
// reads the key's row once and answers, checked in this order:
//
//   - the row cannot be read: 409 conflict_idempotency;
//   - the row's fingerprint is not this request's: 422 idempotency_error;
//   - the row holds an answer: that answer, replayed;
//   - the owner freed the key: 409 conflict_idempotency;
//   - the reservation is older than idempotencyOrphanAfter: 409
//     conflict_idempotency_unresolved;
//   - otherwise the first request is still running: 409
//     conflict_idempotency.
//
// It never waits for the first request: the client retries with the key.
func replayExistingKey(w http.ResponseWriter, r *http.Request, db *postgres.DB, tenantID, key string, fingerprint []byte) {
	ctx := r.Context()
	row, found, err := readKey(ctx, db, tenantID, key)
	if err != nil {
		// Not running the request: the first one may be running it now.
		respond.Error(w, r, http.StatusConflict, "conflict_idempotency",
			"Another request holds this Idempotency-Key, and its state could not be read. Retry in a moment with the same key.")
		return
	}
	// Checked before the row's state, so another caller learns nothing of
	// the first request: not whether it has ended, nor how.
	if found && !bytes.Equal(row.Fingerprint, fingerprint) {
		respond.Error(w, r, http.StatusUnprocessableEntity, "idempotency_error",
			"This Idempotency-Key was first used by another caller or with a different request. Use a new key for a new request.")
		return
	}
	if found && row.StatusCode != statusPending {
		// A replay changes nothing, and the first request wrote the audit
		// row. Without the mark, the audit detector, which wraps this
		// middleware, would report every replayed 2xx; a second row would
		// record a change that never happened.
		audit.MarkSkip(ctx)

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Hardcount-Version", version.Version)
		w.Header().Set("Idempotent-Replayed", "true")
		w.WriteHeader(row.StatusCode)
		_, _ = w.Write(row.Body)
		return
	}
	// The owner freed the key. This request still lost the race, so it
	// retries rather than run beside whatever took the key next.
	if !found {
		respond.Error(w, r, http.StatusConflict, "conflict_idempotency",
			"The request that held this Idempotency-Key ended without a stored answer. Retry with the same key.")
		return
	}
	// An orphaned reservation never gets an answer, so a retry with the key
	// would never learn what its owner did.
	if age := time.Since(row.ReservedAt); age > idempotencyOrphanAfter {
		respond.Error(w, r, http.StatusConflict, "conflict_idempotency_unresolved",
			fmt.Sprintf("A request with this Idempotency-Key started %s ago and never recorded an outcome — the replica handling it may have died mid-request. Whether its side effect committed is unknown: fetch the resource to check, then retry with a NEW idempotency key only if it does not exist.", age.Round(time.Minute)))
		return
	}
	respond.Error(w, r, http.StatusConflict, "conflict_idempotency",
		"A request with this Idempotency-Key is still running. Retry in a moment with the same key.")
}

// responseRecorder keeps a copy of the answer it writes to the client.
type responseRecorder struct {
	http.ResponseWriter
	statusCode int
	body       *bytes.Buffer
	answered   bool // the status is set; a later WriteHeader changes nothing on the wire, so nothing here either
}

func (r *responseRecorder) WriteHeader(code int) {
	if !r.answered {
		r.statusCode, r.answered = code, true
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *responseRecorder) Write(b []byte) (int, error) {
	r.answered = true
	r.body.Write(b)
	return r.ResponseWriter.Write(b)
}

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
	"github.com/gethardcount/hardcount/internal/platform/run"
	"github.com/gethardcount/hardcount/internal/version"
)

// statusPending is the status_code of an Idempotency-Key's row in
// idempotency_keys until its request stores an answer. A stored answer has
// its HTTP status there, never 0.
const statusPending = 0

const (
	// idempotencyOrphanAfter is how long a key's row in idempotency_keys may
	// stay at statusPending before a retry is told the outcome is unknown (409
	// conflict_idempotency_unresolved). A request that old almost always died
	// (the server stopped) or could not store its answer (finalizeKey or
	// releaseKey failed). Its change may have committed, so the key stays
	// held until it expires and no second run starts.
	// domain.IdempotencyOrphanAfter says how the value was chosen and which
	// requests can outlast it.
	idempotencyOrphanAfter = domain.IdempotencyOrphanAfter

	// keyQueryTimeout bounds each transaction on idempotency_keys.
	keyQueryTimeout = 2 * time.Second

	// requestLimit bounds one guarded request, with every run it starts and
	// waits for: a route's own limit (5 minutes at most) and then the steps
	// after a commit (5 minutes).
	requestLimit = 11 * time.Minute
)

// Idempotency returns the middleware that makes a retried write safe: the
// first request with an Idempotency-Key runs, and a retry of it gets the
// first request's answer instead of running again.
//
// It guards a POST, PUT or PATCH that a tenant sends with an Idempotency-Key.
// Every other request passes through, as if it sent no key. So does a
// request the ignore function returns true for; a nil ignore skips none. The
// server passes keepsNoKey (internal/api) as ignore.
//
// A key is remembered for 24 hours (the expires_at default on
// idempotency_keys), per tenant and per mode (test or live). A request is the
// same request as the first one with the key when its caller (the API key, or
// the dashboard user), method, path, query string and body match.
//
// What a request with the key gets:
//
//   - The first request runs to its end, even if its client hangs up. Its
//     answer is stored. The exception is an answer freesKey returns true
//     for: the key's row is deleted, and the next request with the key runs.
//   - The same request again gets the stored answer, with
//     Idempotent-Replayed: true. While the first still runs, it gets 409
//     conflict_idempotency at once, and the client retries with the key.
//   - A different request with the key gets 422 idempotency_error at once,
//     whether the first has finished or not. A stored answer is therefore
//     replayed only to the caller that made the first request, never to
//     another API key or user of the same tenant.
//
// Its other answers are in docs/architecture.md, "Where a refusal comes from".
func Idempotency(db *postgres.DB, ignore func(*http.Request) bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return IdempotencyGuard{db: db, ignore: ignore, next: next}
	}
}

// IdempotencyGuard is the handler Idempotency wraps a route in. Idempotency's
// doc has the rules it keeps.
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

	// Answer 500 when the request has no caller or no tenant. Authentication
	// runs before this middleware and sets both, so this is a wiring bug, and
	// an answer stored under the key would belong to no caller.
	caller, ok := requestCaller(r.Context())
	if !ok || tenantID == "" {
		slog.ErrorContext(r.Context(), "idempotency: no caller on the request context; authentication must run before this middleware",
			"path", request.Of(r.Context()).Route().Pattern)
		respond.InternalError(w, r)
		return
	}

	// Refuse a request with no mode (test or live) on its context. reserveKey's
	// transaction needs the mode; without it the client gets a 503 "retry"
	// that fails the same way every time.
	if _, err := postgres.Livemode(r.Context()); err != nil {
		respond.FromError(w, r, err, "idempotency")
		return
	}

	// Read the whole body before reserving the key. A body that cannot be
	// read, such as one over the router's size cap (413), is refused here and
	// leaves no row under the key.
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
		// Answer 503 without running the handler when the key's row could not
		// be written. If the handler ran now, with no row under the key, the
		// client's retry would run the change a second time. A request
		// refused here changed nothing and is safe to send again.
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
	// finishes even if the client hangs up. On the client's context, a hang-up
	// would fail the handler's writes, and that 500 would be stored under the
	// key and replayed to every retry for 24 hours.
	// A slow request still ends: the Timeout middleware runs inside this one
	// and gives the handler a child context with the route's time limit.
	// That child context is cancelled when the handler returns.
	detached, cancel := run.Detach(r.Context(), requestLimit)
	defer cancel()
	ctx, bodyRefused := respond.TrackBodyRefusal(detached)
	req := r.WithContext(ctx)
	// Store a 500 under the key if the handler panics (storeAfterPanic). A
	// panic skips the lines after ServeHTTP, so a deferred call does it. The
	// panic then goes on up to the Recoverer middleware, which logs it.
	returned := false
	defer func() {
		if !returned {
			g.storeAfterPanic(req, tenantID, key)
		}
	}()
	g.next.ServeHTTP(recorder, req)
	returned = true

	// Store the answer, or delete the key's row so the key is free again
	// (freesKey decides). Each key statement records it whatever became of
	// ctx (inKeyTx): the answer is kept for a retry even if the client hung up
	// after the change committed.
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
// What the handler wrote before it panicked is not used:
//   - part of a 2xx is not the answer, so it is not replayed;
//   - a 401, 403, 409, 422 or 503 would free the key (freesKey), but the
//     handler may have changed something after it wrote that status.
//
// The client is answered by the Recoverer middleware, not here. It writes
// this same body, with the same request id, when the handler had written
// nothing. After a panic with http.ErrAbortHandler the client gets no answer;
// the 500 is stored all the same.
//
// If the store fails, the key's row stays at statusPending, and finalizeKey
// logs it.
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

// freesKey reports whether the key's row is deleted after this answer,
// instead of the answer being stored. The next request with the key then
// runs. bodyRefused is true when the handler refused the request's body
// (respond.WriteBodyError).
func freesKey(status int, bodyRefused bool) bool {
	switch {
	case bodyRefused:
		// Free the key: a refused body is answered before anything changes.
		return true
	case status == http.StatusUnauthorized, status == http.StatusForbidden:
		// Free the key: the caller is refused before anything changes
		// (errs.Forbidden), so another caller's request with the key may run.
		return true
	case status == http.StatusConflict, status == http.StatusUnprocessableEntity:
		// Free the key: nothing changed.
		//   - 409: the same request may succeed on a retry;
		//   - 422: the client corrects the body and sends it under the same
		//     key. A stored answer would refuse that as a different request.
		return true
	case status == http.StatusServiceUnavailable:
		// Free the key: a handler answers 503 only when running the request
		// again is safe (errs.Unavailable).
		return true
	}
	// Store every other answer:
	//   - a 500, because the change may have committed, and a retry must not
	//     run it again;
	//   - a 400 that is not a refused body, because the handler may have
	//     changed something before it answered.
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

// requestCaller names who is calling: "key:" and the API key's id, or "user:"
// and the dashboard user's id. A dashboard request is named by its user, not
// its session, so a person who signs in again and retries is the same caller.
// ok is false when the request has no caller.
func requestCaller(ctx context.Context) (caller string, ok bool) {
	switch actorType, id := auth.CallerOf(ctx).Actor(); actorType {
	case "api_key":
		return "key:" + id, true
	case "user":
		return "user:" + id, true
	}
	return "", false
}

// keyRow is one key's row in idempotency_keys.
type keyRow struct {
	StatusCode  int
	Body        []byte
	Fingerprint []byte
	ReservedAt  time.Time
}

// reserveKey claims key for this request and reports whether it got it.
//
// Its one statement inserts a row at statusPending, or takes over the row of
// a key that expired and that the IdempotencyCleaner job has not deleted yet.
// The column defaults set created_at (now) and expires_at (24 hours on). A
// BEFORE INSERT trigger (set_livemode) sets livemode from the transaction's
// mode. So a test request's key conflicts only with a test row, and a live
// request's only with a live row.
//
// Of the requests that send one key at the same time, exactly one inserts
// and runs. The others get claimed false and go to replayExistingKey.
// Two requests can find the same expired row. The second waits for the
// first one's row lock. When it gets the lock, the row is no longer expired,
// so its update matches nothing and it gets claimed false.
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

// finalizeKey stores the answer on this request's row. No other request can
// take the row while this one runs, so the UPDATE matches on the tenant and
// the key alone. If the store fails, the row stays at statusPending: every
// retry with the key gets 409 for the rest of its 24 hours and never this
// answer. The failure is counted and logged.
func finalizeKey(ctx context.Context, db *postgres.DB, tenantID, key string, statusCode int, body []byte) {
	ctx, cancel := run.Record(ctx)
	defer cancel()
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

// releaseKey deletes this request's row, which frees the key for the next
// request. If the delete fails, the row stays at statusPending and every
// retry with the key gets 409. The failure is counted and logged with
// answerStatus, the status the request answered.
func releaseKey(ctx context.Context, db *postgres.DB, tenantID, key string, answerStatus int) {
	ctx, cancel := run.Record(ctx)
	defer cancel()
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

// readKey loads key's row. found is false when the row is gone: the first
// request with the key freed it (releaseKey). readKey checks no expiry,
// because it runs only after reserveKey found the row unexpired.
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

// inKeyTx runs statement on a tenant transaction (postgres.TxTenant) bounded
// by keyQueryTimeout, and commits it. Every statement in this file runs
// through it: row-level security limits the transaction to the request's
// tenant and mode (test or live), which is why the statements name only the
// tenant and the key. On a failure it returns which step failed: "begin",
// the caller's stage name for the statement, or "commit".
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

// replayExistingKey answers a request whose key an earlier request already
// holds (the first request). It reads the key's row once and gives the answer
// of the first line that is true:
//
//   - the row cannot be read: 409 conflict_idempotency;
//   - the row's fingerprint is not this request's: 422 idempotency_error;
//   - the row holds an answer: that answer, replayed;
//   - the row is gone, because the first request freed the key: 409
//     conflict_idempotency;
//   - the row has been at statusPending longer than idempotencyOrphanAfter:
//     409 conflict_idempotency_unresolved;
//   - otherwise the first request is still running: 409
//     conflict_idempotency.
//
// It never waits for the first request: the client retries with the key.
func replayExistingKey(w http.ResponseWriter, r *http.Request, db *postgres.DB, tenantID, key string, fingerprint []byte) {
	ctx := r.Context()
	row, found, err := readKey(ctx, db, tenantID, key)
	if err != nil {
		// Answer 409 and do not run this request: the first request may be
		// running the same change now.
		respond.Error(w, r, http.StatusConflict, "conflict_idempotency",
			"Another request holds this Idempotency-Key, and its state could not be read. Retry in a moment with the same key.")
		return
	}
	// Refuse a different request before looking at whether the row holds an
	// answer, so another caller never gets the first request's answer or its
	// status.
	if found && !bytes.Equal(row.Fingerprint, fingerprint) {
		respond.Error(w, r, http.StatusUnprocessableEntity, "idempotency_error",
			"This Idempotency-Key was first used by another caller or with a different request. Use a new key for a new request.")
		return
	}
	if found && row.StatusCode != statusPending {
		// Mark the request as needing no audit row (audit.MarkSkip), then
		// replay the stored answer. A replay changes nothing, and the first
		// request wrote the audit row. Without the mark, the middleware in
		// audit_detector.go would count every replayed 2xx as a change that
		// wrote no audit row.
		audit.MarkSkip(ctx)

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Hardcount-Version", version.Version)
		w.Header().Set("Idempotent-Replayed", "true")
		w.WriteHeader(row.StatusCode)
		_, _ = w.Write(row.Body)
		return
	}
	// The row is gone: the first request freed the key. Answer 409 so the
	// client retries. Do not run this request now: a third request may have
	// taken the key since, and the two would run at once.
	if !found {
		respond.Error(w, r, http.StatusConflict, "conflict_idempotency",
			"The request that held this Idempotency-Key ended without a stored answer. Retry with the same key.")
		return
	}
	// Tell the client the outcome is unknown when the row has been pending
	// past idempotencyOrphanAfter: the first request, which holds the key,
	// died or could not store its answer. The client checks whether the
	// change happened, and retries with a new key only if it did not.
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

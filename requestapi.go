package lawpaydocuseal

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"hash/fnv"
	"io"
	"net/http"
)

// requestRoutes are the JSON endpoints for signing any document (PRD 11.9): DocuSeal
// templates and their maps, the send screen's options, layouts, and requests.
func (s *Server) requestRoutes(m *http.ServeMux) {
	m.HandleFunc("POST /contracts/signature.request.v1/{op}", s.contractHook)
	m.HandleFunc("GET /api/templates", s.api(func(ctx context.Context, v viewer, r *http.Request) (int, any, error) {
		ts, err := s.Templates(ctx, v)
		return http.StatusOK, map[string]any{"data": ts}, err
	}))
	m.HandleFunc("GET /api/template-maps", s.api(func(ctx context.Context, v viewer, r *http.Request) (int, any, error) {
		ms, err := s.TemplateMaps(ctx, v)
		return http.StatusOK, map[string]any{"data": ms}, err
	}))
	m.HandleFunc("POST /api/template-maps", s.api(func(ctx context.Context, v viewer, r *http.Request) (int, any, error) {
		var in TemplateMapInput
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		tm, err := s.SaveTemplateMap(ctx, v, in)
		return http.StatusOK, tm, err
	}))
	m.HandleFunc("GET /api/send-options", s.api(func(ctx context.Context, v viewer, r *http.Request) (int, any, error) {
		o, err := s.SendOptionsFor(ctx, v, matterOf(v, r))
		return http.StatusOK, o, err
	}))
	m.HandleFunc("GET /api/signable-files", s.api(func(ctx context.Context, v viewer, r *http.Request) (int, any, error) {
		fs, err := s.SignableFiles(ctx, v, matterOf(v, r))
		return http.StatusOK, map[string]any{"data": fs}, err
	}))
	m.HandleFunc("GET /api/layouts/{file_id}", s.api(func(ctx context.Context, v viewer, r *http.Request) (int, any, error) {
		l, err := s.GetLayout(ctx, v, r.PathValue("file_id"))
		return http.StatusOK, l, err
	}))
	m.HandleFunc("PUT /api/layouts/{file_id}", s.api(func(ctx context.Context, v viewer, r *http.Request) (int, any, error) {
		var in Layout
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		l, err := s.SaveLayout(ctx, v, r.PathValue("file_id"), in)
		return http.StatusOK, l, err
	}))
	m.HandleFunc("GET /api/requests", s.api(func(ctx context.Context, v viewer, r *http.Request) (int, any, error) {
		gs, err := s.Requests(ctx, v, r.URL.Query().Get("matter_id"), r.URL.Query().Get("status"))
		return http.StatusOK, map[string]any{"data": gs}, err
	}))
	m.HandleFunc("POST /api/requests", s.api(func(ctx context.Context, v viewer, r *http.Request) (int, any, error) {
		body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+one))
		if err != nil {
			return zero, nil, err
		}
		if len(body) > maxBody {
			return zero, nil, fail(http.StatusRequestEntityTooLarge, "body_too_large", "The request body is too large.")
		}
		var in SendInput
		if err := decodeBody(body, &in); err != nil {
			return zero, nil, err
		}
		if in.MatterID == "" {
			in.MatterID = v.Matter()
		}
		key := r.Header.Get("Idempotency-Key")
		if key == "" {
			g, err := s.SendRequest(ctx, v.actor(), in)
			return http.StatusCreated, g, err
		}
		if !v.canEdit() {
			return zero, nil, errForbidden
		}
		digest := sha256.Sum256([]byte(key))
		fingerprint := sha256.Sum256(append([]byte(in.MatterID+"\x00"), body...))
		requestKey := apiRequestKey{
			userID:      v.UserID,
			digest:      hex.EncodeToString(digest[:]),
			fingerprint: hex.EncodeToString(fingerprint[:]),
		}

		in.requestKey = &requestKey
		g, err := s.sendKeyedRequest(ctx, v.actor(), in)
		return http.StatusCreated, g, err
	}))
	m.HandleFunc("GET /api/requests/{id}", s.api(func(ctx context.Context, v viewer, r *http.Request) (int, any, error) {
		if !v.staff() {
			return 0, nil, errNotFound
		}
		g, err := s.GetRequest(ctx, v.actor(), r.PathValue("id"))
		return http.StatusOK, g, err
	}))
	m.HandleFunc("POST /api/requests/{id}/void", s.api(func(ctx context.Context, v viewer, r *http.Request) (int, any, error) {
		var req struct {
			Reason string `json:"reason"`
		}
		if err := decode(r, &req); err != nil {
			return 0, nil, err
		}
		g, err := s.VoidRequest(ctx, v.actor(), r.PathValue("id"), req.Reason)
		return http.StatusOK, g, err
	}))
	m.HandleFunc("POST /api/requests/{id}/signers/{signer_id}/resend", s.api(func(ctx context.Context, v viewer, r *http.Request) (int, any, error) {
		g, err := s.ResendSigner(ctx, v.actor(), r.PathValue("id"), r.PathValue("signer_id"))
		return http.StatusOK, g, err
	}))
}

// requestDB lets a file send use the key transaction for every database read.
type requestDB interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func lockRequestKey(ctx context.Context, tx *sql.Tx, key apiRequestKey) error {
	_, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, advisoryLockKey(key.userID, key.digest))
	return err
}

func (s *Server) sendKeyedRequest(ctx context.Context, a actor, in SendInput) (Request, error) {
	key := *in.requestKey
	if in.FileID != "" {
		// Keep the lock from the replay lookup through conversion and key insertion.
		tx, err := s.c.DB.BeginTx(ctx, nil)
		if err != nil {
			return Request{}, err
		}
		defer func() { _ = tx.Rollback() }()
		if err := lockRequestKey(ctx, tx, key); err != nil {
			return Request{}, err
		}
		g, found, err := s.replayRequest(ctx, tx, a, key)
		if err != nil {
			return Request{}, err
		}
		if found {
			return g, tx.Commit()
		}
		return s.sendRequest(ctx, a, in, tx)
	}

	// Templates have no conversion side effect. They can prepare in parallel and
	// contend at the key insert, which also takes the lock used by file sends.
	g, found, err := s.replayRequest(ctx, s.c.DB, a, key)
	if found || err != nil {
		return g, err
	}
	g, err = s.SendRequest(ctx, a, in)
	if !errors.Is(err, errKeyTaken) {
		return g, err
	}
	g, found, err = s.replayRequest(ctx, s.c.DB, a, key)
	if !found && err == nil {
		err = fail(http.StatusConflict, "request_in_progress", "Another call with this key just finished. Send the call again.")
	}
	return g, err
}

func (s *Server) replayRequest(ctx context.Context, db requestDB, a actor, key apiRequestKey) (Request, bool, error) {
	var fingerprint, id string
	err := db.QueryRowContext(ctx, `SELECT fingerprint, request_id FROM api_request_keys
		WHERE user_id = $1 AND key_sha256 = $2`, key.userID, key.digest).Scan(&fingerprint, &id)
	if errors.Is(err, errNoRows) {
		return Request{}, false, nil
	}
	if err != nil {
		return Request{}, false, err
	}
	if fingerprint != key.fingerprint {
		return Request{}, true, fail(http.StatusUnprocessableEntity, "idempotency_key_reused",
			"This Idempotency-Key was already used with a different request body or matter. Use a new key.")
	}
	g, err := s.getRequest(ctx, db, a, id)
	if err != nil || g.State != "sending" {
		return g, true, err
	}
	// A retry may recover a send only after its renewable lease has expired.
	// NULL has no ownership information, as with requests from before the lease.
	const reason = "The send did not finish and may need checking in DocuSeal."
	_, err = db.ExecContext(ctx, `UPDATE document_requests SET state = 'error', last_error = $2, updated_at = $3
		WHERE id = $1 AND state = 'sending' AND send_lease_until <= clock_timestamp()`, id, reason, s.now())
	if err != nil {
		return Request{}, true, err
	}
	// Use the current row even when a sender won the update race.
	g, found, err := requestByID(ctx, db, id)
	if err == nil && !found {
		err = errNotFound
	}
	return g, true, err
}

// advisoryLockKey computes a 64-bit hash for pg_advisory_xact_lock from user id and key digest.
func advisoryLockKey(userID, digest string) int64 {
	h := fnv.New64a()
	h.Write([]byte(userID))
	h.Write([]byte{byte(zero)})
	h.Write([]byte(digest))
	return int64(h.Sum64())
}

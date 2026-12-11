package lawpaydocuseal

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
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
		g, err := s.sendKeyedRequest(ctx, v.actor(), in, requestKey)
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

func (s *Server) sendKeyedRequest(ctx context.Context, a actor, in SendInput, key apiRequestKey) (Request, error) {
	id, fingerprint, err := key.lookup(ctx, s.c.DB)
	if err == nil {
		return s.replayRequest(ctx, a, key, id, fingerprint)
	}
	if !errors.Is(err, errNoRows) {
		return Request{}, err
	}

	// The lookup must see the previous holder's commit after it acquires the lock.
	tx, err := s.beginRequestTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return Request{}, err
	}
	defer tx.close()
	locked, err := key.tryLock(ctx, tx.Tx)
	if err != nil {
		return Request{}, err
	}
	// Check even when the lock is busy. A commit may have landed after the first lookup.
	id, fingerprint, err = key.lookup(ctx, tx)
	if errors.Is(err, errNoRows) {
		if locked {
			return s.sendRequest(ctx, a, in, tx, &key)
		}
		return Request{}, &appError{Status: http.StatusConflict, Code: "request_in_progress", RetryAfter: "1",
			Message: "A request with this key is still being prepared. Retry with the same key and body."}
	}
	if err != nil {
		return Request{}, err
	}
	tx.close()
	return s.replayRequest(ctx, a, key, id, fingerprint)
}

func (key apiRequestKey) tryLock(ctx context.Context, tx *sql.Tx) (bool, error) {
	lockHash := sha256.Sum256([]byte("api_request_keys\x00" + key.userID + "\x00" + key.digest))
	lockID := int64(binary.BigEndian.Uint64(lockHash[:]))
	var locked bool
	err := tx.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock($1)`, lockID).Scan(&locked)
	return locked, err
}

func (key apiRequestKey) lookup(ctx context.Context, db rowQuerier) (id, fingerprint string, err error) {
	err = db.QueryRowContext(ctx, `SELECT request_id, fingerprint FROM api_request_keys
		WHERE user_id = $1 AND key_sha256 = $2`, key.userID, key.digest).Scan(&id, &fingerprint)
	return id, fingerprint, err
}

func (s *Server) replayRequest(ctx context.Context, a actor, key apiRequestKey, id, fingerprint string) (Request, error) {
	if fingerprint != key.fingerprint {
		return Request{}, fail(http.StatusUnprocessableEntity, "idempotency_key_reused",
			"This Idempotency-Key was already used with a different request body or matter. Use a new key.")
	}
	return s.GetRequest(ctx, a, id)
}

func (s *Server) checkRequestKeyAfterCommitError(ctx context.Context, key *apiRequestKey) error {
	if key == nil {
		return errors.New("request has no retry key")
	}
	tx, err := s.c.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// A missing row only settles the outcome once the original transaction has released the key.
	locked, err := key.tryLock(ctx, tx)
	if err != nil {
		return err
	}
	if !locked {
		return errors.New("retry key is still locked")
	}
	_, _, err = key.lookup(ctx, tx)
	return err
}

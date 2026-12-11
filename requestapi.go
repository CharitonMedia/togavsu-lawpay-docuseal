package lawpaydocuseal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash/fnv"
	"io"
	"net/http"
	"time"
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

		// For file uploads (DOCX or PDF), take a per-key lock before reading the file
		// so concurrent calls with the same key don't both convert the same DOCX.
		// The lock is held through the replay check, file conversion, and key insert.
		if in.FileID != "" {
			lockKey := advisoryLockKey(requestKey.userID, requestKey.digest)
			g, found, err := s.withAdvisoryLockResult(ctx, lockKey, func(ctx context.Context) (Request, bool, error) {
				return s.replayRequest(ctx, v, requestKey)
			})
			if err != nil {
				return zero, nil, err
			}
			if found {
				return http.StatusCreated, g, nil
			}
			in.requestKey = &requestKey
			g, err = s.SendRequest(ctx, v.actor(), in)
			if !errors.Is(err, errKeyTaken) {
				return http.StatusCreated, g, err
			}
			// Key was taken by a concurrent call; replay under the lock.
			g, found, err = s.withAdvisoryLockResult(ctx, lockKey, func(ctx context.Context) (Request, bool, error) {
				return s.replayRequest(ctx, v, requestKey)
			})
			if !found && err == nil {
				return zero, nil, fail(http.StatusConflict, "request_in_progress", "Another call with this key just finished. Send the call again.")
			}
			return http.StatusCreated, g, err
		}

		// No file: replay without a lock (templates don't convert).
		g, found, err := s.replayRequest(ctx, v, requestKey)
		if found || err != nil {
			return http.StatusCreated, g, err
		}
		in.requestKey = &requestKey
		g, err = s.SendRequest(ctx, v.actor(), in)
		if !errors.Is(err, errKeyTaken) {
			return http.StatusCreated, g, err
		}
		g, found, err = s.replayRequest(ctx, v, requestKey)
		if !found && err == nil {
			return zero, nil, fail(http.StatusConflict, "request_in_progress", "Another call with this key just finished. Send the call again.")
		}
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

func (s *Server) replayRequest(ctx context.Context, v viewer, key apiRequestKey) (Request, bool, error) {
	var fingerprint, id string
	err := s.c.DB.QueryRowContext(ctx, `SELECT fingerprint, request_id FROM api_request_keys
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
	g, err := s.GetRequest(ctx, v.actor(), id)
	// If the request is stuck in sending state past the timeout, mark it error.
	// Use sending_at if set, otherwise fall back to created_at for requests created before migration 0012.
	if err == nil && g.State == "sending" {
		var since time.Time
		if g.sendingAt != nil {
			since = *g.sendingAt
		} else {
			since = g.CreatedAt
		}
		if s.now().Sub(since) > sendTimeoutLimit {
			reason := "The send did not finish and may need checking in DocuSeal."
			// Conditional update: only mark error if still in sending state.
			res, err := s.c.DB.ExecContext(ctx, `UPDATE document_requests SET state = 'error', last_error = $2, updated_at = $3
				WHERE id = $1 AND state = 'sending'`, id, reason, s.now())
			if err != nil {
				return Request{}, false, err
			}
			n, _ := res.RowsAffected()
			if n == oneRow {
				g.State = "error"
				g.LastError = reason
			} else {
				// State changed concurrently; reload to get the current state.
				g, err = s.GetRequest(ctx, v.actor(), id)
				if err != nil {
					return Request{}, false, err
				}
			}
		}
	}
	return g, true, err
}

// withAdvisoryLockResult runs fn inside a short transaction holding pg_advisory_xact_lock
// and returns the result from fn.
func (s *Server) withAdvisoryLockResult(ctx context.Context, key int64, fn func(context.Context) (Request, bool, error)) (Request, bool, error) {
	tx, err := s.c.DB.BeginTx(ctx, nil)
	if err != nil {
		return Request{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, key); err != nil {
		return Request{}, false, err
	}
	// Use the transaction's context for the callback.
	g, found, err := fn(ctx)
	if err != nil {
		return Request{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return Request{}, false, err
	}
	return g, found, nil
}

// advisoryLockKey computes a 64-bit hash for pg_advisory_xact_lock from user id and key digest.
func advisoryLockKey(userID, digest string) int64 {
	h := fnv.New64a()
	h.Write([]byte(userID))
	h.Write([]byte{byte(zero)})
	h.Write([]byte(digest))
	return int64(h.Sum64())
}

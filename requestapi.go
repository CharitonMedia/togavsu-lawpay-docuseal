package lawpaydocuseal

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strings"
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
		key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
		body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+one))
		if err != nil {
			return 0, nil, err
		}
		if len(body) > maxBody {
			return 0, nil, fail(http.StatusRequestEntityTooLarge, "body_too_large", "The request body is too large.")
		}
		var in SendInput
		if err := decodeBody(body, &in); err != nil {
			return 0, nil, err
		}
		if in.MatterID == "" {
			in.MatterID = v.Matter()
		}
		if key == "" {
			g, err := s.SendRequest(ctx, v.actor(), in)
			return http.StatusCreated, g, err
		}
		// A replay must not hand back signing details to someone who may no longer send.
		if !v.canEdit() {
			return 0, nil, errForbidden
		}
		// The fingerprint covers the matter the request lands on, so the same bytes sent
		// from two matters don't match.
		sum := sha256.Sum256(append([]byte(in.MatterID+"\x00"), body...))
		fp := hex.EncodeToString(sum[:])
		now := s.now()
		res, err := s.c.DB.ExecContext(ctx, `INSERT INTO api_request_keys (user_id, idempotency_key, fingerprint, created_at)
			VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`, v.UserID, key, fp, now)
		if err != nil {
			return 0, nil, err
		}
		if n, _ := res.RowsAffected(); n != noRows {
			return s.sendClaimed(ctx, v, key, in)
		}
		var reqID *string
		var storedFP string
		var createdAt time.Time
		err = s.c.DB.QueryRowContext(ctx, `SELECT request_id, fingerprint, created_at FROM api_request_keys
			WHERE user_id = $1 AND idempotency_key = $2`, v.UserID, key).Scan(&reqID, &storedFP, &createdAt)
		if errors.Is(err, sql.ErrNoRows) {
			// The first call released its claim between our insert and this read.
			return 0, nil, errRequestInProgress
		}
		if err != nil {
			return 0, nil, err
		}
		if storedFP != fp {
			return 0, nil, fail(http.StatusUnprocessableEntity, "idempotency_key_reused",
				"This Idempotency-Key was already used with a different request body. Use a new key.")
		}
		if reqID != nil {
			g, err := s.GetRequest(ctx, v.actor(), *reqID)
			return http.StatusCreated, g, err
		}
		// A claim left with no request for 15 minutes is from a call that died between
		// claiming and linking; one retry may take it over.
		if now.Sub(createdAt) > 15*minute {
			res, err := s.c.DB.ExecContext(ctx, `UPDATE api_request_keys SET created_at = $3
				WHERE user_id = $1 AND idempotency_key = $2 AND request_id IS NULL AND created_at = $4`,
				v.UserID, key, now, createdAt)
			if err != nil {
				return 0, nil, err
			}
			if n, _ := res.RowsAffected(); n != noRows {
				return s.sendClaimed(ctx, v, key, in)
			}
		}
		return 0, nil, errRequestInProgress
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

var errRequestInProgress = fail(http.StatusConflict, "request_in_progress",
	"This request is still going out. Check the signature requests in a moment.")

// sendClaimed sends a request whose Idempotency-Key this call holds. A failure before
// the signers' links go out releases the key so a retry can send; a later failure ties
// the key to the request, so a retry gets that request back and nothing is sent twice.
func (s *Server) sendClaimed(ctx context.Context, v viewer, key string, in SendInput) (int, any, error) {
	bg := context.WithoutCancel(ctx)
	g, err := s.SendRequest(ctx, v.actor(), in)
	id := g.ID
	if err != nil {
		late, ok := IsSendLateError(err)
		if !ok {
			_, _ = s.c.DB.ExecContext(bg, `DELETE FROM api_request_keys WHERE user_id = $1 AND idempotency_key = $2 AND request_id IS NULL`, v.UserID, key)
			return 0, nil, err
		}
		id = late
	}
	if _, lerr := s.c.DB.ExecContext(bg, `UPDATE api_request_keys SET request_id = $3 WHERE user_id = $1 AND idempotency_key = $2`,
		v.UserID, key, id); lerr != nil {
		s.c.Logf("lawpay-docuseal: send API key %s not linked to request %s: %v", key, id, lerr)
		if err == nil {
			err = lerr
		}
	}
	if err != nil {
		return 0, nil, err
	}
	return http.StatusCreated, g, nil
}

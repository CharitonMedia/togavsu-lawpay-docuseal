package lawpaydocuseal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"strings"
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
		var in SendInput
		var bodyHash string
		if key == "" {
			if err := decode(r, &in); err != nil {
				return 0, nil, err
			}
		} else {
			body, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
			if err != nil {
				return 0, nil, err
			}
			sum := sha256.Sum256(body)
			bodyHash = hex.EncodeToString(sum[:])
			if err := decodeBody(body, &in); err != nil {
				return 0, nil, err
			}
		}
		if in.MatterID == "" {
			in.MatterID = v.Matter()
		}
		if key == "" {
			g, err := s.SendRequest(ctx, v.actor(), in)
			return http.StatusCreated, g, err
		}
		res, err := s.c.DB.ExecContext(ctx, `INSERT INTO form_sends (idempotency_key, user_id, body_sha256, created_at)
			VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`, key, v.UserID, bodyHash, s.now())
		if err != nil {
			return 0, nil, err
		}
		if n, _ := res.RowsAffected(); n == noRows {
			var id, user, storedHash *string
			if err := s.c.DB.QueryRowContext(ctx, `SELECT request_id, user_id, body_sha256 FROM form_sends WHERE idempotency_key = $1`,
				key).Scan(&id, &user, &storedHash); err != nil {
				return 0, nil, err
			}
			if user == nil || *user != v.UserID {
				return 0, nil, errNotFound
			}
			if storedHash == nil || *storedHash != bodyHash {
				return 0, nil, fail(http.StatusUnprocessableEntity, "idempotency_key_reused",
					"This Idempotency-Key was already used with a different request body. Use a new key.")
			}
			if id == nil {
				return 0, nil, fail(http.StatusConflict, "request_in_progress",
					"This request is still going out. Check the signature requests in a moment.")
			}
			g, err := s.GetRequest(ctx, v.actor(), *id)
			return http.StatusCreated, g, err
		}
		g, err := s.SendRequest(ctx, v.actor(), in)
		if err != nil {
			_, _ = s.c.DB.ExecContext(context.WithoutCancel(ctx), `DELETE FROM form_sends WHERE idempotency_key = $1 AND request_id IS NULL`, key)
			return 0, nil, err
		}
		if _, err := s.c.DB.ExecContext(context.WithoutCancel(ctx), `UPDATE form_sends SET request_id = $2 WHERE idempotency_key = $1`, key, g.ID); err != nil {
			s.c.Logf("lawpay-docuseal: send API key not linked: %v", err)
		}
		return http.StatusCreated, g, nil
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

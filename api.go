package lawpaydocuseal

import (
	"context"
	_ "embed"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
)

//go:embed web/openapi.json
var openapiJSON []byte

// OpenAPI returns the module's own API description (served at /m/lawpay-docuseal/api/openapi.json).
func OpenAPI() []byte { return openapiJSON }

func decode(r *http.Request, v any) error {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		return err
	}
	return decodeBody(body, v)
}

func decodeBody(body []byte, v any) error {
	if len(body) == 0 {
		return nil
	}
	if err := json.Unmarshal(body, v); err != nil {
		return fail(http.StatusBadRequest, "bad_request", "The request body isn't valid JSON.")
	}
	return nil
}

// apiFunc is one agent API operation: the verified viewer and the request.
type apiFunc func(ctx context.Context, v viewer, r *http.Request) (int, any, error)

func (s *Server) api(f apiFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		v, err := s.viewer(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		status, out, err := f(r.Context(), v, r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		if out == nil {
			w.WriteHeader(status)
			return
		}
		writeJSON(w, status, out)
	}
}

func (s *Server) apiRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /api/openapi.json", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(openapiJSON)
	})
	m.HandleFunc("GET /api/exceptions", s.api(func(ctx context.Context, v viewer, r *http.Request) (int, any, error) {
		es, err := s.Exceptions(ctx, v, r.URL.Query().Get("kind"), r.URL.Query().Get("status"))
		return http.StatusOK, map[string]any{"data": es}, err
	}))
	m.HandleFunc("POST /api/exceptions/{id}/resolve", s.api(func(ctx context.Context, v viewer, r *http.Request) (int, any, error) {
		var req struct {
			Note string `json:"note"`
		}
		if err := decode(r, &req); err != nil {
			return 0, nil, err
		}
		return http.StatusNoContent, nil, s.Resolve(ctx, v, r.PathValue("id"), req.Note)
	}))
	m.HandleFunc("GET /api/agreements", s.api(func(ctx context.Context, v viewer, r *http.Request) (int, any, error) {
		gs, err := s.Agreements(ctx, v, r.URL.Query().Get("matter_id"), r.URL.Query().Get("state"))
		return http.StatusOK, map[string]any{"data": gs}, err
	}))
	m.HandleFunc("POST /api/agreements", s.api(func(ctx context.Context, v viewer, r *http.Request) (int, any, error) {
		var req AgreementRequest
		if err := decode(r, &req); err != nil {
			return 0, nil, err
		}
		a, err := s.SaveDraft(ctx, v, req)
		return http.StatusOK, a, err
	}))
	m.HandleFunc("POST /api/agreements/{id}/send", s.api(func(ctx context.Context, v viewer, r *http.Request) (int, any, error) {
		g, err := s.Send(ctx, v, r.PathValue("id"))
		return http.StatusOK, g, err
	}))
	m.HandleFunc("GET /api/signings/{id}", s.api(func(ctx context.Context, v viewer, r *http.Request) (int, any, error) {
		if !v.staff() {
			return 0, nil, errNotFound
		}
		g, found, err := s.signingBy(ctx, "id", r.PathValue("id"))
		if err == nil && (!found || !s.canSee(ctx, v, g.MatterID)) {
			err = errNotFound
		}
		return http.StatusOK, g, err
	}))
	m.HandleFunc("POST /api/signings/{id}/resend", s.api(func(ctx context.Context, v viewer, r *http.Request) (int, any, error) {
		g, err := s.Resend(ctx, v, r.PathValue("id"))
		return http.StatusOK, g, err
	}))
	m.HandleFunc("POST /api/signings/{id}/void", s.api(func(ctx context.Context, v viewer, r *http.Request) (int, any, error) {
		var req struct {
			Reason string `json:"reason"`
		}
		if err := decode(r, &req); err != nil {
			return 0, nil, err
		}
		g, err := s.Void(ctx, v, r.PathValue("id"), req.Reason)
		return http.StatusOK, g, err
	}))
	m.HandleFunc("GET /api/widgets/awaiting-signature", s.api(func(ctx context.Context, v viewer, r *http.Request) (int, any, error) {
		n, err := s.AwaitingCount(ctx, v)
		return http.StatusOK, map[string]any{"counts": n, "total": n["sent"] + n["client_signed"]}, err
	}))
	m.HandleFunc("GET /api/setup", s.api(func(ctx context.Context, v viewer, r *http.Request) (int, any, error) {
		st, err := s.Setup(ctx, v)
		return http.StatusOK, st, err
	}))
	m.HandleFunc("POST /api/setup/test", s.api(func(ctx context.Context, v viewer, r *http.Request) (int, any, error) {
		res, err := s.TestConnection(ctx, v)
		return http.StatusOK, res, err
	}))
}

// Agreements lists signings (with their agreements) the viewer can see.
func (s *Server) Agreements(ctx context.Context, v viewer, matter, state string) ([]Signing, error) {
	if !v.staff() {
		return nil, errNotFound
	}
	where, args := `true`, []any{}
	if matter != "" {
		where, args = `matter_id = $1`, append(args, matter)
	}
	if state != "" {
		args = append(args, state)
		where += ` AND state = $` + strconv.Itoa(len(args))
	}
	gs, err := s.signings(ctx, where, args...)
	if err != nil {
		return nil, err
	}
	vis := s.visible(v)
	out := []Signing{}
	for _, g := range gs {
		if vis.ok(ctx, g.MatterID) {
			out = append(out, g)
		}
	}
	return out, nil
}

// SetupStatus is what the DocuSeal setup tab shows: whether every DocuSeal setting is
// filled, the DocuSeal address, where an admin changes the settings, and the webhook
// address and header to enter in DocuSeal. It holds no secret.
type SetupStatus struct {
	DocuSeal      string `json:"docuseal"`
	DocuSealBase  string `json:"docuseal_base_url"`
	SettingsLink  string `json:"settings_link"`
	WebhookPath   string `json:"webhook_path"`
	WebhookHeader string `json:"webhook_header"`
}

// webhookPath is the DocuSeal webhook address under the firm's Togavsu address.
const webhookPath = "/hooks/" + ID + "/docuseal"

// Setup reads the setup tab's status without calling DocuSeal. Admins only.
func (s *Server) Setup(ctx context.Context, v viewer) (SetupStatus, error) {
	if !v.Has("admin") {
		return SetupStatus{}, errForbidden
	}
	st, err := s.settings(ctx)
	if err != nil {
		return SetupStatus{}, err
	}
	return SetupStatus{DocuSeal: map[bool]string{true: "set", false: "not set up"}[st.DocuSealReady()], DocuSealBase: st.DocuSealBase,
		SettingsLink: settingsLink, WebhookPath: webhookPath, WebhookHeader: "X-Webhook-Token"}, nil
}

// TestResult is the setup tab's connection check.
type TestResult struct {
	DocuSeal string `json:"docuseal"`
}

// TestConnection checks that DocuSeal reads the fee agreement template with the settings.
// Admins only.
func (s *Server) TestConnection(ctx context.Context, v viewer) (TestResult, error) {
	if !v.Has("admin") {
		return TestResult{}, errForbidden
	}
	st, err := s.settings(ctx)
	if err != nil {
		return TestResult{}, err
	}
	res := TestResult{DocuSeal: "not set up"}
	if st.DocuSealReady() {
		if err := s.docuseal(st).Template(ctx, st.TemplateID); err == nil {
			res.DocuSeal = "ok"
		} else {
			res.DocuSeal = "failed: " + docusealMessage(err)
		}
	}
	return res, nil
}

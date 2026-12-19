package lawpaydocuseal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/CharitonMedia/togavsu/pkg/modulekit"
)

// Agent endpoints for screen layouts. Each setup bar and Customize button on a DocuSeal
// signing screen has a JSON twin under /api/screen-layouts/{page}, so an agent can read
// and change a person's arrangement of a screen the way the person does. (They live
// under screen-layouts because /api/layouts/{file_id} is a file's signature fields.)
// The calls go to the core as the viewer the context token names; the core keeps the
// layouts and decides who may set a role's starting layout. The answer is the core's
// JSON as it came back.

// screenPanelOps are the panel changes the Customize buttons make.
var screenPanelOps = map[string]bool{modulekit.PanelHide: true, modulekit.PanelShow: true, modulekit.PanelUp: true,
	modulekit.PanelDown: true, modulekit.PanelSide: true, modulekit.PanelMain: true}

// screenLayoutBody is every field a layout call may carry; each call reads the ones it
// needs.
type screenLayoutBody struct {
	Past    string `json:"past"`
	Name    string `json:"name"`
	Default bool   `json:"default"`
	SetupID string `json:"setup_id"`
	Role    string `json:"role"`
}

// screenLayoutCall is one layout endpoint's call to the core.
type screenLayoutCall func(ctx context.Context, lc modulekit.LayoutClient, r *http.Request, tok, page string, b screenLayoutBody) error

// screenLayoutRoutes mounts the layout endpoints.
func (s *Server) screenLayoutRoutes(m *http.ServeMux) {
	setup := func(r *http.Request) modulekit.ID { return modulekit.ID(r.PathValue("setup_id")) }
	m.HandleFunc("GET /api/screen-layouts/{page}", s.screenLayoutAPI(false, func(ctx context.Context, lc modulekit.LayoutClient, r *http.Request, tok, page string, _ screenLayoutBody) error {
		_, err := lc.Arrangement(ctx, tok, page)
		return err
	}))
	m.HandleFunc("POST /api/screen-layouts/{page}/panels/{panel}/{op}", s.screenLayoutAPI(true, func(ctx context.Context, lc modulekit.LayoutClient, r *http.Request, tok, page string, b screenLayoutBody) error {
		if !screenPanelOps[r.PathValue("op")] {
			return errNotFound
		}
		_, err := lc.PanelOp(ctx, tok, page, r.PathValue("panel"), r.PathValue("op"), b.Past)
		return err
	}))
	m.HandleFunc("POST /api/screen-layouts/{page}/setups", s.screenLayoutAPI(true, func(ctx context.Context, lc modulekit.LayoutClient, r *http.Request, tok, page string, b screenLayoutBody) error {
		_, err := lc.SaveSetup(ctx, tok, page, strings.TrimSpace(b.Name), b.Default)
		return err
	}))
	m.HandleFunc("POST /api/screen-layouts/{page}/setups/{setup_id}/apply", s.screenLayoutAPI(true, func(ctx context.Context, lc modulekit.LayoutClient, r *http.Request, tok, page string, _ screenLayoutBody) error {
		_, err := lc.ApplySetup(ctx, tok, page, setup(r))
		return err
	}))
	m.HandleFunc("POST /api/screen-layouts/{page}/setups/{setup_id}/default", s.screenLayoutAPI(true, func(ctx context.Context, lc modulekit.LayoutClient, r *http.Request, tok, page string, _ screenLayoutBody) error {
		_, err := lc.DefaultSetup(ctx, tok, page, setup(r))
		return err
	}))
	m.HandleFunc("POST /api/screen-layouts/{page}/setups/{setup_id}/rename", s.screenLayoutAPI(true, func(ctx context.Context, lc modulekit.LayoutClient, r *http.Request, tok, page string, b screenLayoutBody) error {
		_, err := lc.RenameSetup(ctx, tok, page, strings.TrimSpace(b.Name), setup(r))
		return err
	}))
	m.HandleFunc("POST /api/screen-layouts/{page}/setups/{setup_id}/overwrite", s.screenLayoutAPI(true, func(ctx context.Context, lc modulekit.LayoutClient, r *http.Request, tok, page string, _ screenLayoutBody) error {
		_, err := lc.OverwriteSetup(ctx, tok, page, setup(r))
		return err
	}))
	m.HandleFunc("DELETE /api/screen-layouts/{page}/setups/{setup_id}", s.screenLayoutAPI(false, func(ctx context.Context, lc modulekit.LayoutClient, r *http.Request, tok, page string, _ screenLayoutBody) error {
		_, err := lc.DeleteSetup(ctx, tok, page, setup(r))
		return err
	}))
	m.HandleFunc("POST /api/screen-layouts/{page}/reset", s.screenLayoutAPI(true, func(ctx context.Context, lc modulekit.LayoutClient, r *http.Request, tok, page string, b screenLayoutBody) error {
		_, err := lc.Reset(ctx, tok, page, modulekit.ID(b.SetupID))
		return err
	}))
	m.HandleFunc("POST /api/screen-layouts/{page}/role-layout", s.screenLayoutAPI(true, func(ctx context.Context, lc modulekit.LayoutClient, r *http.Request, tok, page string, b screenLayoutBody) error {
		_, err := lc.SetRoleLayout(ctx, tok, page, b.Role)
		return err
	}))
}

// errNoCore is the answer when the module has no core address or token.
var errNoCore = fail(http.StatusBadGateway, "upstream_failed", "Something went wrong. Try again.")

// screenLayoutAPI checks the viewer and the page, reads the body when the call has one,
// makes the call through the core as the viewer, and answers the core's JSON as is.
func (s *Server) screenLayoutAPI(hasBody bool, call screenLayoutCall) http.HandlerFunc {
	h := s.api(func(ctx context.Context, v viewer, r *http.Request) (int, any, error) {
		if !v.staff() {
			return zero, nil, errNotFound
		}
		page := r.PathValue("page")
		if _, ok := declared()[page]; !ok {
			return zero, nil, errNotFound
		}
		var b screenLayoutBody
		if hasBody {
			if err := decode(r, &b); err != nil {
				return zero, nil, err
			}
		}
		if s.c.Core == "" || s.c.Token == "" {
			return zero, nil, errNoCore
		}
		capture := &layoutCapture{idem: strings.TrimSpace(r.Header.Get("Idempotency-Key"))}
		lc := s.layoutClient()
		lc.HTTP = capture.client(s.c.HTTP)
		ctx, cancel := context.WithTimeout(ctx, layoutLookupWait)
		defer cancel()
		if err := call(ctx, lc, r, v.Token, page, b); err != nil {
			return zero, nil, layoutProblem(err, capture)
		}
		return http.StatusOK, json.RawMessage(capture.body), nil
	})
	return func(w http.ResponseWriter, r *http.Request) {
		// With no core address or module token the viewer can't be checked either, so
		// the caller hears that the core is unavailable, not that their token is bad.
		if s.c.Core == "" || s.c.Token == "" {
			s.writeErr(w, errNoCore)
			return
		}
		h(w, r)
	}
}

// layoutCapture keeps the core's answer as it came back, so the endpoint can answer it
// unchanged (a token with only layouts:write gets {"acknowledged": true}) and show the
// core's message when it refuses. It also passes the caller's Idempotency-Key on to the
// core, which replays a repeated layout write instead of making it twice.
type layoutCapture struct {
	base   http.RoundTripper
	idem   string
	status int
	body   []byte
}

func (c *layoutCapture) client(hc *http.Client) *http.Client {
	out := &http.Client{}
	if hc != nil {
		*out = *hc
	}
	c.base = out.Transport
	if c.base == nil {
		c.base = http.DefaultTransport
	}
	out.Transport = c
	return out
}

func (c *layoutCapture) RoundTrip(req *http.Request) (*http.Response, error) {
	if c.idem != "" && req.Method != http.MethodGet && req.Method != http.MethodHead {
		req = req.Clone(req.Context())
		req.Header.Set("Idempotency-Key", c.idem)
	}
	res, err := c.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if err != nil {
		return nil, err
	}
	c.status, c.body = res.StatusCode, raw
	res.Body = io.NopCloser(bytes.NewReader(raw))
	return res, nil
}

// layoutProblem turns a refused layout call into the module's error shape, keeping the
// core's message, which is written for the person.
func layoutProblem(err error, c *layoutCapture) error {
	var ae *appError
	if errors.As(err, &ae) {
		return ae
	}
	if c.status == zero {
		return err
	}
	var problem struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(c.body, &problem)
	msg := strings.TrimSpace(problem.Message)
	pick := func(fallback string) string {
		if msg != "" {
			return msg
		}
		return fallback
	}
	switch code := modulekit.Code(err); code {
	case "validation", "validation_failed":
		return invalidInput("validation_failed", pick("Check the layout change and try again."))
	case "forbidden", "scope_denied":
		return fail(http.StatusForbidden, code, pick("You can't do that."))
	case "not_found":
		return fail(http.StatusNotFound, "not_found", pick("Not found."))
	case "layout_limit":
		return fail(http.StatusConflict, "layout_limit", pick("You have saved as many setups of this screen as you can. Delete one first."))
	case "conflict":
		return fail(http.StatusConflict, "conflict", pick("You already have a saved setup with that name. Pick another name."))
	case "idempotency_conflict":
		return fail(http.StatusConflict, "idempotency_conflict", pick("That Idempotency-Key was used for a different change. Send a new key."))
	case "unauthenticated":
		return fail(http.StatusUnauthorized, "unauthenticated", "Open this page from Togavsu.")
	default:
		if c.status >= http.StatusBadRequest && c.status < http.StatusInternalServerError && code != "" {
			return fail(c.status, code, pick("Togavsu refused the layout change."))
		}
		return err
	}
}

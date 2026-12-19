package lawpaydocuseal

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// screenLayoutCore is a fake core for the layout endpoints: it verifies the context
// token as a viewer with role, records each layout call, and answers what the test
// sets.
type screenLayoutCore struct {
	mu     sync.Mutex
	module string
	ctx    string
	role   string
	status int
	answer string
	calls  []string
	bodies []string
	keys   []string
	// verify, when set, is the status the context check answers instead of a viewer.
	verify int
}

func (f *screenLayoutCore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Path == "/api/v1/modules/"+ID+"/context-tokens/verify" && r.Header.Get("Authorization") == "Bearer "+f.module {
		w.Header().Set("Content-Type", "application/json")
		if f.verify != zero {
			w.WriteHeader(f.verify)
			_, _ = io.WriteString(w, `{"code":"refused","message":"no"}`)
			return
		}
		// The test's token is viewer u-1; any other token is someone else.
		user := "u-1"
		if tok := r.Header.Get("X-Togavsu-Context-Token"); tok != f.ctx {
			user = "u-other-" + tok
		}
		_, _ = io.WriteString(w, `{"viewer_user_id":"`+user+`","roles":["`+f.role+`"],"module":"`+ID+`"}`)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+f.module || r.Header.Get("X-Togavsu-Context-Token") != f.ctx {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"code":"unauthenticated","message":"bad token"}`)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if r.URL.Path == "/api/v1/modules/"+ID+"/context-tokens/verify" {
		_, _ = io.WriteString(w, `{"viewer_user_id":"u-1","roles":["`+f.role+`"],"module":"`+ID+`"}`)
		return
	}
	if !strings.Contains(r.URL.Path, "/layout-pages/") {
		_, _ = io.WriteString(w, `{}`)
		return
	}
	raw, _ := io.ReadAll(r.Body)
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	f.bodies = append(f.bodies, string(raw))
	f.keys = append(f.keys, r.Header.Get("Idempotency-Key"))
	w.WriteHeader(f.status)
	_, _ = io.WriteString(w, f.answer)
}

func newScreenLayoutAPI(t *testing.T) (*screenLayoutCore, http.Handler) {
	t.Helper()
	fake := &screenLayoutCore{module: "mod-" + randHex(), ctx: "ctx-" + randHex(), role: "staff", status: http.StatusOK, answer: `{"acknowledged":true}`}
	core := httptest.NewServer(fake)
	t.Cleanup(core.Close)
	return fake, New(Config{Core: core.URL, Token: fake.module, Logf: func(string, ...any) {}}).Handler()
}

func screenLayoutRequest(h http.Handler, ctx, method, path, body string) *httptest.ResponseRecorder {
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	r := httptest.NewRequest(method, path, rd)
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	r.Header.Set("X-Togavsu-Context-Token", ctx)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// Each layout endpoint calls the matching core layout API as the viewer, forwards the
// body, and answers the core's JSON unchanged.
func TestScreenLayoutAPIRoutesCallTheCore(t *testing.T) {
	fake, h := newScreenLayoutAPI(t)
	base := "/api/v1/modules/" + ID + "/layout-pages/setup"
	cases := []struct {
		method, path, body, core, coreBody string
	}{
		{"GET", "/api/screen-layouts/setup", "", "GET " + base, ""},
		{"POST", "/api/screen-layouts/setup/panels/webhook/up", `{"past":"status"}`, "POST " + base + "/panels/webhook/up", `"past":"status"`},
		{"POST", "/api/screen-layouts/setup/panels/address/hide", "", "POST " + base + "/panels/address/hide", `"past":""`},
		{"POST", "/api/screen-layouts/setup/setups", `{"name":"Mine","default":true}`, "POST " + base + "/setups", `"default":true`},
		{"POST", "/api/screen-layouts/setup/setups/s-1/apply", "", "POST " + base + "/setups/s-1/apply", ""},
		{"POST", "/api/screen-layouts/setup/setups/s-1/default", "", "POST " + base + "/setups/s-1/default", ""},
		{"POST", "/api/screen-layouts/setup/setups/s-1/rename", `{"name":"Setup view"}`, "POST " + base + "/setups/s-1/rename", `"name":"Setup view"`},
		{"POST", "/api/screen-layouts/setup/setups/s-1/overwrite", "", "POST " + base + "/setups/s-1/overwrite", ""},
		{"DELETE", "/api/screen-layouts/setup/setups/s-1", "", "DELETE " + base + "/setups/s-1", ""},
		{"POST", "/api/screen-layouts/setup/reset", `{"setup_id":"s-2"}`, "POST " + base + "/reset", `"setup_id":"s-2"`},
		{"POST", "/api/screen-layouts/setup/role-layout", `{"role":"staff"}`, "POST " + base + "/role-layout", `"role":"staff"`},
	}
	for _, c := range cases {
		fake.calls, fake.bodies = nil, nil
		w := screenLayoutRequest(h, fake.ctx, c.method, c.path, c.body)
		if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"acknowledged":true}` {
			t.Errorf("%s %s answered %d %s", c.method, c.path, w.Code, w.Body.String())
			continue
		}
		if len(fake.calls) != 1 || fake.calls[0] != c.core {
			t.Errorf("%s %s called the core with %v, want %s", c.method, c.path, fake.calls, c.core)
			continue
		}
		if !strings.Contains(fake.bodies[0], c.coreBody) {
			t.Errorf("%s %s sent %q, want it to hold %q", c.method, c.path, fake.bodies[0], c.coreBody)
		}
	}
	fake.answer = `{"page":"m.lawpay-docuseal.setup","panels":[{"id":"status","title":"Status","column":"main","hidden":false,"order":0}],"setups":[],"setup_limit":10,"can_save":true}`
	if w := screenLayoutRequest(h, fake.ctx, "GET", "/api/screen-layouts/setup", ""); strings.TrimSpace(w.Body.String()) != fake.answer {
		t.Fatalf("arrangement changed on the way: %s", w.Body.String())
	}
	// A page with a hyphen in its id reaches the core too.
	if w := screenLayoutRequest(h, fake.ctx, "GET", "/api/screen-layouts/matter-requests", ""); w.Code != http.StatusOK {
		t.Fatalf("matter-requests answered %d", w.Code)
	}
}

// The core's refusals keep their code and message in the module's error shape.
func TestScreenLayoutAPIMapsCoreErrors(t *testing.T) {
	fake, h := newScreenLayoutAPI(t)
	cases := []struct {
		status int
		code   string
		want   int
	}{
		{http.StatusUnprocessableEntity, "validation", http.StatusUnprocessableEntity},
		{http.StatusForbidden, "forbidden", http.StatusForbidden},
		{http.StatusNotFound, "not_found", http.StatusNotFound},
		{http.StatusConflict, "layout_limit", http.StatusConflict},
	}
	for _, c := range cases {
		fake.status, fake.answer = c.status, `{"code":"`+c.code+`","message":"Core says `+c.code+`."}`
		w := screenLayoutRequest(h, fake.ctx, "POST", "/api/screen-layouts/setup/setups", `{"name":"Mine"}`)
		var body struct{ Code, Message string }
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		if w.Code != c.want || body.Message != "Core says "+c.code+"." {
			t.Errorf("core %d %s: answered %d %+v", c.status, c.code, w.Code, body)
		}
		if c.code == "layout_limit" && body.Code != "layout_limit" {
			t.Errorf("layout_limit code became %q", body.Code)
		}
	}
	fake.status, fake.answer = http.StatusInternalServerError, `{"code":"internal","message":"down"}`
	if w := screenLayoutRequest(h, fake.ctx, "GET", "/api/screen-layouts/setup", ""); w.Code != http.StatusBadGateway {
		t.Errorf("a failing core answered %d", w.Code)
	}
}

// Only the pages the manifest declares, and only the six panel changes, are accepted;
// the core is not called for anything else. A client viewer gets nothing.
func TestScreenLayoutAPIUnknownPageAndOp(t *testing.T) {
	fake, h := newScreenLayoutAPI(t)
	for _, path := range []string{"/api/screen-layouts/nope", "/api/screen-layouts/m.other.page"} {
		if w := screenLayoutRequest(h, fake.ctx, "GET", path, ""); w.Code != http.StatusNotFound {
			t.Errorf("GET %s answered %d", path, w.Code)
		}
	}
	if w := screenLayoutRequest(h, fake.ctx, "POST", "/api/screen-layouts/setup/panels/status/spin", ""); w.Code != http.StatusNotFound {
		t.Errorf("unknown op answered %d", w.Code)
	}
	if w := screenLayoutRequest(h, fake.ctx, "POST", "/api/screen-layouts/setup/setups", `{"name":`); w.Code != http.StatusBadRequest {
		t.Errorf("bad JSON answered %d", w.Code)
	}
	fake.role = "client"
	if w := screenLayoutRequest(h, fake.ctx, "GET", "/api/screen-layouts/setup", ""); w.Code != http.StatusNotFound {
		t.Errorf("a client answered %d", w.Code)
	}
	if len(fake.calls) != 0 {
		t.Fatalf("the core was called: %v", fake.calls)
	}
}

// With no module token the endpoints answer the module's usual upstream error.
func TestScreenLayoutAPINoToken(t *testing.T) {
	fake, _ := newScreenLayoutAPI(t)
	core := httptest.NewServer(fake)
	defer core.Close()
	s := New(Config{Core: core.URL, Logf: func(string, ...any) {}})
	// The viewer check still reaches the core; only the layout calls need Config.Token.
	s.core.Token = fake.module
	w := screenLayoutRequest(s.Handler(), fake.ctx, "GET", "/api/screen-layouts/setup", "")
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "upstream_failed") {
		t.Fatalf("no token answered %d %s", w.Code, w.Body.String())
	}
	if len(fake.calls) != 0 {
		t.Fatalf("the core was called: %v", fake.calls)
	}
}

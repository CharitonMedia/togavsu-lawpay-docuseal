package lawpaydocuseal

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/CharitonMedia/togavsu/pkg/modulekit"
)

func setupData() data {
	return data{"Title": "DocuSeal setup", "DocuSeal": "connected", "DocuSealBase": "https://sign.example", "SettingsLink": settingsLink, "Context": layoutCtxTok, "CSRF": layoutCSRFTok}
}

func drawSetup(t *testing.T, s *Server, r *http.Request) string {
	t.Helper()
	d := setupData()
	d["Layout"] = s.layoutFor(r, "setup", d)
	var b bytes.Buffer
	if err := pages.ExecuteTemplate(&b, "setup", d); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// A core that takes the layout call and never answers must not hold the screen: past
// layoutLookupWait the screen draws in the manifest's order with no setup bar.
func TestLayoutStalledCoreFallsBackWithinTheWait(t *testing.T) {
	release := make(chan struct{})
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer core.Close()
	defer close(release)
	s := New(Config{Core: core.URL, Token: layoutModTok, Logf: func(string, ...any) {}})
	start := time.Now()
	body := drawSetup(t, s, httptest.NewRequest(http.MethodGet, "/tab/setup?context="+layoutCtxTok, nil))
	if took := time.Since(start); took > layoutLookupWait+two*second {
		t.Fatalf("screen took %s with a stalled core; the wait is %s", took, layoutLookupWait)
	}
	if got := drawnPanels(body); got != "status address webhook" || strings.Contains(body, "page-setups") {
		t.Fatalf("fallback %q: setup bar %v", got, strings.Contains(body, "page-setups"))
	}
}

// When every shown panel sits in the side column, the main column is still drawn
// (empty), so the side panels stay in the side column.
func TestLayoutSidePanelsStayInTheSideColumn(t *testing.T) {
	a := declaredArrangement("setup")
	for i := range a.Panels {
		a.Panels[i].Side, a.Panels[i].Column = true, "side"
	}
	a.Panels[zero].Hidden = true
	d := setupData()
	d["Layout"] = &screenLayout{v: modulekit.LayoutView{Page: "setup", Arrangement: a}}
	html, err := drawPanels(d, "setup", "", false)
	if err != nil {
		t.Fatal(err)
	}
	out := string(html)
	if !strings.Contains(out, `<div class="matter-main"></div><div class="matter-side"><section class="card panel" id="panel-address">`) {
		t.Fatalf("side panels left their column: drew %q", drawnPanels(out))
	}
}

// The layout read and the layout forms always use the verified viewer's token: a screen
// whose address carries another token than the header the module verified still asks
// the core as the verified viewer, and its forms carry that token.
func TestLayoutUsesTheVerifiedToken(t *testing.T) {
	fc := &fakeLayoutCore{order: []string{"status", "address", "webhook"}, hidden: map[string]bool{}}
	core := httptest.NewServer(fc)
	defer core.Close()
	s := New(Config{Core: core.URL, Token: layoutModTok, Logf: func(string, ...any) {}})
	other := "ctx-" + randHex()
	r := httptest.NewRequest(http.MethodGet, "/tab/setup?edit=1&context="+other, nil)
	r.Header.Set("X-Togavsu-Context-Token", layoutCtxTok)
	body := drawSetup(t, s, r)
	if !strings.Contains(body, `class="page-setups"`) {
		t.Fatal("the layout was not read as the verified viewer: no setup bar")
	}
	if strings.Contains(body, other) || !strings.Contains(body, `name="context" value="`+layoutCtxTok+`"`) {
		t.Fatal("the layout forms carry a token other than the verified one")
	}
	// Header only: the forms and their return address get the verified token.
	r = httptest.NewRequest(http.MethodGet, "/tab/setup?edit=1", nil)
	r.Header.Set("X-Togavsu-Context-Token", layoutCtxTok)
	body = drawSetup(t, s, r)
	if !strings.Contains(body, `name="back" value="/m/lawpay-docuseal/tab/setup?context=`+layoutCtxTok+`"`) {
		t.Fatal("header-only screen lacks the verified token in its forms")
	}
}

// The layout forms refuse a request whose header or address names another person than
// the form's token, and refuse a token the core does not accept.
func TestLayoutFormsRefuseAnotherViewer(t *testing.T) {
	fake, h := newScreenLayoutAPI(t)
	other := "ctx-" + randHex()
	post := func(query, header string) int {
		form := url.Values{"context": {fake.ctx}, "page": {"setup"}, "back": {"/m/lawpay-docuseal/tab/setup"}, "panel": {"status"}, "op": {"hide"}}
		r := httptest.NewRequest(http.MethodPost, "/layout/panel"+query, strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if header != "" {
			r.Header.Set("X-Togavsu-Context-Token", header)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if got := post("?context="+other, ""); got != http.StatusForbidden {
		t.Errorf("another viewer's token on the address answered %d", got)
	}
	if got := post("", other); got != http.StatusForbidden {
		t.Errorf("another viewer's token in the header answered %d", got)
	}
	if len(fake.calls) != zero {
		t.Fatalf("the core changed a layout for a refused form: %v", fake.calls)
	}
	if got := post("", fake.ctx); got != http.StatusSeeOther {
		t.Errorf("the same token in the header answered %d", got)
	}
	fake.verify = http.StatusUnauthorized
	if got := post("", ""); got != http.StatusUnauthorized {
		t.Errorf("a refused token answered %d", got)
	}
}

// The caller's Idempotency-Key reaches the core on every layout write, none goes on a
// read, and openapi.json lists the header on each write.
func TestScreenLayoutAPIForwardsIdempotencyKey(t *testing.T) {
	fake, h := newScreenLayoutAPI(t)
	key := randHex()
	r := httptest.NewRequest(http.MethodPost, "/api/screen-layouts/setup/panels/status/down", strings.NewReader(`{"past":"address"}`))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Togavsu-Context-Token", fake.ctx)
	r.Header.Set("Idempotency-Key", key)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK || len(fake.keys) != one || fake.keys[zero] != key {
		t.Fatalf("answered %d, core saw keys %v", w.Code, fake.keys)
	}
	fake.keys = nil
	screenLayoutRequest(h, fake.ctx, "GET", "/api/screen-layouts/setup", "")
	if len(fake.keys) != one || fake.keys[zero] != "" {
		t.Fatalf("a read sent keys %v", fake.keys)
	}
	raw, err := os.ReadFile("web/openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Paths map[string]map[string]json.RawMessage
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	for path, ops := range doc.Paths {
		if !strings.HasPrefix(path, "/api/screen-layouts/") {
			continue
		}
		for method, raw := range ops {
			if method == "parameters" {
				continue
			}
			var op struct {
				Parameters []struct {
					Name, In string
					Required bool
				}
			}
			if err := json.Unmarshal(raw, &op); err != nil {
				t.Fatal(err)
			}
			has := false
			for _, p := range op.Parameters {
				if p.Name == "Idempotency-Key" && p.In == "header" && !p.Required {
					has = true
				}
			}
			if has != (method != "get") {
				t.Errorf("%s %s lists Idempotency-Key: %v", method, path, has)
			}
		}
	}
}

// conflict, idempotency_conflict and scope_denied keep their codes, and a context check
// the core could not answer is the module's core-unavailable error, not a sign-in error.
func TestScreenLayoutAPIMapsMoreCoreErrors(t *testing.T) {
	fake, h := newScreenLayoutAPI(t)
	for _, c := range []struct {
		status int
		code   string
		want   int
	}{
		{http.StatusConflict, "conflict", http.StatusConflict},
		{http.StatusConflict, "idempotency_conflict", http.StatusConflict},
		{http.StatusForbidden, "scope_denied", http.StatusForbidden},
	} {
		fake.status, fake.answer = c.status, `{"code":"`+c.code+`","message":"Core says `+c.code+`."}`
		w := screenLayoutRequest(h, fake.ctx, "POST", "/api/screen-layouts/setup/setups/s-1/rename", `{"name":"Morning"}`)
		var body struct{ Code, Message string }
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		if w.Code != c.want || body.Code != c.code || body.Message != "Core says "+c.code+"." {
			t.Errorf("core %s: answered %d %+v", c.code, w.Code, body)
		}
	}
	fake.status, fake.answer = http.StatusOK, `{"acknowledged":true}`
	fake.verify = http.StatusServiceUnavailable
	if w := screenLayoutRequest(h, fake.ctx, "GET", "/api/screen-layouts/setup", ""); w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "upstream_failed") {
		t.Errorf("a failing context check answered %d %s", w.Code, w.Body.String())
	}
	fake.verify = http.StatusUnauthorized
	if w := screenLayoutRequest(h, fake.ctx, "GET", "/api/screen-layouts/setup", ""); w.Code != http.StatusUnauthorized {
		t.Errorf("a refused token answered %d", w.Code)
	}
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	offline := New(Config{Core: gone.URL, Token: fake.module, Logf: func(string, ...any) {}}).Handler()
	if w := screenLayoutRequest(offline, fake.ctx, "GET", "/api/screen-layouts/setup", ""); w.Code != http.StatusBadGateway {
		t.Errorf("an unreachable core answered %d", w.Code)
	}
}

// The core stylesheet's .page rule pads the core's page area. The placement screen's
// pages use that class too, so their rule takes the padding off: the page image fills
// the box that place.js measures, and fields save where they are drawn.
func TestPlacementPagesHaveNoCorePadding(t *testing.T) {
	raw, err := os.ReadFile("web/screens.html")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	i := strings.Index(src, "#pages .page{")
	if i < zero {
		t.Fatal("no placement page rule")
	}
	rule := src[i : i+strings.Index(src[i:], "}")]
	for _, want := range []string{"padding:0", "grid-area:auto", "box-sizing:content-box"} {
		if !strings.Contains(rule, want) {
			t.Errorf("placement page rule lacks %s: %s", want, rule)
		}
	}
}

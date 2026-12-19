package lawpaydocuseal

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/CharitonMedia/togavsu/pkg/modulekit"
)

// screenOf is the page template prefix a layout page's panel bodies use.
var screenOf = map[string]string{"agreements": "agreements", "setup": "setup", "requests": "requests", "matter-requests": "requests",
	"request": "request", "templates": "templates", "template": "template", "fee-agreement": "panel", "send": "send", "place": "place"}

// Fake module, context and CSRF tokens for the layout tests, made at runtime.
var (
	layoutModTok  = "mod-" + randHex()
	layoutCtxTok  = "ctx-" + randHex()
	layoutCSRFTok = "csrf-" + randHex()
)

var panelRe = regexp.MustCompile(`<section class="card panel" id="panel-([a-z-]+)"`)

// sanitizedPath is an address without its query, for failure messages: the query
// carries the context token.
func sanitizedPath(raw string) string {
	if u, err := url.Parse(raw); err == nil {
		return u.Path
	}
	return "(unreadable address)"
}

// drawnPanels lists the panel ids a page draws, in order.
func drawnPanels(body string) string {
	var ids []string
	for _, m := range panelRe.FindAllStringSubmatch(body, -1) {
		ids = append(ids, m[1])
	}
	return strings.Join(ids, " ")
}

// Every layout page the manifest declares is a screen the module draws, and every
// panel has a body template, so no panel can come out empty.
func TestLayoutPagesHaveScreens(t *testing.T) {
	pagesSeen := map[string]bool{}
	for _, spec := range screenSpecs {
		for _, d := range []data{{}, {"OnMatter": true}} {
			pagesSeen[spec.page(d)] = true
		}
	}
	if len(declared()) != len(screenOf) {
		t.Fatalf("manifest pages %d, screens %d", len(declared()), len(screenOf))
	}
	for id, p := range declared() {
		screen, ok := screenOf[id]
		if !ok || !pagesSeen[id] {
			t.Fatalf("layout page %s has no screen", id)
		}
		if len(p.Panels) < two {
			t.Errorf("layout page %s has fewer than two panels", id)
		}
		for _, panel := range p.Panels {
			if pages.Lookup(screen+"."+panel.ID) == nil {
				t.Errorf("panel %s of %s has no template %s.%s", panel.ID, id, screen, panel.ID)
			}
		}
	}
}

// With no core to ask (or no token) a screen draws its panels in the manifest's order,
// with no setup bar.
func TestLayoutFallbackDrawsDeclaredOrder(t *testing.T) {
	for _, s := range []*Server{
		New(Config{Logf: func(string, ...any) {}}),
		New(Config{Core: "http://127.0.0.1:1", Token: layoutModTok, Logf: func(string, ...any) {}}),
	} {
		r := httptest.NewRequest(http.MethodGet, "/tab/setup?context="+layoutCtxTok, nil)
		d := data{"Title": "DocuSeal setup", "DocuSeal": "connected", "DocuSealBase": "https://sign.example", "SettingsLink": settingsLink, "Context": layoutCtxTok}
		d["Layout"] = s.layoutFor(r, "setup", d)
		var b bytes.Buffer
		if err := pages.ExecuteTemplate(&b, "setup", d); err != nil {
			t.Fatal(err)
		}
		if got := drawnPanels(b.String()); got != "status address webhook" {
			t.Fatalf("fallback order %q", got)
		}
		if strings.Contains(b.String(), "page-setups") || !strings.Contains(b.String(), "Test connection") {
			t.Fatalf("fallback screen: setup bar %v, test button %v", strings.Contains(b.String(), "page-setups"), strings.Contains(b.String(), "Test connection"))
		}
	}
}

// fakeLayoutCore keeps one viewer's panel order for the setup page, as the core does.
type fakeLayoutCore struct {
	mu     sync.Mutex
	order  []string
	hidden map[string]bool
}

func (f *fakeLayoutCore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	base := "/api/v1/modules/" + ID + "/layout-pages/setup"
	if r.URL.Path == "/api/v1/modules/"+ID+"/context-tokens/verify" && r.Header.Get("Authorization") == "Bearer "+layoutModTok && r.Header.Get("X-Togavsu-Context-Token") == layoutCtxTok {
		// The layout forms check the viewer before the change, as the screens do.
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"viewer_user_id":"u-1","roles":["staff"],"module":"` + ID + `"}`))
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+layoutModTok || r.Header.Get("X-Togavsu-Context-Token") != layoutCtxTok {
		http.Error(w, `{"code":"forbidden"}`, http.StatusForbidden)
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == base:
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, base+"/panels/"):
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, base+"/panels/"), "/")
		raw, _ := io.ReadAll(r.Body)
		var in struct{ Past string }
		_ = json.Unmarshal(raw, &in)
		panel, op := parts[zero], parts[one]
		switch op {
		case modulekit.PanelHide:
			f.hidden[panel] = true
		case modulekit.PanelUp:
			var out []string
			for _, id := range f.order {
				if id == panel {
					continue
				}
				if id == in.Past {
					out = append(out, panel)
				}
				out = append(out, id)
			}
			f.order = out
		}
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"code":"not_found","message":"no such page"}`))
		return
	}
	a := modulekit.LayoutArrangement{Page: modulekit.LayoutPageID(ID, "setup"), Title: "DocuSeal setup", SetupLimit: ten, CanSave: true,
		Options: []modulekit.LayoutSetup{{ID: modulekit.LayoutStandard, Name: "Standard layout"}}}
	for i, id := range f.order {
		a.Panels = append(a.Panels, modulekit.LayoutPanel{ID: id, Title: id, Column: "main", Hidden: f.hidden[id], Order: i})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(a)
}

// A Customize button posts to the module's layout handler, which asks the core as the
// viewer; the screen then draws the core's new order with the setup bar.
func TestLayoutPanelOpRoundTrip(t *testing.T) {
	fc := &fakeLayoutCore{order: []string{"status", "address", "webhook"}, hidden: map[string]bool{}}
	core := httptest.NewServer(fc)
	defer core.Close()
	s := New(Config{Core: core.URL, Token: layoutModTok, Logf: func(string, ...any) {}})
	draw := func(query string) string {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/tab/setup?"+query, nil)
		r.Header.Set("X-Togavsu-Context-Token", layoutCtxTok)
		r.Header.Set(modulekit.FrameSessionCSRFHeader, layoutCSRFTok)
		d := data{"Title": "DocuSeal setup", "DocuSeal": "connected", "SettingsLink": settingsLink, "Context": layoutCtxTok, "CSRF": layoutCSRFTok}
		d["Layout"] = s.layoutFor(r, "setup", d)
		var b bytes.Buffer
		if err := pages.ExecuteTemplate(&b, "setup", d); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	body := draw("")
	if got := drawnPanels(body); got != "status address webhook" || !strings.Contains(body, `class="page-setups"`) ||
		!strings.Contains(body, `href="`+modulekit.CoreStylesheet+`"`) || strings.Contains(body, "Move up") {
		t.Fatalf("standard screen %q: setup bar %v, stylesheet %v, buttons %v", got, strings.Contains(body, `class="page-setups"`), strings.Contains(body, modulekit.CoreStylesheet), strings.Contains(body, "Move up"))
	}
	body = draw("edit=1")
	if !strings.Contains(body, `aria-label="Move up: address"`) || !strings.Contains(body, `name="csrf" value="`+layoutCSRFTok+`"`) ||
		!strings.Contains(body, `action="/m/lawpay-docuseal/layout/panel"`) || !strings.Contains(body, `id="hidden-panels"`) {
		t.Fatalf("customize screen: move %v, csrf %v, action %v, hidden list %v", strings.Contains(body, `aria-label="Move up: address"`), strings.Contains(body, `name="csrf" value="`+layoutCSRFTok+`"`), strings.Contains(body, `action="/m/lawpay-docuseal/layout/panel"`), strings.Contains(body, `id="hidden-panels"`))
	}

	post := func(form url.Values) *httptest.ResponseRecorder {
		t.Helper()
		form.Set("context", layoutCtxTok)
		form.Set("page", "setup")
		form.Set("back", "/m/lawpay-docuseal/tab/setup?context="+layoutCtxTok)
		r := httptest.NewRequest(http.MethodPost, "/layout/panel", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w
	}
	w := post(url.Values{"panel": {"webhook"}, "op": {"up"}, "past": {"status"}, "edit": {"1"}})
	if loc := w.Header().Get("Location"); w.Code != http.StatusSeeOther || !strings.HasPrefix(loc, "/m/lawpay-docuseal/tab/setup?") || !strings.Contains(loc, "edit=1") {
		t.Fatalf("move: %d to %s, edit kept %v", w.Code, sanitizedPath(loc), strings.Contains(loc, "edit=1"))
	}
	if got := drawnPanels(draw("")); got != "webhook status address" {
		t.Fatalf("after move %q", got)
	}
	post(url.Values{"panel": {"address"}, "op": {"hide"}})
	body = draw("edit=1")
	if got := drawnPanels(body); got != "webhook status" || !strings.Contains(body, `aria-label="Show: address"`) {
		t.Fatalf("after hide %q: show button %v", got, strings.Contains(body, `aria-label="Show: address"`))
	}
}

// A refused form drawn in answer to a POST sends a layout change back to the screen's
// GET address with the values it needs.
func TestLayoutBackAfterPost(t *testing.T) {
	s := New(Config{})
	r := httptest.NewRequest(http.MethodPost, "/tab/request-void", strings.NewReader("request_id=r-1&reason=x&context="+layoutCtxTok))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r2 := s.layoutRequest(r, screenSpecs["request"], layoutCtxTok)
	if r2.Method != http.MethodGet || r2.URL.Path != "/tab/request" || r2.URL.Query().Get("request_id") != "r-1" || r2.URL.Query().Get("context") != layoutCtxTok ||
		r2.URL.Query().Get("reason") != "" {
		t.Fatalf("back request %s %s", r2.Method, sanitizedPath(r2.URL.String()))
	}
}

// A refused as-is send posts mode=as_is; its layout return address says as_is=true so
// Customize comes back to the as-is form.
func TestLayoutBackAfterAsIsSend(t *testing.T) {
	s := New(Config{})
	body := url.Values{"mode": {"as_is"}, "file_id": {"f-1"}, "matter_id": {"m-1"}, "context": {layoutCtxTok}}
	r := httptest.NewRequest(http.MethodPost, "/matter/sign", strings.NewReader(body.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r2 := s.layoutRequest(r, screenSpecs["send"], layoutCtxTok)
	q := r2.URL.Query()
	if r2.Method != http.MethodGet || r2.URL.Path != "/matter/sign" || q.Get("as_is") != "true" || q.Get("file_id") != "f-1" || q.Get("matter_id") != "m-1" || q.Get("mode") != "" {
		t.Fatalf("back request %s %s as_is %q", r2.Method, sanitizedPath(r2.URL.String()), q.Get("as_is"))
	}
	// A saved-field send keeps no as_is, so it comes back to the saved-field form.
	body.Set("mode", "layout")
	r = httptest.NewRequest(http.MethodPost, "/matter/sign", strings.NewReader(body.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if q := s.layoutRequest(r, screenSpecs["send"], layoutCtxTok).URL.Query(); q.Get("as_is") != "" {
		t.Fatalf("layout send got as_is %q", q.Get("as_is"))
	}
}

// Panels a viewer can't see on a screen leave its view, so moves pass only drawn panels.
func TestLayoutDropsPanelsNotDrawn(t *testing.T) {
	s := New(Config{})
	r := httptest.NewRequest(http.MethodGet, "/tab/agreements", nil)
	if l := s.layoutFor(r, "agreements", data{"ShowExceptions": false}); l.v.Visible("exceptions") || !l.v.Visible("list") {
		t.Fatalf("staff view %+v", l.v.Arrangement.Panels)
	}
	if l := s.layoutFor(r, "agreements", data{"ShowExceptions": true}); !l.v.Visible("exceptions") {
		t.Fatalf("attorney view %+v", l.v.Arrangement.Panels)
	}
	if l := s.layoutFor(r, "send", data{"NoLayout": true}); l != nil {
		t.Fatal("the no-fields step has a layout")
	}
	if l := s.layoutFor(r, "message", data{}); l != nil {
		t.Fatal("a message page has a layout")
	}
}

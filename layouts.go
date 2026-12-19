package lawpaydocuseal

import (
	"bytes"
	"context"
	"html/template"
	"net/http"
	"net/url"
	"path"
	"sync"

	"github.com/CharitonMedia/togavsu-lawpay-docuseal/internal/coreapi"
	"github.com/CharitonMedia/togavsu/pkg/modulekit"
)

// Screen layouts (PRD 8.6). Every staff screen the module frames is a layout page in the
// manifest (layout_pages). The core keeps each person's arrangement of a page's panels and
// their saved setups; the screen asks for it as the viewer and draws its panels in that
// order, with the core's setup bar and Customize buttons. Staff, paralegals, attorneys and
// admins all arrange screens the same way. A layout never changes who sees what: each
// panel shows only what the screen showed before.
//
// When the core can't be reached, or the module has no token, the screen draws its panels
// in the order the manifest declares, with no setup bar, so the screen never breaks.

// layoutAction is the frame address the layout form handler is mounted at.
const layoutAction = "/m/" + ID + "/layout"

// layoutLookupWait bounds each layout call to the core: a screen's read of the viewer's
// arrangement, a layout form's change, and each JSON layout endpoint's call. The module's
// HTTP client has no overall deadline, so a core that takes the call and never answers
// would hold the screen or the caller open forever; past this wait a screen draws its
// panels in the declared order with no setup bar, and a change answers that the core is
// unavailable. Only layout calls use it, never the screen's data reads.
var layoutLookupWait = three * second

// screenSpec ties a page template to its layout page.
type screenSpec struct {
	// page picks the layout page id for the screen's data, or "" for no layout (a state
	// of the screen that has no panels, such as the send screen's "no fields yet" step).
	page func(d data) string
	// getPath is the screen's GET address for a screen drawn in answer to a POST (a
	// refused form), and keep the form values that address needs. A layout change sends
	// the frame back there.
	getPath func(r *http.Request) string
	keep    []string
	// getQuery adds to that address what the posted form says in another way, such as
	// the send form's mode=as_is, which its GET address writes as as_is=true.
	getQuery func(r *http.Request, q url.Values)
	// drop names panels this viewer or state doesn't draw; they leave the view so Move
	// up and Move down pass only panels on the screen.
	drop func(d data) []string
}

func fixedPage(id string) func(data) string { return func(data) string { return id } }

func samePath(r *http.Request) string { return r.URL.Path }

func truth(d data, k string) bool {
	b, _ := d[k].(bool)
	return b
}

// screenSpecs are the layout pages by page template name.
var screenSpecs = map[string]screenSpec{
	"agreements": {page: fixedPage("agreements"), getPath: samePath, drop: func(d data) []string {
		if !truth(d, "ShowExceptions") {
			return []string{"exceptions"}
		}
		return nil
	}},
	"setup": {page: fixedPage("setup"), getPath: samePath},
	"requests": {page: func(d data) string {
		if truth(d, "OnMatter") {
			return "matter-requests"
		}
		return "requests"
	}, getPath: samePath, drop: func(d data) []string {
		if !truth(d, "CanSend") {
			return []string{"send"}
		}
		return nil
	}},
	"request": {page: fixedPage("request"), keep: []string{"request_id"},
		getPath: func(r *http.Request) string { return path.Join(path.Dir(r.URL.Path), "request") },
		drop: func(d data) []string {
			var out []string
			if !truth(d, "HasFiles") {
				out = append(out, "files")
			}
			if !truth(d, "CanVoid") {
				out = append(out, "void")
			}
			return out
		}},
	"templates": {page: fixedPage("templates"), getPath: samePath},
	"template":  {page: fixedPage("template"), keep: []string{"docuseal_template_id"}, getPath: samePath},
	"panel":     {page: fixedPage("fee-agreement"), keep: []string{"matter_id"}, getPath: samePath},
	"send": {page: func(d data) string {
		if truth(d, "NoLayout") {
			return ""
		}
		return "send"
	}, keep: []string{"matter_id", "template_map_id", "file_id", "as_is"}, getPath: samePath, getQuery: func(r *http.Request, q url.Values) {
		if r.FormValue("mode") == modeAsIs && q.Get("as_is") == "" {
			q.Set("as_is", "true")
		}
	}, drop: func(d data) []string {
		if o, ok := d["Options"].(SendOptions); ok && !o.CanSendAnyFile {
			return []string{"file"}
		}
		return nil
	}},
	"place": {page: fixedPage("place"), keep: []string{"file_id"}, getPath: samePath},
}

// screenLayout is a screen's arrangement as its templates use it.
type screenLayout struct {
	v    modulekit.LayoutView
	live bool
}

// Bar is the setup bar, empty when the core gave no arrangement.
func (l *screenLayout) Bar() template.HTML {
	if !l.live {
		return ""
	}
	return l.v.Bar()
}

// Editing reports whether the screen is in Customize mode.
func (l *screenLayout) Editing() bool { return l.live && l.v.Editing }

// Visible reports whether a panel is shown.
func (l *screenLayout) Visible(panel string) bool { return l.v.Visible(panel) }

// Column lists the shown panels of a tab and column in the viewer's order.
func (l *screenLayout) Column(tab string, side bool) []modulekit.LayoutPanel {
	return l.v.Column(tab, side)
}

// layoutClient is the core client for layout calls, as the module's token.
func (s *Server) layoutClient() modulekit.LayoutClient {
	return modulekit.LayoutClient{Core: s.c.Core, Token: s.c.Token, Module: ID, HTTP: s.c.HTTP}
}

// layoutFor is the layout of the screen drawn with template name, or nil for a page with
// no panels.
func (s *Server) layoutFor(r *http.Request, name string, d data) *screenLayout {
	spec, ok := screenSpecs[name]
	if !ok {
		return nil
	}
	page := spec.page(d)
	if page == "" {
		return nil
	}
	tok, _ := d["Context"].(string)
	csrf, _ := d["CSRF"].(string)
	l := &screenLayout{}
	if tok != "" && s.c.Token != "" {
		ctx, cancel := context.WithTimeout(r.Context(), layoutLookupWait)
		v, err := modulekit.LayoutViewFor(s.layoutRequest(r.WithContext(ctx), spec, tok), s.layoutClient(), page, layoutAction)
		cancel()
		switch {
		case err == nil && !usableArrangement(page, v.Arrangement):
			// A 200 with null, {} or another page's panels decodes without an error but
			// holds nothing to draw; the declared order keeps the screen whole.
			s.c.Logf("lawpay-docuseal: layout of %s: the core gave no usable arrangement", page)
		case err == nil:
			v.CSRF = csrf
			l.v, l.live = v, true
		case modulekit.Code(err) != "not_found":
			s.c.Logf("lawpay-docuseal: layout of %s: %v", page, err)
		}
	}
	if !l.live {
		l.v = modulekit.LayoutView{Page: page, Arrangement: declaredArrangement(page)}
	}
	if spec.drop != nil {
		l.drop(spec.drop(d)...)
	}
	return l
}

// usableArrangement reports whether the core's answer is this page's arrangement with
// every panel the manifest declares and no other, so each panel's body (and each form
// field it holds) is drawn exactly once.
func usableArrangement(page string, a modulekit.LayoutArrangement) bool {
	want := declared()[page].Panels
	if a.Page != modulekit.LayoutPageID(ID, page) || len(a.Panels) != len(want) {
		return false
	}
	known := map[string]bool{}
	for _, p := range want {
		known[p.ID] = true
	}
	for _, p := range a.Panels {
		if !known[p.ID] {
			return false
		}
		delete(known, p.ID)
	}
	return len(known) == zero
}

// layoutRequest is r as the layout view reads it: the verified viewer's context token in
// the address, always, since the frame may send it only as a header and the address may
// carry another one, and, for a screen drawn in answer to a POST, its GET address
// with the values it needs, so a layout change comes back to the same screen.
func (s *Server) layoutRequest(r *http.Request, spec screenSpec, tok string) *http.Request {
	r2 := r.Clone(r.Context())
	q := r.URL.Query()
	if r.Method != http.MethodGet {
		r2.Method = http.MethodGet
		if spec.getPath != nil {
			r2.URL.Path = spec.getPath(r)
		}
		for _, k := range spec.keep {
			if v := r.FormValue(k); v != "" && q.Get(k) == "" {
				q.Set(k, v)
			}
		}
		if spec.getQuery != nil {
			spec.getQuery(r, q)
		}
	}
	q.Set(modulekit.ContextParam, tok)
	r2.URL.RawQuery = q.Encode()
	return r2
}

// drop takes panels out of the view.
func (l *screenLayout) drop(ids ...string) {
	if len(ids) == zero {
		return
	}
	gone := map[string]bool{}
	for _, id := range ids {
		gone[id] = true
	}
	var keep []modulekit.LayoutPanel
	for _, p := range l.v.Arrangement.Panels {
		if !gone[p.ID] {
			keep = append(keep, p)
		}
	}
	l.v.Arrangement.Panels = keep
}

// declared are the manifest's layout pages by id.
var declared = sync.OnceValue(func() map[string]modulekit.LayoutPage {
	out := map[string]modulekit.LayoutPage{}
	raw, err := packageFS.ReadFile("package/" + ManifestFile)
	if err != nil {
		return out
	}
	m, err := modulekit.ParseManifest(raw)
	if err != nil {
		return out
	}
	for _, p := range m.LayoutPages {
		out[p.ID] = p
	}
	return out
})

// declaredArrangement is a page as the manifest declares it: the standard layout.
func declaredArrangement(page string) modulekit.LayoutArrangement {
	p := declared()[page]
	a := modulekit.LayoutArrangement{Page: modulekit.LayoutPageID(ID, page), Title: p.Title}
	first := ""
	if len(p.Tabs) > zero {
		first = p.Tabs[zero].ID
	}
	order := map[bool]int{}
	for _, side := range []bool{false, true} {
		for _, dp := range p.Panels {
			if dp.Side != side {
				continue
			}
			tab := dp.Tab
			if tab == "" {
				tab = first
			}
			col := "main"
			if side {
				col = "side"
			}
			a.Panels = append(a.Panels, modulekit.LayoutPanel{ID: dp.ID, Title: dp.Title, Tab: tab, Column: col,
				Side: side, Hidden: dp.Hidden, Order: order[side]})
			order[side]++
		}
	}
	return a
}

// The page templates draw panels through drawPanelsFn, set at start, because the
// templates' own set (pages) is what drawPanels runs each panel's body with.
var drawPanelsFn func(d data, screen, tab string, inForm bool) (template.HTML, error)

func init() { drawPanelsFn = drawPanels }

// layoutRoutes mounts the setup bar's and Customize buttons' forms (modulekit), behind the
// same viewer check as the screens: the form's context token must be one the core accepts,
// and a token the request also carries in the X-Togavsu-Context-Token header or on its
// address must name the same person, so a change lands on the account of the person the
// screen was drawn for.
func (s *Server) layoutRoutes(m *http.ServeMux) {
	kit := modulekit.LayoutFormHandler(s.layoutClient())
	m.Handle("/layout/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			kit.ServeHTTP(w, r)
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "the form could not be read", http.StatusBadRequest)
			return
		}
		posted := r.PostFormValue(modulekit.ContextParam)
		v, err := s.viewerFor(r, posted)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		for _, other := range []string{r.Header.Get(coreapi.ContextHeader), r.URL.Query().Get(modulekit.ContextParam)} {
			if other == "" || other == posted {
				continue
			}
			ov, err := s.viewerFor(r, other)
			if err != nil {
				s.writeErr(w, err)
				return
			}
			if ov.UserID != v.UserID {
				s.writeErr(w, fail(http.StatusForbidden, "forbidden", "This form is for another person. Reload the screen and try again."))
				return
			}
		}
		// The change waits for the core no longer than a screen's layout read does.
		ctx, cancel := context.WithTimeout(r.Context(), layoutLookupWait)
		defer cancel()
		kit.ServeHTTP(w, r.WithContext(ctx))
	}))
}

// drawPanels draws a screen's panels for tab: the main column (always, even empty, so
// side panels stay in the side column), the side column when it has panels, and in Customize the hidden panels' list. Each panel's body is the template
// "<screen>.<panel>" run on the page data.
//
// On a screen that is one form (inForm), a hidden panel's fields still go with the form,
// in a part of the page no one sees, so hiding a panel never drops or changes a value the
// form sends. In Customize the screen is not a form, so they are left out there.
func drawPanels(d data, screen, tab string, inForm bool) (template.HTML, error) {
	l, _ := d["Layout"].(*screenLayout)
	if l == nil {
		return "", nil
	}
	main, side := l.Column(tab, false), l.Column(tab, true)
	var b bytes.Buffer
	grid := "matter-grid"
	if len(side) == zero {
		grid += " one"
	}
	b.WriteString(`<div class="` + grid + ` layout-grid">`)
	for _, col := range []struct {
		class  string
		panels []modulekit.LayoutPanel
	}{{"matter-main", main}, {"matter-side", side}} {
		if len(col.panels) == zero && col.class != "matter-main" {
			continue
		}
		b.WriteString(`<div class="` + col.class + `">`)
		for _, p := range col.panels {
			b.WriteString(`<section class="card panel" id="panel-` + url.PathEscape(p.ID) + `"><div class="panel-head"><h2>` +
				template.HTMLEscapeString(p.Title) + `</h2>`)
			if l.live {
				b.WriteString(string(l.v.Buttons(p.ID)))
			}
			b.WriteString(`</div>`)
			if err := pages.ExecuteTemplate(&b, screen+"."+p.ID, d); err != nil {
				return "", err
			}
			b.WriteString(`</section>`)
		}
		b.WriteString(`</div>`)
	}
	b.WriteString(`</div>`)
	if l.Editing() {
		b.WriteString(string(l.v.HiddenPanels(tab)))
	} else if inForm {
		for _, p := range l.v.Arrangement.Panels {
			if p.Tab != tab || !p.Hidden {
				continue
			}
			b.WriteString(`<div hidden class="hidden-panel-fields" data-panel="` + url.PathEscape(p.ID) + `">`)
			if err := pages.ExecuteTemplate(&b, screen+"."+p.ID, d); err != nil {
				return "", err
			}
			b.WriteString(`</div>`)
		}
	}
	return template.HTML(b.String()), nil
}

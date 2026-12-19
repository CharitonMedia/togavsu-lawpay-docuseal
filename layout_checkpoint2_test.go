package lawpaydocuseal

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/CharitonMedia/togavsu/pkg/modulekit"
)

// A core that answers 200 with nothing to draw (null, {}, another page, or a page
// missing a panel the manifest declares) is no arrangement: the screen draws the
// declared order with no setup bar.
func TestLayoutUnusableAnswerFallsBack(t *testing.T) {
	setupPage := modulekit.LayoutPageID(ID, "setup")
	for name, answer := range map[string]string{
		"null":          `null`,
		"empty":         `{}`,
		"other page":    `{"page":"` + modulekit.LayoutPageID(ID, "requests") + `","panels":[{"id":"status","title":"s","column":"main"},{"id":"address","title":"a","column":"main"},{"id":"webhook","title":"w","column":"main"}]}`,
		"no panels":     `{"page":"` + setupPage + `","panels":[]}`,
		"missing panel": `{"page":"` + setupPage + `","panels":[{"id":"status","title":"s","column":"main"},{"id":"address","title":"a","column":"main"}]}`,
		"unknown panel": `{"page":"` + setupPage + `","panels":[{"id":"status","title":"s","column":"main"},{"id":"address","title":"a","column":"main"},{"id":"other","title":"o","column":"main"}]}`,
	} {
		core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(answer))
		}))
		s := New(Config{Core: core.URL, Token: layoutModTok, Logf: func(string, ...any) {}})
		body := drawSetup(t, s, httptest.NewRequest(http.MethodGet, "/tab/setup?context="+layoutCtxTok, nil))
		core.Close()
		if got := drawnPanels(body); got != "status address webhook" || strings.Contains(body, "page-setups") {
			t.Errorf("%s: drew %q, setup bar %v", name, got, strings.Contains(body, "page-setups"))
		}
	}
}

// sendData is an as-is send form for two clients, both picked by email.
func sendData(l *screenLayout) data {
	f := sendForm{Mode: modeAsIs, MatterID: "m-1", FileID: "f-1", Key: "k-1", What: "Letter.pdf", Title: "Letter",
		Signers: []signerRow{
			{Index: zero, Role: "Client", ShowInclude: true, Include: true, PersonFixed: true, Person: "contact:c-1", PersonName: "Pat Client", Email: true, Order: "1"},
			{Index: one, Role: "Client 2", ShowInclude: true, Include: true, PersonFixed: true, Person: "contact:c-2", PersonName: "Sam Client", Email: true, Order: "2"},
		}}
	return data{"Title": "Send for signature", "MatterName": "Synthetic matter", "Form": f, "Options": SendOptions{}, "Context": layoutCtxTok, "CSRF": layoutCSRFTok, "Layout": l}
}

func drawSend(t *testing.T, l *screenLayout) string {
	t.Helper()
	var b bytes.Buffer
	if err := pages.ExecuteTemplate(&b, "send", sendData(l)); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// With the Signers panel hidden the person can't see who gets the document, so the
// send button is off and a line says which panel to show. With it shown, the button
// works as before.
func TestSendNeedsTheSignersPanelShown(t *testing.T) {
	a := declaredArrangement("send")
	shown := drawSend(t, &screenLayout{v: modulekit.LayoutView{Page: "send", Arrangement: a}})
	if strings.Contains(shown, `id="send-blocked"`) || !strings.Contains(shown, `<button type="submit">Send for signature</button>`) {
		t.Fatalf("signers shown: blocked %v", strings.Contains(shown, `id="send-blocked"`))
	}
	for i := range a.Panels {
		if a.Panels[i].ID == "signers" {
			a.Panels[i].Hidden = true
		}
	}
	hidden := drawSend(t, &screenLayout{v: modulekit.LayoutView{Page: "send", Arrangement: a}})
	if !strings.Contains(hidden, `id="send-blocked"`) || !strings.Contains(hidden, `<button type="submit" disabled>Send for signature</button>`) ||
		strings.Contains(hidden, `<button type="submit">Send for signature</button>`) {
		t.Fatalf("signers hidden: blocked %v", strings.Contains(hidden, `id="send-blocked"`))
	}
	if !strings.Contains(hidden, "Show next to Signers") {
		t.Fatal("the line does not say which panel to show")
	}
}

// The fee agreement's Send for signature sends the draft the Agreements panel shows;
// with that panel hidden the button is off and a line says which panel to show.
func TestFeeAgreementSendNeedsTheAgreementsPanelShown(t *testing.T) {
	draw := func(hide bool) string {
		t.Helper()
		a := declaredArrangement("fee-agreement")
		for i := range a.Panels {
			if a.Panels[i].ID == "agreements" {
				a.Panels[i].Hidden = hide
			}
		}
		d := data{"Title": "Fee agreement", "MatterID": "m-1", "DraftID": "a-1", "Context": layoutCtxTok, "CSRF": layoutCSRFTok,
			"Layout": &screenLayout{v: modulekit.LayoutView{Page: "fee-agreement", Arrangement: a}}}
		var b bytes.Buffer
		if err := pages.ExecuteTemplate(&b, "panel", d); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	if shown := draw(false); strings.Contains(shown, `id="send-blocked"`) || !strings.Contains(shown, `action="send"`) {
		t.Fatalf("agreements shown: blocked %v, send form %v", strings.Contains(shown, `id="send-blocked"`), strings.Contains(shown, `action="send"`))
	}
	if hidden := draw(true); !strings.Contains(hidden, `id="send-blocked"`) || strings.Contains(hidden, `action="send"`) {
		t.Fatalf("agreements hidden: blocked %v, send form %v", strings.Contains(hidden, `id="send-blocked"`), strings.Contains(hidden, `action="send"`))
	}
}

// Every page says data-mode="device", so the core stylesheet follows the device's
// light or dark mode, and the module's colors and the core classes it draws (.card,
// .notice, .customize-hint, the setup bar) have dark values in the same rule.
func TestPagesFollowTheDeviceMode(t *testing.T) {
	body := drawSetup(t, New(Config{}), httptest.NewRequest(http.MethodGet, "/tab/setup", nil))
	if !strings.Contains(body, `<html lang="en" data-mode="device">`) {
		t.Fatal("the page root has no data-mode")
	}
	for _, rule := range []string{"--surface:#1f242b", "--text:#e8e6e1", ":root[data-mode=device] body{", ":root[data-mode=device] .notice{",
		":root[data-mode=device] .customize-hint{", ":root[data-mode=device] .warn{", ":root[data-mode=device] .err{"} {
		if !strings.Contains(body, rule) {
			t.Errorf("dark mode lacks %s", rule)
		}
	}
}

// stallingLayoutCore verifies the viewer and then never answers a layout call.
func stallingLayoutCore(t *testing.T, module, ctx string) *httptest.Server {
	t.Helper()
	release := make(chan struct{})
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/context-tokens/verify") && r.Header.Get("X-Togavsu-Context-Token") == ctx {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"viewer_user_id":"u-1","roles":["staff"],"module":"` + ID + `"}`))
			return
		}
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(func() { close(release); core.Close() })
	return core
}

// A stalled core holds neither a layout form post nor a JSON layout endpoint past the
// layout wait; the endpoint answers that the core is unavailable.
func TestLayoutChangesAreBoundedByTheWait(t *testing.T) {
	core := stallingLayoutCore(t, layoutModTok, layoutCtxTok)
	h := New(Config{Core: core.URL, Token: layoutModTok, Logf: func(string, ...any) {}}).Handler()
	limit := layoutLookupWait + two*second

	start := time.Now()
	w := screenLayoutRequest(h, layoutCtxTok, http.MethodPost, "/api/screen-layouts/setup/panels/status/hide", `{}`)
	if took := time.Since(start); took > limit || w.Code != http.StatusBadGateway {
		t.Fatalf("JSON endpoint with a stalled core: %d after %s", w.Code, took)
	}

	form := url.Values{"context": {layoutCtxTok}, "page": {"setup"}, "back": {"/m/lawpay-docuseal/tab/setup"}, "panel": {"status"}, "op": {"hide"}}
	r := httptest.NewRequest(http.MethodPost, "/layout/panel", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	start = time.Now()
	h.ServeHTTP(rec, r)
	if took := time.Since(start); took > limit {
		t.Fatalf("layout form with a stalled core took %s (status %d)", took, rec.Code)
	}
}

// A module with no token can't check the viewer either: the endpoints answer the
// module's core-unavailable error and call nothing.
func TestScreenLayoutAPIMissingModuleToken(t *testing.T) {
	fake := &screenLayoutCore{module: "mod-" + randHex(), ctx: "ctx-" + randHex(), role: "staff", status: http.StatusOK, answer: `{"acknowledged":true}`}
	core := httptest.NewServer(fake)
	defer core.Close()
	for _, s := range []*Server{
		New(Config{Core: core.URL, Logf: func(string, ...any) {}}),
		New(Config{Token: fake.module, Logf: func(string, ...any) {}}),
	} {
		w := screenLayoutRequest(s.Handler(), fake.ctx, http.MethodGet, "/api/screen-layouts/setup", "")
		if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "upstream_failed") {
			t.Fatalf("no token or core answered %d", w.Code)
		}
	}
	if len(fake.calls) != zero {
		t.Fatalf("the core was called %d times", len(fake.calls))
	}
}

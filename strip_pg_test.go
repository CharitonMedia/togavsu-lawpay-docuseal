package lawpaydocuseal

import (
	"html"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func (e *env) openExceptions(kind string) []map[string]any {
	e.t.Helper()
	r := e.api(http.MethodGet, "/api/exceptions?kind="+kind, e.attorney, nil)
	var out []map[string]any
	for _, x := range r.json(e.t)["data"].([]any) {
		out = append(out, x.(map[string]any))
	}
	return out
}

// MOD-PAY-02: an admin sees every secret redacted; the module's own read gets the
// values; no secret reaches a page, log line, receipt or exception.
func TestPGModPay02(t *testing.T) {
	e := newEnv(t)
	admin := e.do(http.MethodGet, e.cored.URL+"/api/v1/modules/lawpay-docuseal/settings",
		map[string]string{"Authorization": "Bearer " + e.core.Token, "X-Togavsu-Context-Token": e.admin.Token}, nil)
	e.noSecrets("admin settings read", string(admin.body))
	if !strings.Contains(string(admin.body), "Redacted") {
		t.Fatalf("admin read: %s", admin.body)
	}
	st, err := e.srv.settings(e.ctx)
	if err != nil || st.DocuSealKey != e.secrets["docuseal_api_key"] || st.DocuSealHookToken != e.secrets["docuseal_webhook_token"] {
		t.Fatalf("module read: %v", err)
	}
	e.noSecrets("Settings.String", st.String()+st.GoString())
	// Exercise pages, a webhook receipt, an exception and the logs.
	_, g := e.sent()
	e.ds.Script("pdf_fail", "pdf_fail", "pdf_fail", "pdf_fail")
	e.dsHook(e.ds.Complete(e.ds.Last().ID, e.clock.Now()))
	for range 3 {
		e.srv.Sweep(e.ctx)
	}
	e.dsHook([]byte(`{"token":"` + e.secrets["docuseal_webhook_token"] + `"`))
	for _, p := range []string{"/tab/setup", "/tab/agreements", "/matter/fee-agreement", "/widget/exceptions"} {
		r := e.page(p, e.admin, url.Values{"matter_id": {e.matter.ID}})
		if r.status != http.StatusOK {
			t.Fatalf("%s: %d %s", p, r.status, r.body)
		}
		e.noSecrets(p, string(r.body))
	}
	if r := e.form("/tab/setup", e.admin, url.Values{}); r.status != http.StatusOK || !strings.Contains(string(r.body), "DocuSeal: ok") {
		t.Fatalf("test connection: %d %s", r.status, r.body)
	}
	if len(e.openExceptions("signed_pdf_failed")) != 1 || g["id"] == nil {
		t.Fatal("no exception to check")
	}
	e.noSecrets("receipts", e.text(`SELECT string_agg(payload::text, ' ') FROM docuseal_webhook_receipts`))
	e.noSecrets("exceptions", e.text(`SELECT string_agg(detail, ' ') FROM exceptions`))
	e.noSecrets("logs", e.logs.String())
}

// The payment half is gone: its pages, API routes and the LawPay webhook answer 404 and
// write nothing, and no page offers a charge or a refund.
func TestPGPaymentsRemoved(t *testing.T) {
	e := newEnv(t)
	for _, p := range []string{"/client/pay", "/matter/charge", "/matter/refund", "/matter", "/tab/reconciliation", "/widget/payments"} {
		if r := e.page(p, e.staff, url.Values{"matter_id": {e.matter.ID}}); r.status != http.StatusNotFound {
			t.Errorf("page %s: %d", p, r.status)
		}
	}
	for _, p := range []string{"/api/pay-intents", "/api/refunds", "/api/transactions", "/api/matters/" + e.matter.ID + "/deposits"} {
		if r := e.api(http.MethodPost, p, e.staff, map[string]any{"matter_id": e.matter.ID, "amount_cents": 5000}); r.status != http.StatusNotFound && r.status != http.StatusMethodNotAllowed {
			t.Errorf("api %s: %d", p, r.status)
		}
	}
	for _, m := range []string{http.MethodGet, http.MethodPost} {
		if r := e.do(m, e.mod.URL+"/hooks/lawpay", map[string]string{"Content-Type": "application/json"}, []byte(`{"id":"ch_1"}`)); r.status != http.StatusNotFound {
			t.Errorf("%s /hooks/lawpay: %d", m, r.status)
		}
	}
	for _, p := range []string{"/tab/setup", "/tab/agreements", "/matter/fee-agreement", "/matter/send"} {
		body := html.UnescapeString(string(e.page(p, e.admin, url.Values{"matter_id": {e.matter.ID}}).body))
		for _, word := range []string{"Take payment", "Refund", "Reconciliation", "hosted fields", "Charge"} {
			if strings.Contains(body, word) {
				t.Errorf("%s offers %q", p, word)
			}
		}
	}
	setup := html.UnescapeString(string(e.page("/tab/setup", e.admin, nil).body))
	if !strings.Contains(setup, "LawPay built into Togavsu") || !strings.Contains(setup, "LawPay dashboard") {
		t.Fatalf("setup tab doesn't point to the core's LawPay: %s", setup)
	}
}

// Signing exceptions show on the agreements tab, an attorney resolves one there, and the
// exceptions widget and notification link to the agreements tab.
func TestPGSigningExceptionsOnAgreements(t *testing.T) {
	e := newEnv(t)
	_, g := e.sent()
	e.ds.Script("pdf_fail", "pdf_fail", "pdf_fail", "pdf_fail")
	e.dsHook(e.ds.Complete(e.ds.Last().ID, e.clock.Now()))
	for range 3 {
		e.srv.Sweep(e.ctx)
	}
	ex := e.openExceptions("signed_pdf_failed")
	if len(ex) != 1 || ex[0]["signing_id"] != g["id"] {
		t.Fatalf("exceptions %+v", ex)
	}
	// A payment exception left from before 2.0.0 stays as history and is never listed.
	if _, err := e.db.Exec(`INSERT INTO exceptions (id, kind, transaction_id, detail, status, created_at)
		VALUES ('old', 'charged_unrecorded', 'ch_old', 'history', 'open', now())`); err != nil {
		t.Fatal(err)
	}
	if n := len(e.openExceptions("charged_unrecorded")); n != 0 {
		t.Fatalf("payment exceptions listed: %d", n)
	}
	if n := len(e.openExceptions("")); n != 1 {
		t.Fatalf("all kinds: %d", n)
	}
	notes, _, _ := e.core.Snapshot()
	if len(notes) != 1 || !strings.Contains(notes[0].Link, "/modules/lawpay-docuseal/agreements?kind=signed_pdf_failed") {
		t.Fatalf("notifications %+v", notes)
	}
	w := e.page("/widget/exceptions", e.attorney, nil)
	if !strings.Contains(string(w.body), `href="/modules/lawpay-docuseal/agreements?kind=signed_pdf_failed"`) || !strings.Contains(string(w.body), "Signing exceptions") {
		t.Fatalf("widget %s", w.body)
	}
	tab := e.page("/tab/agreements", e.attorney, url.Values{"kind": {"signed_pdf_failed"}})
	body := html.UnescapeString(string(tab.body))
	if tab.status != http.StatusOK || !strings.Contains(body, "Signing exceptions") || !strings.Contains(body, "Resolve") {
		t.Fatalf("tab %d %s", tab.status, body)
	}
	// Staff see and resolve signing exceptions like attorneys and admins.
	if staff := html.UnescapeString(string(e.page("/tab/agreements", e.staff, nil).body)); !strings.Contains(staff, "Signing exceptions") || !strings.Contains(staff, "Resolve") {
		t.Fatalf("staff tab has no signing exceptions: %s", staff)
	}
	if w := e.page("/widget/exceptions", e.staff, nil); w.status != http.StatusOK || !strings.Contains(string(w.body), "kind=signed_pdf_failed") {
		t.Fatalf("staff widget %d %s", w.status, w.body)
	}
	for name, u := range map[string]User{"staff": e.staff, "admin": e.admin} {
		if r := e.api(http.MethodGet, "/api/exceptions?kind=signed_pdf_failed", u, nil); r.status != http.StatusOK || len(r.json(t)["data"].([]any)) != 1 {
			t.Fatalf("%s exceptions: %d %s", name, r.status, r.body)
		}
	}
	// An accountant or a client neither lists nor resolves them.
	for name, u := range map[string]User{"accountant": e.accountant, "client": e.client} {
		if r := e.api(http.MethodGet, "/api/exceptions", u, nil); r.status == http.StatusOK {
			t.Errorf("%s listed exceptions: %d %s", name, r.status, r.body)
		}
		if r := e.api(http.MethodPost, "/api/exceptions/"+ex[0]["id"].(string)+"/resolve", u, map[string]string{"note": "Not mine."}); r.status == http.StatusOK {
			t.Errorf("%s resolved an exception: %d %s", name, r.status, r.body)
		}
		if tab := html.UnescapeString(string(e.page("/tab/agreements", u, nil).body)); strings.Contains(tab, "Resolve") {
			t.Errorf("%s sees the Resolve form", name)
		}
	}
	if n := len(e.openExceptions("signed_pdf_failed")); n != 1 {
		t.Fatalf("refused resolves closed it: %d open", n)
	}
	r := e.form("/tab/resolve", e.staff, url.Values{"exception_id": {ex[0]["id"].(string)}, "note": {"Filed by hand."}})
	if r.status != http.StatusOK && r.status != http.StatusSeeOther {
		t.Fatalf("resolve %d %s", r.status, r.body)
	}
	if n := len(e.openExceptions("signed_pdf_failed")); n != 0 {
		t.Fatalf("still open: %d", n)
	}
	if got := e.text(`SELECT resolution_note FROM exceptions WHERE id = $1`, ex[0]["id"]); got != "Filed by hand." {
		t.Fatalf("note %q", got)
	}
}

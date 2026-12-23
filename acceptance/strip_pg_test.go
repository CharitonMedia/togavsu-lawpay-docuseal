package acceptance

import (
	"html"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"
)

// MOD-PAY-02: an admin sees every secret redacted; the module's own read gets the
// values; no secret reaches a page, log line, receipt or exception.
func TestCoreModPay02(t *testing.T) {
	e := newCoreEnv(t, "CORE-03", "CORE-07", "CORE-14")
	admin := e.c.Admin.Must(http.StatusOK, http.MethodGet, "/api/v1/modules/"+modID+"/settings", nil)
	e.noSecrets("admin settings read", admin.Body)
	own := e.c.ModuleClient(modID).Do(http.MethodGet, "/api/v1/modules/"+modID+"/settings", nil)
	for k, v := range e.secrets {
		if !strings.Contains(own.Body, v) {
			t.Fatalf("the module's own read lacks %s: %d", k, own.Code)
		}
	}
	e.sent()
	e.ds.Script("pdf_fail", "pdf_fail", "pdf_fail", "pdf_fail")
	e.dsHook(e.ds.Complete(e.ds.Last().ID, e.clock.Now()))
	for range 3 {
		if _, err := e.server().Sweep(e.ctx); err != nil {
			t.Fatal(err)
		}
	}
	e.dsHook([]byte(`{"token":"` + e.secrets["docuseal_webhook_token"] + `"`))
	for _, p := range []string{"/tab/setup", "/tab/agreements", "/matter/fee-agreement", "/widget/exceptions"} {
		r := e.page(p, coretest.Admin, url.Values{"matter_id": {e.matter}})
		if r.status != http.StatusOK {
			t.Fatalf("%s: %d %s", p, r.status, r.body)
		}
		e.noSecrets(p, string(r.body))
	}
	if r := e.form("/tab/setup", coretest.Admin, url.Values{}); r.status != http.StatusOK || !strings.Contains(string(r.body), "DocuSeal: ok") {
		t.Fatalf("test connection: %d %s", r.status, r.body)
	}
	if len(e.openExceptions("signed_pdf_failed")) != 1 {
		t.Fatal("no exception to check")
	}
	e.noSecrets("receipts", e.text(`SELECT string_agg(payload::text, ' ') FROM docuseal_webhook_receipts`))
	e.noSecrets("exceptions", e.text(`SELECT string_agg(detail, ' ') FROM exceptions`))
	e.noSecrets("logs", e.logs.String())
}

// On the real core the payment half is gone: migration 0007 dropped its tables and
// views, the core refuses the LawPay webhook and the payment views, the module answers
// 404 for its payment pages and API, and the setup tab points to the core's LawPay.
func TestCorePaymentsRemoved(t *testing.T) {
	e := newCoreEnv(t, "CORE-07")
	for _, tbl := range []string{"lawpay_charges", "lawpay_refunds", "lawpay_webhook_receipts", "processor_grants", "module_state",
		"payable_invoices", "matter_deposits", "invoice_payability", "matter_payability"} {
		if n := e.count(`SELECT count(*) FROM information_schema.tables WHERE table_schema = current_schema() AND table_name = $1`, tbl); n != 0 {
			t.Errorf("%s is still there", tbl)
		}
	}
	for _, col := range []string{"charge_id", "refund_id"} {
		if n := e.count(`SELECT count(*) FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = 'exceptions' AND column_name = $1`, col); n != 0 {
			t.Errorf("exceptions.%s is still there", col)
		}
	}
	if r := e.send(http.MethodPost, e.c.URL+"/hooks/"+modID+"/lawpay?token=x", map[string]string{"Content-Type": "application/json"}, []byte(`{"id":"ch_1"}`)); r.status != http.StatusNotFound {
		t.Errorf("core /hooks/%s/lawpay: %d", modID, r.status)
	}
	for _, view := range []string{"invoice_payability", "matter_payability"} {
		if r := e.c.As(coretest.Staff).Do(http.MethodGet, "/api/v1/modules/"+modID+"/views/"+view+"?record_id=x", nil); r.Code == http.StatusOK {
			t.Errorf("view %s still served: %s", view, r.Body)
		}
	}
	for _, p := range []string{"/client/pay", "/matter/charge", "/matter/refund", "/matter", "/tab/reconciliation"} {
		if r := e.page(p, coretest.Staff, url.Values{"matter_id": {e.matter}}); r.status != http.StatusNotFound {
			t.Errorf("page %s: %d", p, r.status)
		}
	}
	for _, p := range []string{"/api/pay-intents", "/api/refunds", "/api/transactions"} {
		if r := e.api(http.MethodPost, p, coretest.Staff, map[string]any{"matter_id": e.matter, "amount_cents": 5000}); r.status != http.StatusNotFound && r.status != http.StatusMethodNotAllowed {
			t.Errorf("api %s: %d", p, r.status)
		}
	}
	setup := html.UnescapeString(e.c.Tab(coretest.Admin, modID, "setup", "").Body)
	if !strings.Contains(setup, "LawPay built into Togavsu") || !strings.Contains(setup, "LawPay dashboard") {
		t.Fatalf("setup tab doesn't point to the core's LawPay: %s", setup)
	}
	for _, word := range []string{"Take payment", "Refund", "Reconciliation"} {
		if strings.Contains(setup, word) {
			t.Errorf("setup offers %q", word)
		}
	}
}

// On the real core a signing exception shows on the agreements tab, the notification and
// widget link there, and an attorney resolves it with a note.
func TestCoreSigningExceptionsOnAgreements(t *testing.T) {
	e := newCoreEnv(t, "CORE-03", "CORE-07", "CORE-14")
	_, g := e.sent()
	e.ds.Script("pdf_fail", "pdf_fail", "pdf_fail", "pdf_fail")
	e.dsHook(e.ds.Complete(e.ds.Last().ID, e.clock.Now()))
	for range 3 {
		if _, err := e.server().Sweep(e.ctx); err != nil {
			t.Fatal(err)
		}
	}
	ex := e.openExceptions("signed_pdf_failed")
	if len(ex) != 1 || ex[0]["signing_id"] != g["id"] {
		t.Fatalf("exceptions %+v", ex)
	}
	if n := e.c.Count(`SELECT count(*) FROM core.notifications WHERE kind = $1 AND link LIKE $2`, modID+".exception",
		"%/modules/"+modID+"/agreements?kind=signed_pdf_failed%"); n == 0 {
		t.Fatal("no notification links to the agreements tab")
	}
	w := e.page("/widget/exceptions", coretest.Attorney, nil)
	if !strings.Contains(string(w.body), `href="/modules/`+modID+`/agreements?kind=signed_pdf_failed"`) {
		t.Fatalf("widget %s", w.body)
	}
	tab := html.UnescapeString(e.c.Tab(coretest.Attorney, modID, "agreements", "").Body)
	if !strings.Contains(tab, "Signing exceptions") || !strings.Contains(tab, "Resolve") {
		t.Fatalf("agreements tab %s", tab)
	}
	// Staff see and resolve signing exceptions like attorneys and admins.
	staffTab := html.UnescapeString(e.c.Tab(coretest.Staff, modID, "agreements", "").Body)
	if !strings.Contains(staffTab, "Signing exceptions") || !strings.Contains(staffTab, "Resolve") {
		t.Fatalf("staff agreements tab %s", staffTab)
	}
	if w := e.page("/widget/exceptions", coretest.Staff, nil); !strings.Contains(string(w.body), "kind=signed_pdf_failed") {
		t.Fatalf("staff widget %s", w.body)
	}
	r := e.form("/tab/resolve", coretest.Staff, url.Values{"exception_id": {ex[0]["id"].(string)}, "note": {"Filed by hand."}})
	if r.status != http.StatusOK {
		t.Fatalf("resolve %d %s", r.status, r.body)
	}
	if n := len(e.openExceptions("signed_pdf_failed")); n != 0 {
		t.Fatalf("still open: %d", n)
	}
}

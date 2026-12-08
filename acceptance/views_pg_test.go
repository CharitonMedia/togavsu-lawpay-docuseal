package acceptance

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"

	"github.com/CharitonMedia/togavsu-lawpay-docuseal/adapters"
	"github.com/CharitonMedia/togavsu-lawpay-docuseal/internal/coreitems"
)

// signTab opens the client's sign tab as who.
func (e *coreEnv) signTab(who, signing string) resp {
	e.t.Helper()
	return e.page("/client/sign", who, url.Values{"signing_request_id": {signing}, "return_to": {"/portal/client-portal/documents"}})
}

// MOD-PAY-49: signature_requests through a signing, and the sign tab.
func TestCoreModPay49(t *testing.T) {
	e := newCoreEnv(t, "CORE-07", "CORE-09", "CORE-10", "CORE-14")
	_, g := e.sent()
	file, id, sub := g["sent_file_id"].(string), g["id"].(string), e.ds.Last().ID
	status := func() any { return e.oneRow("signature_requests", file, coretest.ClientRole)["status"] }
	if s := status(); s != "awaiting_client" {
		t.Fatalf("sent %v", s)
	}
	tab := e.signTab(coretest.ClientRole, id)
	if tab.status != http.StatusOK || !strings.Contains(string(tab.body), `href="https://docuseal.invalid/s/`) || !strings.Contains(string(tab.body), `target="_blank"`) {
		t.Fatalf("sign tab %d %s", tab.status, tab.body)
	}
	// coretest has one client login, so the other-client 404 stays in the fake-core
	// suite (TestPGModPay49).
	e.dsHook(e.ds.Sign(sub, adapters.RoleClient, e.clock.Now()))
	if s := status(); s != "client_signed" {
		t.Fatalf("client signed %v", s)
	}
	e.dsHook(e.ds.Complete(sub, e.clock.Now().Add(time.Second)))
	if s := status(); s != "completed" {
		t.Fatalf("completed %v", s)
	}
	// The executed agreement stays active on its matter, so the void runs on a second one.
	a3 := e.draft(e.clientMatter("Sample v. Placeholder (second)"), "flat", 90000)
	g3 := e.api(http.MethodPost, "/api/agreements/"+a3+"/send", coretest.Staff, nil).json(t)
	file3 := g3["sent_file_id"].(string)
	var during any
	e.ds.OnArchive = func(string) { during = e.oneRow("signature_requests", file3, coretest.ClientRole)["status"] }
	e.api(http.MethodPost, "/api/signings/"+g3["id"].(string)+"/void", coretest.Staff, map[string]string{"reason": "Withdrawn"})
	e.ds.OnArchive = nil
	if during != "void" || e.oneRow("signature_requests", file3, coretest.ClientRole)["status"] != "void" {
		t.Fatalf("void %v", during)
	}
}

// MOD-PAY-49, the unshared part: a client can't read a signing whose file the firm
// stopped sharing; staff still can.
func TestCoreModPay49Unshared(t *testing.T) {
	e := newCoreEnv(t, "CORE-07", "CORE-09", "CORE-10", "CORE-14", coreitems.ViewFileSharing)
	_, g := e.sent()
	file := g["sent_file_id"].(string)
	e.c.Admin.Must(http.StatusOK, http.MethodPatch, "/api/v1/files/"+file, map[string]any{"shared_with_client": false})
	if rows := e.viewRows("signature_requests", file, coretest.ClientRole); len(rows) != 0 {
		t.Fatalf("unshared %+v", rows)
	}
	if rows := e.viewRows("signature_requests", file, coretest.Staff); len(rows) != 1 {
		t.Fatalf("staff %+v", rows)
	}
}

// MOD-PAY-50: reading a view without its approved scope is forbidden.
func TestCoreModPay50(t *testing.T) {
	e := newCoreEnv(t)
	agent := e.c.AgentToken(coretest.Staff, "matters:read")
	for _, view := range []string{"signature_requests"} {
		if r := agent.Do(http.MethodGet, "/api/v1/modules/"+modID+"/views/"+view+"?record_id=x", nil); r.Code != http.StatusForbidden {
			t.Fatalf("%s: %d %s", view, r.Code, r.Body)
		}
	}
}

// MOD-PAY-51: the awaiting-signature widget counts what the viewer can see; a walled
// matter is absent; the click-through opens the agreements tab filtered by state.
func TestCoreModPay51(t *testing.T) {
	e := newCoreEnv(t, "CORE-07", "CORE-14")
	_, a := e.sent()
	e.dsHook(e.ds.Sign(e.ds.Last().ID, adapters.RoleClient, e.clock.Now()))
	// The core allows one active fee agreement per matter, so the second one waiting
	// on the client is on a second matter.
	second := e.clientMatter("Sample v. Placeholder (second)")
	b := e.draft(second, "hourly", 200000)
	if r := e.api(http.MethodPost, "/api/agreements/"+b+"/send", coretest.Staff, nil); r.status != http.StatusOK {
		t.Fatalf("send b: %d %s", r.status, r.body)
	}
	walled := e.clientMatter("Sample v. Placeholder (walled)")
	c := e.draft(walled, "flat", 50000)
	if r := e.api(http.MethodPost, "/api/agreements/"+c+"/send", coretest.Staff, nil); r.status != http.StatusOK {
		t.Fatalf("send c: %d %s", r.status, r.body)
	}
	e.c.Wall(walled, e.c.Attorney)
	counts := func(who string) (any, any) {
		m := e.api(http.MethodGet, "/api/widgets/awaiting-signature", who, nil).json(t)["counts"].(map[string]any)
		return m["sent"], m["client_signed"]
	}
	if s, cs := counts(coretest.Staff); s != 1.0 || cs != 1.0 {
		t.Fatalf("staff %v %v", s, cs)
	}
	if s, cs := counts(coretest.Attorney); s != 2.0 || cs != 1.0 {
		t.Fatalf("attorney %v %v", s, cs)
	}
	w := e.page("/widget/awaiting-signature", coretest.Staff, nil)
	if !strings.Contains(string(w.body), `href="/modules/lawpay-docuseal/agreements?state=sent"`) ||
		!strings.Contains(string(w.body), `href="/modules/lawpay-docuseal/agreements?state=client_signed"`) {
		t.Fatalf("widget %s", w.body)
	}
	list := e.api(http.MethodGet, "/api/agreements?state=client_signed", coretest.Staff, nil).json(t)["data"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["id"] != a["id"] {
		t.Fatalf("filtered %+v", list)
	}
	if tab := e.page("/tab/agreements", coretest.Staff, url.Values{"state": {"sent"}}); tab.status != http.StatusOK || strings.Count(string(tab.body), "Awaiting client signature") != 1 {
		t.Fatalf("tab %s", tab.body)
	}
}

// MOD-PAY-53: decline and expiry.
func TestCoreModPay53(t *testing.T) {
	e := newCoreEnv(t, "CORE-03", "CORE-07", "CORE-14")
	declined, g := e.sent()
	file := g["sent_file_id"].(string)
	if !e.ds.Requests[0].ExpireAt.IsZero() || e.oneRow("signature_requests", file, coretest.ClientRole)["expires_at"] != nil {
		t.Fatal("expiry set with signing_expire_days 0")
	}
	e.dsHook(e.ds.Decline(e.ds.Last().ID, e.clock.Now()))
	if e.signingState(g["id"].(string)) != "declined" || e.oneRow("signature_requests", file, coretest.ClientRole)["status"] != "declined" {
		t.Fatalf("declined %s", e.signingState(g["id"].(string)))
	}
	if ex := e.openExceptions("signing_error"); len(ex) != 1 {
		t.Fatalf("exceptions %+v", ex)
	}
	if got := e.noteUsers(modID + ".exception"); !got[coretest.Attorney] {
		t.Fatalf("notified %v", got)
	}
	e.setting("signing_expire_days", "30")
	// The next draft on the matter voids the declined agreement in the core, which keeps
	// one active agreement per matter.
	a2 := e.draft(e.matter, "flat", 90000)
	if fa := e.feeAgreement(declined); fa["status"] != "void" || fa["void_reason"] != "The client declined to sign." {
		t.Fatalf("declined agreement %+v", fa)
	}
	g2 := e.api(http.MethodPost, "/api/agreements/"+a2+"/send", coretest.Staff, nil).json(t)
	want := e.clock.Now().AddDate(0, 0, 30)
	if got := e.ds.Requests[1].ExpireAt; !got.Equal(want) {
		t.Fatalf("expire_at %v, want %v", got, want)
	}
	file2 := g2["sent_file_id"].(string)
	if exp := e.oneRow("signature_requests", file2, coretest.ClientRole)["expires_at"]; exp != float64(want.Unix()) {
		t.Fatalf("view expires_at %v", exp)
	}
	e.dsHook(e.ds.Expire(e.ds.Last().ID, e.clock.Now()))
	if e.signingState(g2["id"].(string)) != "expired" || e.oneRow("signature_requests", file2, coretest.ClientRole)["status"] != "expired" {
		t.Fatalf("expired %s", e.signingState(g2["id"].(string)))
	}
}

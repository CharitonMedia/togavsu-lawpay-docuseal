package acceptance

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"

	"github.com/CharitonMedia/togavsu-lawpay-docuseal/fake"
)

// portalAccess makes contact a client party on the matter too, since the core gives
// portal access only to clients, and gives them client portal access as staff do.
func (d *docEnv) portalAccess(contact string) {
	d.t.Helper()
	d.c.Admin.Must(http.StatusCreated, http.MethodPost, "/api/v1/matter-parties", map[string]any{"matter_id": d.matter, "contact_id": contact, "role": "client"})
	d.c.Staff.Must(http.StatusOK, http.MethodPost, "/api/v1/client-access", map[string]any{"contact_id": contact})
}

// signingText reports whether a texted signing link went as sms.send.v1 asks: link_kind
// signature and link_id the request, with {link} in the body for texting to fill from
// CORE-42, and never the DocuSeal link.
func signingText(c textCall, request string) bool {
	body := fmt.Sprint(c.Input["body"])
	return c.Input["link_kind"] == "signature" && c.Input["link_id"] == request && strings.Contains(body, "{link}") &&
		!strings.Contains(body, fake.Host) && !strings.Contains(body, "/s/")
}

// MOD-SIG-05 with CORE-42 kind signature: a signer whose link goes only by text signs in
// the client portal, exactly as a portal signer does. The text carries the portal page,
// the signer has a row in the signature_requests view the core's page reads, and the
// Sign tab opens their slot only with a signed-in client's context. Another client, a
// finished, voided or expired request, and a viewer with no portal sign-in get no link.
func TestCoreModSig05TextSignerPortal(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro", texting: true})
	pdf := d.upload(d.c.Staff, d.matter, "Letter.pdf", "application/pdf", []byte(sigPDF))
	fields := []map[string]any{placed("s1", "signature", 1, 0.1, 0.8)}
	link := "https://" + fake.Host + "/s/"
	textOnly := func(title, contact string, extra map[string]any) (map[string]any, string) {
		t.Helper()
		body := map[string]any{"file_id": pdf, "title": title, "signers": []map[string]any{
			{"role": "Signer", "contact_id": contact, "deliver_by": []string{"text"}}}, "fields": fields}
		for k, v := range extra {
			body[k] = v
		}
		g := d.sendDoc(body)
		return g, d.docuseal().Last().ID
	}
	sign := func(who, id string) resp {
		t.Helper()
		return d.page("/client/sign", who, url.Values{"signing_request_id": {id}})
	}
	noLink := func(what string, r resp, status int, words string) {
		t.Helper()
		if r.status != status || strings.Contains(string(r.body), link) || !strings.Contains(string(r.body), words) {
			t.Fatalf("%s: %d %s", what, r.status, r.body)
		}
	}
	row := func(file, who string) map[string]any {
		t.Helper()
		return d.oneRow("signature_requests", file, who)
	}

	// A texted link opens in the portal, so a text-only signer without portal access is
	// refused before anything goes to DocuSeal or texting.
	before := len(d.docuseal().Submissions())
	r := d.api(http.MethodPost, "/api/requests", coretest.Staff, map[string]any{"matter_id": d.matter, "file_id": pdf, "signers": []map[string]any{
		{"role": "Opposing party", "contact_id": d.taylor, "deliver_by": []string{"text"}}}, "fields": fields})
	if r.status != http.StatusUnprocessableEntity || r.str(t, "code") != "no_portal_access" ||
		r.str(t, "message") != "Taylor Placeholder has no client portal access. A texted signing link opens in the client portal, "+
			"so give Taylor Placeholder portal access first or send the link by email." {
		t.Fatalf("text-only signer without portal access: %d %s", r.status, r.body)
	}
	if len(d.docuseal().Submissions()) != before || len(d.textsTo(d.taylor)) != 0 {
		t.Fatal("a signer who can't open the texted link was sent it")
	}

	// The text-only client: the text carries the portal page, the view has their row,
	// and the Sign tab opens DocuSeal for them once they're signed in to the portal.
	g, sub := textOnly("Settlement agreement", d.avery, nil)
	id, file := jsonStr(t, g, "id"), jsonStr(t, g, "sent_file_id")
	if texts := d.textsTo(d.avery); len(texts) != 1 || !signingText(texts[0], id) || texts[0].Input["kind"] != "link_notice" {
		t.Fatalf("texts %+v", texts)
	}
	if got := row(file, coretest.ClientRole); got["signing_request_id"] != id || got["signer_contact_id"] != d.avery ||
		got["matter_id"] != d.matter || got["status"] != "awaiting_client" {
		t.Fatalf("view row %+v", got)
	}
	if page := sign(coretest.ClientRole, id); page.status != http.StatusOK || !strings.Contains(string(page.body), link) ||
		!strings.Contains(string(page.body), "Settlement agreement is ready to sign") {
		t.Fatalf("sign tab: %d %s", page.status, page.body)
	}
	// Never without the portal sign-in: no context token, or a staff user's.
	if r := d.send(http.MethodGet, d.modURL()+"/client/sign?signing_request_id="+url.QueryEscape(id), nil, nil); r.status == http.StatusOK ||
		strings.Contains(string(r.body), link) {
		t.Fatalf("sign tab with no sign-in: %d %s", r.status, r.body)
	}
	if r := sign(coretest.Staff, id); r.status == http.StatusOK || strings.Contains(string(r.body), link) {
		t.Fatalf("sign tab as staff: %d %s", r.status, r.body)
	}
	// A reminder text carries the same portal page.
	d.clock.Advance(3 * 24 * time.Hour)
	d.sweep()
	if texts := d.textsTo(d.avery); len(texts) != 2 || !signingText(texts[1], id) || texts[1].Input["kind"] != "reminder" {
		t.Fatalf("reminder texts %+v", texts)
	}

	// Another client: Taylor, with portal access, is the only signer, by text. Taylor has
	// a row; Avery, signed in, is refused.
	d.portalAccess(d.taylor)
	g2, _ := textOnly("Release", d.taylor, nil)
	id2 := jsonStr(t, g2, "id")
	if texts := d.textsTo(d.taylor); len(texts) != 1 || !signingText(texts[0], id2) {
		t.Fatalf("Taylor's texts %+v", texts)
	}
	if got := row(jsonStr(t, g2, "sent_file_id"), coretest.Staff); got["signer_contact_id"] != d.taylor || got["status"] != "awaiting_client" {
		t.Fatalf("Taylor's view row %+v", got)
	}
	if r := sign(coretest.ClientRole, id2); r.status != http.StatusNotFound || strings.Contains(string(r.body), link) {
		t.Fatalf("another client's request: %d %s", r.status, r.body)
	}

	// Finished: once the signer signs, the view reads completed, the tab offers no link,
	// and the executed copy is shared with the client as for a portal signer.
	d.hook(d.docuseal().Sign(sub, "Signer", d.clock.Now()))
	done := d.request(id)
	if done["status"] != "completed" || row(file, coretest.ClientRole)["status"] != "completed" {
		t.Fatalf("completed %+v", done)
	}
	noLink("finished request", sign(coretest.ClientRole, id), http.StatusOK, "Status:")
	if f := d.c.Admin.Must(http.StatusOK, http.MethodGet, "/api/v1/files/"+jsonStr(t, done, "executed_file_id"), nil); f.JSON["shared_with_client"] != true {
		t.Fatalf("executed copy not shared: %s", f.Body)
	}

	// Voided: the view reads void and the tab offers no link.
	g3, _ := textOnly("Lease", d.avery, nil)
	id3 := jsonStr(t, g3, "id")
	if r := d.api(http.MethodPost, "/api/requests/"+id3+"/void", coretest.Staff, map[string]any{"reason": "Terms changed"}); r.status != http.StatusOK {
		t.Fatalf("void: %d %s", r.status, r.body)
	}
	if got := row(jsonStr(t, g3, "sent_file_id"), coretest.ClientRole); got["status"] != "void" {
		t.Fatalf("voided view row %+v", got)
	}
	noLink("voided request", sign(coretest.ClientRole, id3), http.StatusOK, "Status:")

	// Expired: past its expiry the tab offers no link even before DocuSeal says so, and
	// after DocuSeal's webhook the view reads expired.
	g4, sub4 := textOnly("Waiver", d.avery, map[string]any{"expire_days": 1})
	id4, file4 := jsonStr(t, g4, "id"), jsonStr(t, g4, "sent_file_id")
	if page := sign(coretest.ClientRole, id4); page.status != http.StatusOK || !strings.Contains(string(page.body), link) {
		t.Fatalf("sign tab before expiry: %d %s", page.status, page.body)
	}
	d.clock.Advance(25 * time.Hour)
	if exp, ok := row(file4, coretest.ClientRole)["expires_at"].(float64); !ok || int64(exp) > d.clock.Now().Unix() {
		t.Fatalf("view expires_at %v", exp)
	}
	noLink("lapsed request", sign(coretest.ClientRole, id4), http.StatusOK, "This signing link has expired. Contact the firm for a new one.")
	d.hook(d.docuseal().Expire(sub4, d.clock.Now()))
	if got := row(file4, coretest.ClientRole); got["status"] != "expired" {
		t.Fatalf("expired view row %+v", got)
	}
	noLink("expired request", sign(coretest.ClientRole, id4), http.StatusOK, "Status:")
}

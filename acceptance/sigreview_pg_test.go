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

// Review fixes for texted signing links (PR 14): only a client party on the matter with
// portal access signs in the portal, the Sign tab asks the core whether the viewer may
// read the request, a request sent before the upgrade sends no text that leads nowhere,
// signature.request.v1 drops a text it can't send instead of refusing, and a portal
// signer's email carries the portal sign link.

// Notes kept on a signer whose text didn't go.
const (
	noteNoPortalText = "The text wasn't sent: this signer has no client portal access on this matter, and a texted signing link opens in the client portal."
	noteTextNoAccess = noteNoPortalText + " Send it by email, or give this person client portal access and send it again."
	noteBeforePortal = "The text wasn't sent: this request was sent before signing links by text opened in the client portal. " +
		"Send it by email, or give this person client portal access and send it again."
)

// mailsWith counts the core's mails to contact's primary email whose body holds part.
func (d *docEnv) mailsWith(contact, part string) int {
	d.t.Helper()
	r := d.c.Admin.Must(http.StatusOK, http.MethodGet, "/api/v1/contact-emails?contact_id="+url.QueryEscape(contact), nil)
	rows := list(r.JSON)
	if len(rows) == 0 {
		d.t.Fatalf("contact %s has no email", contact)
	}
	return d.c.Count(`SELECT count(*) FROM core.mail_outbox WHERE to_address = $1 AND strpos(body, $2) > 0`, fmt.Sprint(rows[0]["email"]), part)
}

// noteOf is a request's signer's delivery note.
func (d *docEnv) noteOf(id, role string) string {
	d.t.Helper()
	n, _ := signer(d.t, d.request(id), role)["delivery_note"].(string)
	return n
}

// Review fix 1: a signer gets the link by text or in the portal only as a client party
// on this matter. Portal access the contact has as a client on another matter doesn't
// count, since the core lets them read this matter's files only as its client.
func TestCoreModSig05TextNeedsClientParty(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro", texting: true})
	// Taylor is the opposing party here and a client with portal access on another matter.
	other := jsonStr(t, d.c.Admin.Must(http.StatusCreated, http.MethodPost, "/api/v1/matters", map[string]any{"name": "Placeholder estate",
		"practice_area_id": d.c.PracticeArea, "billing_type": "hourly", "responsible_attorney_user_id": d.c.Attorney.ID}).JSON, "id")
	d.c.Admin.Must(http.StatusCreated, http.MethodPost, "/api/v1/matter-parties", map[string]any{"matter_id": other, "contact_id": d.taylor,
		"role": "client", "primary": true})
	d.c.Staff.Must(http.StatusOK, http.MethodPost, "/api/v1/client-access", map[string]any{"contact_id": d.taylor})
	if a := d.c.Staff.Must(http.StatusOK, http.MethodGet, "/api/v1/client-access?contact_id="+url.QueryEscape(d.taylor), nil); a.JSON["active"] != true {
		t.Fatalf("Taylor's access %s", a.Body)
	}
	// The send screen doesn't call that portal access on this matter.
	opts := d.api(http.MethodGet, "/api/send-options?matter_id="+d.matter, coretest.Staff, nil).json(t)
	for _, it := range opts["parties"].([]any) {
		p := it.(map[string]any)
		if p["contact_id"] == d.taylor && (p["portal_access"] != false || p["kind"] != "other") {
			t.Fatalf("send options show Taylor %+v", p)
		}
	}
	pdf := d.upload(d.c.Staff, d.matter, "Letter.pdf", "application/pdf", []byte(sigPDF))
	fields := []map[string]any{placed("s1", "signature", 1, 0.1, 0.8)}
	before := len(d.docuseal().Submissions())
	for _, ways := range [][]string{{"text"}, {"email", "text"}, {"portal"}} {
		r := d.api(http.MethodPost, "/api/requests", coretest.Staff, map[string]any{"matter_id": d.matter, "file_id": pdf, "signers": []map[string]any{
			{"role": "Opposing party", "contact_id": d.taylor, "deliver_by": ways}}, "fields": fields})
		want := "Taylor Placeholder has no client portal access. A texted signing link opens in the client portal, " +
			"so give Taylor Placeholder portal access first or send the link by email."
		if ways[0] == "portal" {
			want = "Taylor Placeholder has no client portal access, so the link can't go to the portal."
		}
		if r.status != http.StatusUnprocessableEntity || r.str(t, "code") != "no_portal_access" || r.str(t, "message") != want {
			t.Fatalf("%v for a party who isn't a client here: %d %s", ways, r.status, r.body)
		}
	}
	if len(d.docuseal().Submissions()) != before || len(d.textsTo(d.taylor)) != 0 {
		t.Fatal("a signer who isn't a client on the matter was sent a portal link")
	}
	// By email alone Taylor still signs, and nothing is shared with the client.
	g := d.sendDoc(map[string]any{"file_id": pdf, "signers": []map[string]any{
		{"role": "Opposing party", "contact_id": d.taylor, "deliver_by": []string{"email"}}}, "fields": fields})
	if g["sent_file_id"] != nil {
		t.Fatalf("an email-only request shared a copy %+v", g)
	}
}

// Review fix 2: the Sign tab hands out the DocuSeal link only when the core lets the
// signed-in client read the request's shared copy. A wall on the matter (or anything
// else that stops the read, such as a closed matter's access window) leaves no link.
func TestCoreModSig05SignTabAsksCore(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro", texting: true})
	pdf := d.upload(d.c.Staff, d.matter, "Letter.pdf", "application/pdf", []byte(sigPDF))
	g := d.sendDoc(map[string]any{"file_id": pdf, "title": "Settlement agreement", "signers": []map[string]any{
		{"role": "Client", "contact_id": d.avery, "deliver_by": []string{"text"}}}, "fields": []map[string]any{placed("s1", "signature", 1, 0.1, 0.8)}})
	id := jsonStr(t, g, "id")
	link := "https://" + fake.Host + "/s/"
	sign := func() resp {
		return d.page("/client/sign", coretest.ClientRole, url.Values{"signing_request_id": {id}})
	}
	if r := sign(); r.status != http.StatusOK || !strings.Contains(string(r.body), link) {
		t.Fatalf("sign tab: %d %s", r.status, r.body)
	}
	d.c.Wall(d.matter, d.c.Attorney)
	if r := sign(); r.status != http.StatusNotFound || strings.Contains(string(r.body), link) {
		t.Fatalf("sign tab on a walled matter: %d %s", r.status, r.body)
	}
	d.c.Wall(d.matter)
	if r := sign(); r.status != http.StatusOK || !strings.Contains(string(r.body), link) {
		t.Fatalf("sign tab once the wall is lifted: %d %s", r.status, r.body)
	}
}

// Review fix 3: a request sent before texted links opened in the portal may have no
// shared copy, or a text signer who isn't a client party; a signer may also lose portal
// access. A resend or reminder then sends no text that leads nowhere: the signer keeps
// a plain note and the email goes as before, with the DocuSeal link.
func TestCoreModSig05TextBeforeUpgrade(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro", texting: true})
	pdf := d.upload(d.c.Staff, d.matter, "Letter.pdf", "application/pdf", []byte(sigPDF))
	link := "https://" + fake.Host + "/s/"
	refused := func(sid string) int {
		return d.count(`SELECT count(*) FROM signer_deliveries WHERE signer_id = $1 AND channel = 'text' AND status = 'refused' AND code = 'no_portal_access'`, sid)
	}

	// A request from before the upgrade has neither a shared copy nor a saved sharing decision.
	g := d.sendDoc(map[string]any{"file_id": pdf, "title": "Old letter", "signers": []map[string]any{
		{"role": "Client", "contact_id": d.avery, "deliver_by": []string{"email", "text"}}},
		"fields": []map[string]any{placed("s1", "signature", 1, 0.1, 0.8)}, "reminders": map[string]any{"every_days": 3, "max": 3}})
	id, sid := jsonStr(t, g, "id"), jsonStr(t, signer(t, g, "Client"), "id")
	if len(d.textsTo(d.avery)) != 1 {
		t.Fatalf("first link texts %+v", d.textsTo(d.avery))
	}
	if _, err := d.mdb.Exec(`UPDATE document_requests SET sent_file_id = NULL, share_executed_with_client = false WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if r := d.api(http.MethodPost, "/api/requests/"+id+"/signers/"+sid+"/resend", coretest.Staff, nil); r.status != http.StatusOK {
		t.Fatalf("resend: %d %s", r.status, r.body)
	}
	if n := len(d.textsTo(d.avery)); n != 1 || d.noteOf(id, "Client") != noteBeforePortal+" The email still went." ||
		d.sent(sid, "email", "resend") != 1 || refused(sid) != 1 || d.mailsWith(d.avery, link) != 1 {
		t.Fatalf("resend of an old request: %d texts, note %q", n, d.noteOf(id, "Client"))
	}
	d.clock.Advance(3 * 24 * time.Hour)
	d.sweep()
	if n := len(d.textsTo(d.avery)); n != 1 || d.sent(sid, "email", "reminder") != 1 || refused(sid) != 2 {
		t.Fatalf("reminder of an old request: %d texts", n)
	}
	if r := d.page("/client/sign", coretest.ClientRole, url.Values{"signing_request_id": {id}}); r.status != http.StatusNotFound {
		t.Fatalf("sign tab of an old request: %d %s", r.status, r.body)
	}
	// Signed, the executed copy isn't shared with the client: no portal signer had a page.
	d.hook(d.docuseal().Sign(d.docuseal().Last().ID, "Client", d.clock.Now()))
	done := d.request(id)
	if f := d.c.Admin.Must(http.StatusOK, http.MethodGet, "/api/v1/files/"+jsonStr(t, done, "executed_file_id"), nil); f.JSON["shared_with_client"] != false {
		t.Fatalf("executed copy of an old request shared: %s", f.Body)
	}

	// A text signer who isn't a client party, from before the check at send.
	g = d.sendDoc(map[string]any{"file_id": pdf, "order": "all_at_once", "signers": []map[string]any{
		{"role": "Client", "contact_id": d.avery, "deliver_by": []string{"portal"}},
		{"role": "Opposing party", "contact_id": d.taylor, "deliver_by": []string{"email"}}},
		"fields": []map[string]any{placed("s1", "signature", 1, 0.1, 0.8), placed("s2", "signature", 1, 0.5, 0.8)}})
	id, sid = jsonStr(t, g, "id"), jsonStr(t, signer(t, g, "Opposing party"), "id")
	if _, err := d.mdb.Exec(`UPDATE signers SET deliver_by = ARRAY['email', 'text'] WHERE id = $1`, sid); err != nil {
		t.Fatal(err)
	}
	if r := d.api(http.MethodPost, "/api/requests/"+id+"/signers/"+sid+"/resend", coretest.Staff, nil); r.status != http.StatusOK {
		t.Fatalf("resend: %d %s", r.status, r.body)
	}
	if n := len(d.textsTo(d.taylor)); n != 0 || d.noteOf(id, "Opposing party") != noteBeforePortal+" The email still went." ||
		d.sent(sid, "email", "resend") != 1 || refused(sid) != 1 {
		t.Fatalf("resend to a text signer who isn't a client: %d texts, note %q", n, d.noteOf(id, "Opposing party"))
	}

	// A client whose portal access ended since the send.
	g = d.sendDoc(map[string]any{"file_id": pdf, "title": "Lease", "signers": []map[string]any{
		{"role": "Client", "contact_id": d.avery, "deliver_by": []string{"email", "text"}}},
		"fields": []map[string]any{placed("s1", "signature", 1, 0.1, 0.8)}})
	id, sid = jsonStr(t, g, "id"), jsonStr(t, signer(t, g, "Client"), "id")
	texts := len(d.textsTo(d.avery))
	acc := d.c.Staff.Must(http.StatusOK, http.MethodGet, "/api/v1/client-access?contact_id="+url.QueryEscape(d.avery), nil)
	d.c.Staff.Must(http.StatusOK, http.MethodPost, "/api/v1/client-access/"+jsonStr(t, acc.JSON, "user_id")+"/deactivate", nil)
	if r := d.api(http.MethodPost, "/api/requests/"+id+"/signers/"+sid+"/resend", coretest.Staff, nil); r.status != http.StatusOK {
		t.Fatalf("resend: %d %s", r.status, r.body)
	}
	if n := len(d.textsTo(d.avery)); n != texts || d.noteOf(id, "Client") != noteTextNoAccess+" The email still went." ||
		d.sent(sid, "email", "resend") != 1 || refused(sid) != 1 {
		t.Fatalf("resend after access ended: %d texts, note %q", n-texts, d.noteOf(id, "Client"))
	}
}

// Review fix 4: signature.request.v1 keeps its word that a text never stops the email.
// A text for a signer who can't open the portal page is dropped with a note on the
// signer and the email goes; a text-only signer gets the link by email instead. The
// staff screens still refuse, so the sender can fix it (TestCoreModSig05TextNeedsClientParty).
func TestCoreDocSigContractTextWithoutPortal(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro", texting: true, consumer: true})
	pdf := d.upload(d.c.Staff, d.matter, "Letter.pdf", "application/pdf", []byte(sigPDF))
	fields := []map[string]any{placed("s1", "signature", 1, 0.1, 0.8)}
	for _, c := range []struct {
		ways []string
		note string
	}{
		{[]string{"email", "text"}, noteNoPortalText + " The email still goes."},
		{[]string{"text"}, noteNoPortalText + " The link goes by email instead."},
	} {
		ans := d.contractCall("create", coretest.Staff, d.matter, map[string]any{"matter_id": d.matter, "file_id": pdf, "title": "Letter",
			"signers": []map[string]any{{"role": "other", "contact_id": d.taylor, "order": 1, "deliver_by": c.ways}}, "fields": fields})
		if ans["ok"] != true {
			t.Fatalf("contract create %v: %+v", c.ways, ans)
		}
		id := jsonStr(t, ans["result"].(map[string]any), "signature_request_id")
		g := d.request(id)
		sg := signer(t, g, "Other")
		if fmt.Sprint(sg["deliver_by"]) != "[email]" || sg["delivery_note"] != c.note || d.sent(jsonStr(t, sg, "id"), "email", "link") != 1 ||
			g["sent_file_id"] != nil {
			t.Fatalf("contract create %v: %+v", c.ways, g)
		}
		// A resend keeps the note.
		if r := d.contractCall("resend", coretest.Staff, d.matter, map[string]any{"signature_request_id": id}); r["ok"] != true ||
			d.noteOf(id, "Other") != c.note {
			t.Fatalf("contract resend %v: %+v note %q", c.ways, r, d.noteOf(id, "Other"))
		}
	}
	if n := len(d.textsTo(d.taylor)); n != 0 {
		t.Fatalf("%d texts to a signer without portal access", n)
	}
}

// Review fix 5: a contact who signs in the portal because their link goes by text gets
// the portal's sign link by email too, never the DocuSeal link.
func TestCoreModSig05PortalEmailForTextSigner(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro", texting: true})
	pdf := d.upload(d.c.Staff, d.matter, "Letter.pdf", "application/pdf", []byte(sigPDF))
	g := d.sendDoc(map[string]any{"file_id": pdf, "title": "Settlement agreement", "signers": []map[string]any{
		{"role": "Client", "contact_id": d.avery, "deliver_by": []string{"email", "text"}}}, "fields": []map[string]any{placed("s1", "signature", 1, 0.1, 0.8)}})
	id, sid := jsonStr(t, g, "id"), jsonStr(t, signer(t, g, "Client"), "id")
	if r := d.api(http.MethodPost, "/api/requests/"+id+"/signers/"+sid+"/resend", coretest.Staff, nil); r.status != http.StatusOK {
		t.Fatalf("resend: %d %s", r.status, r.body)
	}
	portal := "/portal/" + modID + "/sign?signing_request_id=" + id
	if d.sent(sid, "email", "link") != 1 || d.sent(sid, "email", "resend") != 1 || d.mailsWith(d.avery, portal) != 2 ||
		d.mailsWith(d.avery, fake.Host) != 0 {
		t.Fatalf("emails: %d with the portal link, %d with DocuSeal's", d.mailsWith(d.avery, portal), d.mailsWith(d.avery, fake.Host))
	}
}

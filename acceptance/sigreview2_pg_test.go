package acceptance

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"

	lawpaydocuseal "github.com/CharitonMedia/togavsu-lawpay-docuseal"
	"github.com/CharitonMedia/togavsu-lawpay-docuseal/fake"
)

// Second review of texted signing links (PR 14): a reminder, which runs as the module
// and can't read client access, sends no text to a signer migration 0010 marked; the
// portal counts only for a client party on the matter; and notify_client_by_portal adds
// the portal only for one.

// notePortalNotClient is kept on a signer with the portal ticked who doesn't sign there.
const notePortalNotClient = "The link wasn't put in the client portal: only a client party on this matter signs there, " +
	"on a request whose copy was shared for the portal."

// upgrade runs migration 0010 again over the module's rows as they are now, as the
// upgrade does over rows a request made before it.
func (d *docEnv) upgrade() {
	d.t.Helper()
	files, err := lawpaydocuseal.Files()
	if err != nil {
		d.t.Fatal(err)
	}
	if _, err := d.mdb.Exec(`ALTER TABLE signers DROP COLUMN text_before_portal`); err != nil {
		d.t.Fatal(err)
	}
	if _, err := d.mdb.Exec(string(files["migrations/0010_text_signers.sql"])); err != nil {
		d.t.Fatal(err)
	}
}

// Second review fix 1: a request sent before the upgrade, where a co-signer signs in the
// portal (so it has a shared copy) and a client party ticked for email and text has no
// portal access. The upgrade marks that signer, so a reminder sends no text and its email
// carries the DocuSeal link with the note. A staff resend reads access: no access keeps
// the mark; access given, the text goes, the mark is cleared and reminders text again.
func TestCoreModSig05ReminderMarkedBeforeUpgrade(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro", texting: true})
	// Taylor is a client party here too, without client portal access.
	d.c.Admin.Must(http.StatusCreated, http.MethodPost, "/api/v1/matter-parties", map[string]any{"matter_id": d.matter, "contact_id": d.taylor, "role": "client"})
	pdf := d.upload(d.c.Staff, d.matter, "Letter.pdf", "application/pdf", []byte(sigPDF))
	g := d.sendDoc(map[string]any{"file_id": pdf, "title": "Old letter", "order": "all_at_once", "signers": []map[string]any{
		{"role": "Client", "contact_id": d.avery, "deliver_by": []string{"portal"}},
		{"role": "Co-client", "contact_id": d.taylor, "deliver_by": []string{"email"}}},
		"fields":    []map[string]any{placed("s1", "signature", 1, 0.1, 0.8), placed("s2", "signature", 1, 0.5, 0.8)},
		"reminders": map[string]any{"every_days": 3, "max": 3}})
	id, sid := jsonStr(t, g, "id"), jsonStr(t, signer(t, g, "Co-client"), "id")
	if g["sent_file_id"] == nil || signer(t, g, "Co-client")["kind"] != "client" {
		t.Fatalf("request %+v", g)
	}
	// Before the upgrade the text went with no portal check.
	if _, err := d.mdb.Exec(`UPDATE signers SET deliver_by = ARRAY['email', 'text'] WHERE id = $1`, sid); err != nil {
		t.Fatal(err)
	}
	d.upgrade()
	if d.count(`SELECT count(*) FROM signers WHERE request_id = $1 AND text_before_portal`, id) != 1 ||
		d.text(`SELECT text_before_portal::TEXT FROM signers WHERE id = $1`, sid) != "true" {
		t.Fatal("the upgrade didn't mark the open text signer alone")
	}
	docuseal, portal := "https://"+fake.Host+"/s/", "Sign in to the client portal"
	refused := func() int {
		return d.count(`SELECT count(*) FROM signer_deliveries WHERE signer_id = $1 AND channel = 'text' AND status = 'refused'`, sid)
	}

	d.clock.Advance(3 * 24 * time.Hour)
	d.sweep()
	if n := len(d.textsTo(d.taylor)); n != 0 || d.sent(sid, "email", "reminder") != 1 || refused() != 1 ||
		d.mailsWith(d.taylor, docuseal) != 2 || d.mailsWith(d.taylor, portal) != 0 || d.noteOf(id, "Co-client") != noteBeforePortal+" The email still went." {
		t.Fatalf("reminder to a marked signer: %d texts, %d DocuSeal mails, %d portal mails, note %q", n, d.mailsWith(d.taylor, docuseal),
			d.mailsWith(d.taylor, portal), d.noteOf(id, "Co-client"))
	}

	// A staff resend reads access: none, so no text, and the mark stays.
	if r := d.api(http.MethodPost, "/api/requests/"+id+"/signers/"+sid+"/resend", coretest.Staff, nil); r.status != http.StatusOK {
		t.Fatalf("resend: %d %s", r.status, r.body)
	}
	if n := len(d.textsTo(d.taylor)); n != 0 || d.noteOf(id, "Co-client") != noteTextNoAccess+" The email still went." ||
		d.mailsWith(d.taylor, docuseal) != 3 || d.text(`SELECT text_before_portal::TEXT FROM signers WHERE id = $1`, sid) != "true" {
		t.Fatalf("resend without access: %d texts, note %q", n, d.noteOf(id, "Co-client"))
	}

	// Access given: the resend texts, the email carries the portal link, the mark is
	// cleared, and the next reminder texts too.
	d.c.Staff.Must(http.StatusOK, http.MethodPost, "/api/v1/client-access", map[string]any{"contact_id": d.taylor})
	if r := d.api(http.MethodPost, "/api/requests/"+id+"/signers/"+sid+"/resend", coretest.Staff, nil); r.status != http.StatusOK {
		t.Fatalf("resend: %d %s", r.status, r.body)
	}
	if texts := d.textsTo(d.taylor); len(texts) != 1 || !signingText(texts[0], id) || d.mailsWith(d.taylor, portal) != 1 ||
		d.text(`SELECT text_before_portal::TEXT FROM signers WHERE id = $1`, sid) != "false" || d.noteOf(id, "Co-client") != "" {
		t.Fatalf("resend with access: texts %+v, note %q", texts, d.noteOf(id, "Co-client"))
	}
	d.clock.Advance(3 * 24 * time.Hour)
	d.sweep()
	if texts := d.textsTo(d.taylor); len(texts) != 2 || texts[1].Input["kind"] != "reminder" || d.sent(sid, "text", "reminder") != 1 {
		t.Fatalf("reminder after the mark was cleared: %+v", texts)
	}
}

// Second review fix 2: a signer with the portal ticked who isn't a client party on the
// matter (from before the check at the send) can't open the Sign tab, so their email
// carries the DocuSeal link and the portal isn't counted sent.
func TestCoreModSig05PortalNeedsClientParty(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	pdf := d.upload(d.c.Staff, d.matter, "Letter.pdf", "application/pdf", []byte(sigPDF))
	g := d.sendDoc(map[string]any{"file_id": pdf, "order": "all_at_once", "signers": []map[string]any{
		{"role": "Client", "contact_id": d.avery, "deliver_by": []string{"portal"}},
		{"role": "Opposing party", "contact_id": d.taylor, "deliver_by": []string{"email"}}},
		"fields": []map[string]any{placed("s1", "signature", 1, 0.1, 0.8), placed("s2", "signature", 1, 0.5, 0.8)}})
	id, sid := jsonStr(t, g, "id"), jsonStr(t, signer(t, g, "Opposing party"), "id")
	if _, err := d.mdb.Exec(`UPDATE signers SET deliver_by = ARRAY['email', 'portal'] WHERE id = $1`, sid); err != nil {
		t.Fatal(err)
	}
	if r := d.api(http.MethodPost, "/api/requests/"+id+"/signers/"+sid+"/resend", coretest.Staff, nil); r.status != http.StatusOK {
		t.Fatalf("resend: %d %s", r.status, r.body)
	}
	docuseal := "https://" + fake.Host + "/s/"
	if d.mailsWith(d.taylor, docuseal) != 2 || d.mailsWith(d.taylor, "/portal/"+modID+"/sign") != 0 || d.sent(sid, "portal", "resend") != 0 ||
		d.count(`SELECT count(*) FROM signer_deliveries WHERE signer_id = $1 AND channel = 'portal' AND status = 'refused' AND code = 'not_client_party'`, sid) != 1 ||
		d.noteOf(id, "Opposing party") != notePortalNotClient+" The email still went." {
		t.Fatalf("resend to a portal signer who isn't a client: %d DocuSeal mails, note %q", d.mailsWith(d.taylor, docuseal), d.noteOf(id, "Opposing party"))
	}
	if r := d.page("/client/sign", coretest.ClientRole, url.Values{"signing_request_id": {id}}); r.status != http.StatusOK {
		t.Fatalf("the client's own Sign tab: %d %s", r.status, r.body)
	}
}

// Second review fix 3: notify_client_by_portal adds the portal for a client-role signer
// only when the contact is a client party on this matter with portal access. Access as a
// client on another matter doesn't count, and the request goes by email instead of being
// refused.
func TestCoreDocSigContractPortalDefaultClientParty(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro", consumer: true})
	// Taylor is the opposing party here and a client with portal access on another matter.
	other := jsonStr(t, d.c.Admin.Must(http.StatusCreated, http.MethodPost, "/api/v1/matters", map[string]any{"name": "Placeholder estate",
		"practice_area_id": d.c.PracticeArea, "billing_type": "hourly", "responsible_attorney_user_id": d.c.Attorney.ID}).JSON, "id")
	d.c.Admin.Must(http.StatusCreated, http.MethodPost, "/api/v1/matter-parties", map[string]any{"matter_id": other, "contact_id": d.taylor,
		"role": "client", "primary": true})
	d.c.Staff.Must(http.StatusOK, http.MethodPost, "/api/v1/client-access", map[string]any{"contact_id": d.taylor})
	pdf := d.upload(d.c.Staff, d.matter, "Letter.pdf", "application/pdf", []byte(sigPDF))
	ans := d.contractCall("create", coretest.Staff, d.matter, map[string]any{"matter_id": d.matter, "file_id": pdf, "title": "Letter",
		"notify_client_by_portal": true, "signers": []map[string]any{
			{"role": "client", "contact_id": d.avery, "order": 1}, {"role": "client", "contact_id": d.taylor, "order": 1}},
		"fields": []map[string]any{placed("s1", "signature", 1, 0.1, 0.8), placed("s2", "signature", 1, 0.5, 0.8)}})
	if ans["ok"] != true {
		t.Fatalf("contract create %+v", ans)
	}
	g := d.request(jsonStr(t, ans["result"].(map[string]any), "signature_request_id"))
	if got := fmt.Sprint(signer(t, g, "Client")["deliver_by"]); got != "[email portal]" {
		t.Fatalf("the client party's ways %s", got)
	}
	if got := fmt.Sprint(signer(t, g, "Client 2")["deliver_by"]); got != "[email]" {
		t.Fatalf("a client elsewhere gets %s", got)
	}
}

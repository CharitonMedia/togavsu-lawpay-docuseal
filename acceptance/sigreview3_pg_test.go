package acceptance

import (
	"net/http"
	"testing"
	"time"

	"github.com/CharitonMedia/togavsu-lawpay-docuseal/fake"
)

// Third review of texted signing links (PR 14): a text-only signer on a request sent
// before the upgrade gets the DocuSeal link by email instead on the automatic paths (the
// next signer's link after a form.completed webhook, and reminders). With no email on
// the contact, the sender is told in app once; the reminder still counts toward the max.

// noteEmailInstead follows the note when a text-only signer's link goes by email.
const noteEmailInstead = " The DocuSeal link goes by email instead."

// noEmailNote is the email's note for a contact with no email.
const noEmailNote = "The email didn't go out: this signer has no email."

// noEmailClient adds a client party with a mobile number and no email on the contact,
// given portal access at a sign-in address staff typed (which the contact doesn't keep).
func (d *docEnv) noEmailClient(given, phone string) string {
	d.t.Helper()
	id := d.contact(d.c.Admin, d.matter, given, "Placeholder", "", phone, "client")
	d.c.Staff.Must(http.StatusOK, http.MethodPost, "/api/v1/client-access", map[string]any{"contact_id": id, "email": "jordan@example.test"})
	return id
}

// remindersSent is a signer's reminder count.
func (d *docEnv) remindersSent(sid string) int {
	d.t.Helper()
	return d.count(`SELECT COALESCE(max(sent_count), 0) FROM reminder_schedule WHERE signer_id = $1`, sid)
}

// signingNotes counts the module's in-app notices to the sender.
func (d *docEnv) signingNotes() int {
	d.t.Helper()
	return d.c.Count(`SELECT count(*) FROM core.notifications WHERE kind = $1 AND user_id = $2`, modID+".signing", d.c.Staff.ID)
}

// Third review fix 1, webhook path: on an in-order request sent before the upgrade, the
// text-only signers whose turn comes after the first signs are marked. The module, which
// may not read client access, sends them no text; one with an email gets the DocuSeal
// link by email, and for one with no email the sender is told.
func TestCoreModSig05TextOnlyNextAfterUpgrade(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro", texting: true})
	d.portalAccess(d.taylor)
	jordan := d.noEmailClient("Jordan", "+12175550177")
	pdf := d.upload(d.c.Staff, d.matter, "Letter.pdf", "application/pdf", []byte(sigPDF))
	g := d.sendDoc(map[string]any{"file_id": pdf, "title": "Old letter", "order": "in_order", "signers": []map[string]any{
		{"role": "Client", "contact_id": d.avery, "deliver_by": []string{"portal"}, "order": 1},
		{"role": "Co-client", "contact_id": d.taylor, "deliver_by": []string{"text"}, "order": 2},
		{"role": "Third", "contact_id": jordan, "deliver_by": []string{"text"}, "order": 2}},
		"fields": []map[string]any{placed("s1", "signature", 1, 0.1, 0.8), placed("s2", "signature", 1, 0.5, 0.8),
			placed("s3", "signature", 1, 0.5, 0.6)}})
	id := jsonStr(t, g, "id")
	tid, jid := jsonStr(t, signer(t, g, "Co-client"), "id"), jsonStr(t, signer(t, g, "Third"), "id")
	if signer(t, g, "Co-client")["status"] != "waiting" || signer(t, g, "Third")["status"] != "waiting" {
		t.Fatalf("request %+v", g)
	}
	d.upgrade()
	if d.count(`SELECT count(*) FROM signers WHERE request_id = $1 AND text_before_portal`, id) != 2 {
		t.Fatal("the upgrade didn't mark the waiting text signers")
	}
	notes := d.signingNotes()
	d.hook(d.docuseal().Sign(d.docuseal().Last().ID, "Client", d.clock.Now()))

	docuseal := "https://" + fake.Host + "/s/"
	got := d.request(id)
	if signer(t, got, "Co-client")["status"] != "sent" || signer(t, got, "Third")["status"] != "sent" {
		t.Fatalf("next signers %+v", got)
	}
	if n := len(d.textsTo(d.taylor)) + len(d.textsTo(jordan)); n != 0 {
		t.Fatalf("%d texts to marked signers", n)
	}
	if d.mailsWith(d.taylor, docuseal) != 1 || d.sent(tid, "email", "link") != 1 || d.noteOf(id, "Co-client") != noteBeforePortal+noteEmailInstead {
		t.Fatalf("text-only signer with an email: %d DocuSeal mails, note %q", d.mailsWith(d.taylor, docuseal), d.noteOf(id, "Co-client"))
	}
	if d.sent(jid, "email", "link") != 0 || d.noteOf(id, "Third") != noteBeforePortal+noteEmailInstead+" "+noEmailNote ||
		d.count(`SELECT count(*) FROM signer_deliveries WHERE signer_id = $1 AND channel = 'email' AND code = 'no_email'`, jid) != 1 {
		t.Fatalf("text-only signer with no email: note %q", d.noteOf(id, "Third"))
	}
	if d.signingNotes() != notes+1 {
		t.Fatalf("the sender got %d notices, want 1", d.signingNotes()-notes)
	}
}

// Third review fix 1, reminder path: sent text-only signers marked by the upgrade. The
// reminder to one with an email goes by email with the DocuSeal link; to one with no
// email it delivers nothing and the sender is told, once. Both count toward the max.
func TestCoreModSig05TextOnlyReminderAfterUpgrade(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro", texting: true})
	d.portalAccess(d.taylor)
	jordan := d.noEmailClient("Jordan", "+12175550177")
	pdf := d.upload(d.c.Staff, d.matter, "Letter.pdf", "application/pdf", []byte(sigPDF))
	g := d.sendDoc(map[string]any{"file_id": pdf, "title": "Old letter", "order": "all_at_once", "signers": []map[string]any{
		{"role": "Co-client", "contact_id": d.taylor, "deliver_by": []string{"text"}},
		{"role": "Third", "contact_id": jordan, "deliver_by": []string{"text"}}},
		"fields":    []map[string]any{placed("s1", "signature", 1, 0.1, 0.8), placed("s2", "signature", 1, 0.5, 0.8)},
		"reminders": map[string]any{"every_days": 3, "max": 3}})
	id := jsonStr(t, g, "id")
	tid, jid := jsonStr(t, signer(t, g, "Co-client"), "id"), jsonStr(t, signer(t, g, "Third"), "id")
	if len(d.textsTo(d.taylor)) != 1 || len(d.textsTo(jordan)) != 1 {
		t.Fatal("the first links didn't text")
	}
	d.upgrade()
	notes := d.signingNotes()

	d.clock.Advance(3 * 24 * time.Hour)
	d.sweep()
	docuseal := "https://" + fake.Host + "/s/"
	if len(d.textsTo(d.taylor)) != 1 || d.mailsWith(d.taylor, docuseal) != 1 || d.sent(tid, "email", "reminder") != 1 ||
		d.remindersSent(tid) != 1 || d.noteOf(id, "Co-client") != noteBeforePortal+noteEmailInstead {
		t.Fatalf("reminder to a text-only signer with an email: %d DocuSeal mails, count %d, note %q", d.mailsWith(d.taylor, docuseal),
			d.remindersSent(tid), d.noteOf(id, "Co-client"))
	}
	if len(d.textsTo(jordan)) != 1 || d.remindersSent(jid) != 1 || d.noteOf(id, "Third") != noteBeforePortal+noteEmailInstead+" "+noEmailNote {
		t.Fatalf("reminder to a text-only signer with no email: count %d, note %q", d.remindersSent(jid), d.noteOf(id, "Third"))
	}
	if d.signingNotes() != notes+1 {
		t.Fatalf("the sender got %d notices, want 1", d.signingNotes()-notes)
	}
	// The next reminder tries again and counts; the sender isn't told a second time.
	d.clock.Advance(3 * 24 * time.Hour)
	d.sweep()
	if d.remindersSent(tid) != 2 || d.remindersSent(jid) != 2 || d.signingNotes() != notes+1 {
		t.Fatalf("second reminder: counts %d and %d, %d notices", d.remindersSent(tid), d.remindersSent(jid), d.signingNotes()-notes)
	}
}

// Fourth review fix 1: a reminder that reaches no one still counts, so the schedule
// stops at its max and the sender hears about the signer once.
func TestCoreModSig05UndeliverableReminderStopsAtMax(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro", texting: true})
	jordan := d.noEmailClient("Jordan", "+12175550177")
	pdf := d.upload(d.c.Staff, d.matter, "Letter.pdf", "application/pdf", []byte(sigPDF))
	g := d.sendDoc(map[string]any{"file_id": pdf, "title": "Old letter", "order": "all_at_once", "signers": []map[string]any{
		{"role": "Third", "contact_id": jordan, "deliver_by": []string{"text"}}},
		"fields":    []map[string]any{placed("s1", "signature", 1, 0.1, 0.8)},
		"reminders": map[string]any{"every_days": 3, "max": 2}})
	jid := jsonStr(t, signer(t, g, "Third"), "id")
	d.upgrade()
	notes := d.signingNotes()
	for range 4 {
		d.clock.Advance(3 * 24 * time.Hour)
		d.sweep()
	}
	if d.remindersSent(jid) != 2 || d.count(`SELECT count(*) FROM reminder_schedule WHERE signer_id = $1 AND stop_reason = 'max'`, jid) != 1 {
		t.Fatalf("count %d; the schedule didn't stop at its max", d.remindersSent(jid))
	}
	if n := d.count(`SELECT count(*) FROM signer_deliveries WHERE signer_id = $1 AND purpose = 'reminder' AND channel = 'email'`, jid); n != 2 {
		t.Fatalf("%d reminder emails tried, want 2", n)
	}
	if d.signingNotes() != notes+1 {
		t.Fatalf("the sender got %d notices, want 1", d.signingNotes()-notes)
	}
}

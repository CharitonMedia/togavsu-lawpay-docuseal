package acceptance

import (
	"fmt"
	"net/http"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/CharitonMedia/togavsu/pkg/modulekit"
	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"
)

// Review fixes on signing any document: the mobile number a sender picks for a signer's
// texts, per-signer events when DocuSeal's completion arrives before a signer's own
// webhook, and a create retried while the first is still running.

// secondMobile is a second saved mobile number for Taylor Placeholder, and notSaved a
// number no contact has.
const (
	secondMobile = "+12175550199"
	notSaved     = "+12175550111"
)

// addMobile saves another, non-primary mobile number for contact and returns its row id.
func (d *docEnv) addMobile(contact, phone string) string {
	d.t.Helper()
	return jsonStr(d.t, d.c.Admin.Must(http.StatusCreated, http.MethodPost, "/api/v1/contact-phones", map[string]any{"contact_id": contact,
		"label": "work mobile", "phone": phone}).JSON, "id")
}

// MOD-SIG-05 review fix: a number picked for a signer's texts is one of the contact's
// saved numbers, is kept on the signer, and goes to sms.send.v1 as to_e164 for the first
// link, a resend and a reminder. A number that isn't saved is refused at the send; one
// that stops being saved is refused by texting in plain words and the email still goes.
func TestCoreDocSigTextNumberKept(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro", texting: true, consumer: true})
	d.portalAccess(d.taylor)
	row := d.addMobile(d.taylor, secondMobile)
	pdf := d.upload(d.c.Staff, d.matter, "Letter.pdf", "application/pdf", []byte(sigPDF))
	fields := []map[string]any{placed("s1", "signature", 1, 0.1, 0.8)}

	// A number the contact hasn't saved is refused before anything is sent.
	before := len(d.docuseal().Submissions())
	r := d.api(http.MethodPost, "/api/requests", coretest.Staff, map[string]any{"matter_id": d.matter, "file_id": pdf, "signers": []map[string]any{
		{"role": "Opposing party", "contact_id": d.taylor, "deliver_by": []string{"email", "text"}, "phone_e164": notSaved}}, "fields": fields})
	if r.status != http.StatusUnprocessableEntity || r.str(t, "code") != "validation_failed" ||
		r.str(t, "message") != "That mobile number isn't one of Taylor Placeholder's saved phone numbers. Add it to the contact first." {
		t.Fatalf("unsaved number: %d %s", r.status, r.body)
	}
	if len(d.docuseal().Submissions()) != before || len(d.textsTo(d.taylor)) != 0 {
		t.Fatal("an unsaved number was sent")
	}
	ans := d.contractCall("create", coretest.Staff, d.matter, map[string]any{"matter_id": d.matter, "file_id": pdf, "title": "Letter",
		"signers": []map[string]any{{"role": "other", "contact_id": d.taylor, "order": 1, "deliver_by": []string{"email", "text"},
			"phone_e164": notSaved}}, "fields": fields})
	if ans["ok"] != false || ans["error"].(map[string]any)["code"] != "invalid_input" || len(d.docuseal().Submissions()) != before {
		t.Fatalf("contract create with an unsaved number %+v", ans)
	}

	// The picked number is used for the first link, kept, and used again.
	g := d.sendDoc(map[string]any{"file_id": pdf, "signers": []map[string]any{
		{"role": "Opposing party", "contact_id": d.taylor, "deliver_by": []string{"email", "text"}, "phone_e164": secondMobile}}, "fields": fields})
	id, sid := jsonStr(t, g, "id"), jsonStr(t, signer(t, g, "Opposing party"), "id")
	if sub := d.docuseal().Last(); len(sub.Submitters) != 1 || sub.Submitters[0].Phone != secondMobile {
		t.Fatalf("DocuSeal submitter %+v", sub.Submitters)
	}
	if got := d.text(`SELECT text_to_e164 FROM signers WHERE id = $1`, sid); got != secondMobile {
		t.Fatalf("signer keeps %q", got)
	}
	toNumbers := func() []string {
		var out []string
		for _, c := range d.textsTo(d.taylor) {
			out = append(out, fmt.Sprint(c.Input["to_e164"]))
		}
		return out
	}
	if got := toNumbers(); len(got) != 1 || got[0] != secondMobile || d.sent(sid, "text", "link") != 1 {
		t.Fatalf("first link texts %v", got)
	}
	if r := d.api(http.MethodPost, "/api/requests/"+id+"/signers/"+sid+"/resend", coretest.Staff, nil); r.status != http.StatusOK {
		t.Fatalf("resend: %d %s", r.status, r.body)
	}
	d.clock.Advance(3 * 24 * time.Hour)
	d.sweep()
	if got := toNumbers(); len(got) != 3 || got[1] != secondMobile || got[2] != secondMobile ||
		d.sent(sid, "text", "resend") != 1 || d.sent(sid, "text", "reminder") != 1 {
		t.Fatalf("resend and reminder texts %v", got)
	}

	// The number is changed on the contact: texting refuses the old one, the sender sees
	// why, and the email still goes.
	d.c.Admin.Must(http.StatusOK, http.MethodPatch, "/api/v1/contact-phones/"+row, map[string]any{"e164": "+12175550177"})
	if r := d.api(http.MethodPost, "/api/requests/"+id+"/signers/"+sid+"/resend", coretest.Staff, nil); r.status != http.StatusOK {
		t.Fatalf("resend after the change: %d %s", r.status, r.body)
	}
	note, _ := signer(t, d.request(id), "Opposing party")["delivery_note"].(string)
	if note != "The text wasn't sent: the number picked for texts isn't one of the signer's saved phone numbers any more. The email still went." ||
		d.sent(sid, "email", "resend") != 2 ||
		d.count(`SELECT count(*) FROM signer_deliveries WHERE signer_id = $1 AND channel = 'text' AND status = 'refused' AND code = 'not_contact_number'`, sid) != 1 {
		t.Fatalf("refused number: note %q", note)
	}

	// A signer with no number picked texts the contact's own number, as before.
	g = d.sendDoc(map[string]any{"file_id": pdf, "signers": []map[string]any{
		{"role": "Client", "contact_id": d.avery, "deliver_by": []string{"email", "text"}}}, "fields": fields})
	if texts := d.textsTo(d.avery); len(texts) != 1 || texts[0].Input["to_e164"] != nil {
		t.Fatalf("default number texts %+v", texts)
	}
}

// signedEvents is who the signer_signed events went to: the timeline count and the
// consumer's contact ids, sorted.
func (d *docEnv) signedEvents() (int, []string) {
	d.t.Helper()
	d.deliver()
	var who []string
	for _, ev := range d.consumerEvents("signature.request.v1.signer_signed") {
		who = append(who, fmt.Sprint(ev["payload"].(map[string]any)["contact_id"]))
	}
	sort.Strings(who)
	return d.timelineCount(d.matter, "signature.signer_signed"), who
}

// MOD-SIG-10 review fix: whether DocuSeal's submission.completed comes before, between or
// after the signers' form.completed webhooks, each signer gets one signature.signer_signed
// event on the timeline and to the consumer, and one signature.completed follows.
func TestCoreDocSigCompletedBeforeForms(t *testing.T) {
	for _, tc := range []struct {
		name  string
		order []string
	}{
		{"completed first", []string{"completed", "Client", "Other"}},
		{"completed between", []string{"Client", "completed", "Other"}},
		{"forms first", []string{"Client", "Other", "completed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDocEnv(t, docOpts{edition: "pro", consumer: true})
			pdf := d.upload(d.c.Staff, d.matter, "Letter.pdf", "application/pdf", []byte(sigPDF))
			ans := d.contractCall("create", coretest.Staff, d.matter, map[string]any{"matter_id": d.matter, "file_id": pdf, "title": "Settlement",
				"signers": []map[string]any{{"role": "client", "contact_id": d.avery, "order": 1}, {"role": "other", "contact_id": d.taylor, "order": 1}},
				"fields":  []map[string]any{placed("s1", "signature", 1, 0.1, 0.8), placed("s2", "signature", 1, 0.5, 0.8)}})
			if ans["ok"] != true {
				t.Fatalf("create %+v", ans)
			}
			id := jsonStr(t, ans["result"].(map[string]any), "signature_request_id")
			sub := d.docuseal().Last().ID
			// DocuSeal has both signatures before any webhook arrives.
			bodies := map[string][]byte{"Client": d.docuseal().Sign(sub, "Client", d.clock.Now()),
				"Other": d.docuseal().Sign(sub, "Other", d.clock.Now())}
			bodies["completed"] = d.docuseal().Completed(sub, d.clock.Now())
			for _, step := range tc.order {
				d.hook(bodies[step])
			}
			g := d.request(id)
			if g["status"] != "completed" || signer(t, g, "Client")["signed_at"] == nil || signer(t, g, "Other")["signed_at"] == nil {
				t.Fatalf("request %+v", g)
			}
			n, who := d.signedEvents()
			want := []string{d.avery, d.taylor}
			sort.Strings(want)
			if n != 2 || fmt.Sprint(who) != fmt.Sprint(want) {
				t.Fatalf("signer_signed: %d on the timeline, consumer got %v", n, who)
			}
			if len(d.consumerEvents("signature.request.v1.completed")) != 1 || d.timelineCount(d.matter, "signature.completed") != 1 {
				t.Fatalf("completed events %+v", d.events)
			}
			// Every webhook again sends nothing more.
			for _, step := range tc.order {
				d.hook(bodies[step])
			}
			if n, who := d.signedEvents(); n != 2 || len(who) != 2 || len(d.consumerEvents("signature.request.v1.completed")) != 1 {
				t.Fatalf("repeated webhooks: %d timeline, consumer %v", n, who)
			}
			if c := d.count(`SELECT count(*) FROM contract_outbox WHERE request_id = $1 AND body->>'action' = 'signature.request.v1.signer_signed'`, id); c != 2 {
				t.Fatalf("%d signer_signed rows in the outbox", c)
			}
		})
	}
}

// createAs calls signature.request.v1 create as the consumer fixture with a chosen
// request id, safe to call from a goroutine.
func (d *docEnv) createAs(requestID string, input map[string]any) (int, map[string]any) {
	ctx := d.c.ContextFor(coretest.Staff, consumerID, d.matter)
	r := d.c.ModuleClient(consumerID).Do(http.MethodPost, "/api/v1/modules/contracts/signature.request.v1/create",
		map[string]any{"request_id": requestID, "input": input}, modulekit.ContextHeader, ctx)
	return r.Code, r.JSON
}

// Review fix: two creates with the same request id at the same moment, and a retry that
// arrives while the first is waiting on DocuSeal, send the document once; the retry is
// told to try again and every later retry gets the first answer.
func TestCoreDocSigContractRetryConcurrent(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro", consumer: true})
	tagged := d.upload(d.c.Staff, d.matter, "Will.pdf", "application/pdf", []byte(taggedPDF))
	in := map[string]any{"matter_id": d.matter, "file_id": tagged, "title": "Will",
		"signers": []map[string]any{{"role": "client", "contact_id": d.avery, "order": 1}}}

	t.Run("at once", func(t *testing.T) {
		const rid, calls = "synthetic-concurrent-create", 6
		answers := make([]map[string]any, calls)
		codes := make([]int, calls)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range calls {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				codes[i], answers[i] = d.createAs(rid, in)
			}()
		}
		close(start)
		wg.Wait()
		var ok []map[string]any
		for i, a := range answers {
			switch {
			case codes[i] != http.StatusOK:
				t.Fatalf("call %d: %d %+v", i, codes[i], a)
			case a["ok"] == true:
				ok = append(ok, a)
			case a["error"].(map[string]any)["code"] != "unavailable":
				t.Fatalf("call %d %+v", i, a)
			}
		}
		if len(ok) == 0 || d.count(`SELECT count(*) FROM document_requests WHERE consumer_request_id = $1`, rid) != 1 {
			t.Fatalf("%d ok answers, %d requests", len(ok), d.count(`SELECT count(*) FROM document_requests WHERE consumer_request_id = $1`, rid))
		}
		for _, a := range ok {
			if fmt.Sprint(a) != fmt.Sprint(ok[0]) {
				t.Fatalf("answers differ: %+v and %+v", a, ok[0])
			}
		}
		if _, again := d.createAs(rid, in); fmt.Sprint(again) != fmt.Sprint(ok[0]) {
			t.Fatalf("retry after %+v", again)
		}
	})

	t.Run("while DocuSeal is slow", func(t *testing.T) {
		const rid = "synthetic-slow-create"
		reached, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		d.setHold(func(r *http.Request) {
			if r.Method == http.MethodPost && r.URL.Path == "/api/submissions/pdf" {
				once.Do(func() { close(reached) })
				<-release
			}
		})
		defer d.setHold(nil)
		before := len(d.docuseal().CallsTo(http.MethodPost, "/api/submissions/pdf"))
		first := make(chan map[string]any, 1)
		go func() {
			_, a := d.createAs(rid, in)
			first <- a
		}()
		<-reached
		code, busy := d.createAs(rid, in)
		if code != http.StatusOK || busy["ok"] != false || busy["error"].(map[string]any)["code"] != "unavailable" {
			close(release)
			t.Fatalf("retry while the first waits on DocuSeal: %d %+v", code, busy)
		}
		close(release)
		done := <-first
		if done["ok"] != true || len(d.docuseal().CallsTo(http.MethodPost, "/api/submissions/pdf")) != before+1 {
			t.Fatalf("first call %+v", done)
		}
		if _, again := d.createAs(rid, in); fmt.Sprint(again) != fmt.Sprint(done) {
			t.Fatalf("retry after the send %+v (first %+v)", again, done)
		}
	})
}

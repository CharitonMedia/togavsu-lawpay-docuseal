package acceptance

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"
)

func (d *docEnv) postRequest(token, key string, body []byte) resp {
	d.t.Helper()
	headers := map[string]string{coretest.ContextHeader: token, "Content-Type": "application/json"}
	if key != "" {
		headers["Idempotency-Key"] = key
	}
	return d.send(http.MethodPost, d.modURL()+"/api/requests", headers, body)
}

func (d *docEnv) requestBody() map[string]any {
	d.t.Helper()
	pdf := d.upload(d.c.Staff, d.matter, "Letter.pdf", "application/pdf", []byte(sigPDF))
	return map[string]any{
		"matter_id": d.matter, "file_id": pdf, "title": "Letter",
		"signers": []map[string]any{{"contact_id": d.avery}},
		"fields":  []map[string]any{placed("s1", "signature", 1, 0.1, 0.8)},
	}
}

func requestJSON(t *testing.T, body map[string]any) []byte {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestCoreDocSigRequestIdempotency(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	body := d.requestBody()
	raw := requestJSON(t, body)
	staff := d.ctxFor(coretest.Staff)
	// A raw key this long is too large for a Postgres index entry.
	key := strings.Repeat("k", 4096) + randHex()
	sum := sha256.Sum256([]byte(key))
	digest := hex.EncodeToString(sum[:])

	const sentLinks = `SELECT count(*) FROM signer_deliveries WHERE purpose = 'link' AND status = 'sent'`
	beforeSubmissions := len(d.docuseal().Submissions())
	beforeLinks := d.count(sentLinks)
	first := d.postRequest(staff, key, raw)
	if first.status != http.StatusCreated {
		t.Fatalf("first send: %d %s", first.status, first.body)
	}
	id := first.str(t, "id")
	if got := len(d.docuseal().Submissions()); got != beforeSubmissions+1 {
		t.Fatalf("first send made %d submissions, want 1", got-beforeSubmissions)
	}
	if got := d.count(sentLinks); got != beforeLinks+1 {
		t.Fatalf("first send delivered %d links, want 1", got-beforeLinks)
	}
	again := d.postRequest(staff, key, raw)
	if again.status != http.StatusCreated || again.str(t, "id") != id {
		t.Fatalf("repeat send: %d %s, want 201 for %s", again.status, again.body, id)
	}
	if got := len(d.docuseal().Submissions()); got != beforeSubmissions+1 {
		t.Fatalf("first send and retry made %d submissions, want 1", got-beforeSubmissions)
	}
	if got := d.count(sentLinks); got != beforeLinks+1 {
		t.Fatalf("first send and retry delivered %d links, want 1", got-beforeLinks)
	}
	if n := d.count(`SELECT count(*) FROM api_request_keys WHERE user_id = $1 AND key_sha256 = $2 AND request_id = $3`, d.c.Staff.ID, digest, id); n != 1 {
		t.Fatalf("staff key links to %d requests, want 1", n)
	}

	body["title"] = "Different letter"
	changed := d.postRequest(staff, key, requestJSON(t, body))
	if changed.status != http.StatusUnprocessableEntity || changed.str(t, "code") != "idempotency_key_reused" {
		t.Fatalf("different body: %d %s", changed.status, changed.body)
	}
	if got := len(d.docuseal().Submissions()); got != beforeSubmissions+1 {
		t.Fatalf("different body made a submission: %d total, want %d", got, beforeSubmissions+1)
	}

	other := d.postRequest(d.ctxFor(coretest.Attorney), key, raw)
	if other.status != http.StatusCreated || other.str(t, "id") == id {
		t.Fatalf("other user send: %d %s, want 201 and a new request", other.status, other.body)
	}
	if got := len(d.docuseal().Submissions()); got != beforeSubmissions+2 {
		t.Fatalf("two users made %d submissions, want 2", got-beforeSubmissions)
	}
	if n := d.count(`SELECT count(*) FROM api_request_keys WHERE user_id = $1 AND key_sha256 = $2 AND request_id = $3`, d.c.Attorney.ID, digest, other.str(t, "id")); n != 1 {
		t.Fatalf("attorney key links to %d requests, want 1", n)
	}

	one := d.postRequest(staff, "", raw)
	two := d.postRequest(staff, "", raw)
	if one.status != http.StatusCreated || two.status != http.StatusCreated || one.str(t, "id") == two.str(t, "id") {
		t.Fatalf("no key: %d %s and %d %s", one.status, one.body, two.status, two.body)
	}
	if got := len(d.docuseal().Submissions()); got != beforeSubmissions+4 {
		t.Fatalf("two unkeyed sends made %d submissions, want 2", got-beforeSubmissions-2)
	}
}

func TestCoreDocSigRequestIdempotencyViewerMatter(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	body := d.requestBody()
	delete(body, "matter_id")
	raw := requestJSON(t, body)
	otherMatter := d.clientMatter("Second matter")
	key := "synthetic-viewer-matter-" + randHex()

	first := d.postRequest(d.c.ContextFor(coretest.Staff, modID, d.matter), key, raw)
	if first.status != http.StatusCreated || first.str(t, "matter_id") != d.matter {
		t.Fatalf("first viewer matter: %d %s", first.status, first.body)
	}
	other := d.postRequest(d.c.ContextFor(coretest.Staff, modID, otherMatter), key, raw)
	if other.status != http.StatusUnprocessableEntity || other.str(t, "code") != "idempotency_key_reused" {
		t.Fatalf("second viewer matter: %d %s", other.status, other.body)
	}
}

func TestCoreDocSigRequestIdempotencyOversizedBody(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	const maxRequestBody = 1 << 20
	raw := append([]byte("{}"), strings.Repeat(" ", maxRequestBody-1)...)
	r := d.postRequest(d.ctxFor(coretest.Staff), "synthetic-oversized-"+randHex(), raw)
	if r.status != http.StatusRequestEntityTooLarge || r.str(t, "code") != "body_too_large" {
		t.Fatalf("oversized body: %d %s", r.status, r.body)
	}
	if got := len(d.docuseal().Submissions()); got != 0 {
		t.Fatalf("oversized body made %d submissions", got)
	}
}

func TestCoreDocSigRequestIdempotencyRoleCheck(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	raw := requestJSON(t, d.requestBody())
	key := "synthetic-role-" + randHex()

	first := d.postRequest(d.ctxFor(coretest.Staff), key, raw)
	if first.status != http.StatusCreated {
		t.Fatalf("first send: %d %s", first.status, first.body)
	}
	d.c.Admin.Must(http.StatusOK, http.MethodPatch, "/api/v1/users/"+d.c.Staff.ID,
		map[string]any{"roles": []string{coretest.Accountant}})
	replay := d.postRequest(d.c.ContextFor(coretest.Staff, modID, ""), key, raw)
	if replay.status != http.StatusForbidden || replay.str(t, "code") != "forbidden" {
		t.Fatalf("replay after role change: %d %s, want 403", replay.status, replay.body)
	}
	if got := len(d.docuseal().Submissions()); got != 1 {
		t.Fatalf("replay after role change: %d submissions, want 1", got)
	}
}

func TestCoreDocSigRequestIdempotencyCreateRefused(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	raw := requestJSON(t, d.requestBody())
	token := d.ctxFor(coretest.Staff)
	key := "synthetic-refused-" + randHex()
	const createPath = "/api/submissions/pdf"

	d.setting("docuseal_api_key", "dsk_"+randHex())
	first := d.postRequest(token, key, raw)
	d.setting("docuseal_api_key", d.secrets["docuseal_api_key"])
	if first.status != http.StatusBadGateway || first.str(t, "code") != "docuseal_failed" {
		t.Fatalf("refused send: %d %s", first.status, first.body)
	}
	sum := sha256.Sum256([]byte(key))
	id := d.text(`SELECT request_id FROM api_request_keys WHERE user_id = $1 AND key_sha256 = $2`, d.c.Staff.ID, hex.EncodeToString(sum[:]))
	replay := d.postRequest(token, key, raw)
	if replay.status != http.StatusCreated || replay.str(t, "id") != id || replay.str(t, "state") != "error" {
		t.Fatalf("replay of refused send: %d %s, want 201 for failed request %s", replay.status, replay.body, id)
	}
	if got := len(d.docuseal().CallsTo(http.MethodPost, createPath)); got != 1 {
		t.Fatalf("first send and retry made %d create calls, want 1", got)
	}
}

func TestCoreDocSigRequestIdempotencyConcurrent(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	raw := requestJSON(t, d.requestBody())
	token := d.ctxFor(coretest.Staff)
	key := "synthetic-concurrent-" + randHex()

	// Hold the first create until the other API call returns the request in sending state.
	release := make(chan struct{})
	var firstCreate sync.Once
	d.setHold(func(r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/submissions/pdf" {
			hold := false
			firstCreate.Do(func() { hold = true })
			if hold {
				<-release
			}
		}
	})
	responses := make(chan resp, 2)
	start := make(chan struct{})
	for range 2 {
		go func() {
			var r resp
			defer func() { responses <- r }()
			<-start
			r = d.postRequest(token, key, raw)
		}()
	}
	close(start)
	first := <-responses
	close(release)
	second := <-responses

	if first.status != http.StatusCreated || second.status != http.StatusCreated || first.str(t, "id") != second.str(t, "id") {
		t.Fatalf("concurrent sends: %d %s and %d %s, want 201 and the same request", first.status, first.body, second.status, second.body)
	}
	if first.str(t, "state") != "sending" || second.str(t, "state") != "sent" {
		t.Fatalf("concurrent sends: first response %s, second response %s, want sending then sent", first.body, second.body)
	}
	if got := len(d.docuseal().Submissions()); got != 1 {
		t.Fatalf("concurrent sends made %d submissions, want 1", got)
	}
	if got := d.count(`SELECT count(*) FROM document_requests`); got != 1 {
		t.Fatalf("concurrent sends made %d requests, want 1", got)
	}
}

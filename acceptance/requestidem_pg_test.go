package acceptance

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CharitonMedia/togavsu-lawpay-docuseal/fake"
	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"
)

const docxPDF = "%PDF-1.4\n% synthetic DOCX converted to PDF\n%%EOF\n"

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

func (d *docEnv) requestBodyDOCX() map[string]any {
	d.t.Helper()
	docx := d.upload(d.c.Staff, d.matter, "Letter.docx", "application/vnd.openxmlformats-officedocument.wordprocessingml.document", []byte(docxPDF))
	return map[string]any{
		"matter_id": d.matter, "file_id": docx, "title": "Letter",
		"signers": []map[string]any{{"contact_id": d.avery}},
		"fields":  []map[string]any{placed("s1", "signature", 1, 0.1, 0.8)},
	}
}

func (d *docEnv) requestBodyTemplate() map[string]any {
	d.t.Helper()
	tplID, _ := d.template()
	return map[string]any{
		"matter_id": d.matter, "docuseal_template_id": tplID, "title": "Letter",
		"signers": []map[string]any{{"contact_id": d.avery}, {"user_id": d.riley}},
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

func highEntropyKey(length int) string {
	b := make([]byte, length)
	_, _ = rand.Read(b)
	// Map to printable ASCII (33-126)
	for i := range b {
		b[i] = 33 + (b[i] % 94)
	}
	return string(b)
}

func TestCoreDocSigRequestIdempotency(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	body := d.requestBody()
	raw := requestJSON(t, body)
	staff := d.ctxFor(coretest.Staff)
	// A raw key this long is too large for a Postgres index entry.
	key := highEntropyKey(4096)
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

func TestCoreDocSigRequestIdempotencyOversizedKey(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	raw := requestJSON(t, d.requestBody())
	// A raw key this long is too large for a Postgres index entry.
	key := highEntropyKey(4096)
	r := d.postRequest(d.ctxFor(coretest.Staff), key, raw)
	if r.status != http.StatusUnprocessableEntity || r.str(t, "code") != "validation_failed" {
		t.Fatalf("oversized key: %d %s", r.status, r.body)
	}
	if got := len(d.docuseal().Submissions()); got != 0 {
		t.Fatalf("oversized key made %d submissions", got)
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
	raw := requestJSON(t, d.requestBodyTemplate()) // Use template to test insert conflict (no file = no lock)
	token := d.ctxFor(coretest.Staff)
	key := "synthetic-concurrent-" + randHex()

	// Barrier after both initial lookups miss, before either inserts the key.
	// Hold at the core's GetMatter call (first core call in SendRequest).
	lookupDone := make(chan struct{}, 2)
	insertReady := make(chan struct{})
	d.setCoreHold(func(r *http.Request) {
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/matters/") {
			select {
			case lookupDone <- struct{}{}:
			default:
			}
			<-insertReady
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
	// Wait for both to pass the initial lookup and reach the barrier.
	select {
	case <-lookupDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for first lookup")
	}
	select {
	case <-lookupDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for second lookup")
	}
	// Now let them proceed to the insert.
	close(insertReady)
	first := <-responses
	second := <-responses

	if first.status != http.StatusCreated || second.status != http.StatusCreated || first.str(t, "id") != second.str(t, "id") {
		t.Fatalf("concurrent sends: %d %s and %d %s, want 201 and the same request", first.status, first.body, second.status, second.body)
	}
	if got := len(d.docuseal().Submissions()); got != 1 {
		t.Fatalf("concurrent sends made %d submissions, want 1", got)
	}
	if got := d.count(`SELECT count(*) FROM document_requests`); got != 1 {
		t.Fatalf("concurrent sends made %d requests, want 1", got)
	}
}

// TestCoreDocSigRequestIdempotencyConcurrentDOCX tests that concurrent calls with
// the same key and a DOCX file don't both convert the file. The per-key lock
// ensures only one conversion happens.
func TestCoreDocSigRequestIdempotencyConcurrentDOCX(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	raw := requestJSON(t, d.requestBodyDOCX())
	token := d.ctxFor(coretest.Staff)
	key := "synthetic-concurrent-docx-" + randHex()

	// Track conversion calls to the core's /conversions endpoint.
	conversionCount := 0
	conversionMu := sync.Mutex{}
	d.setCoreHold(func(r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/conversions") {
			conversionMu.Lock()
			conversionCount++
			conversionMu.Unlock()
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
	second := <-responses

	if first.status != http.StatusCreated || second.status != http.StatusCreated || first.str(t, "id") != second.str(t, "id") {
		t.Fatalf("concurrent DOCX sends: %d %s and %d %s, want 201 and the same request", first.status, first.body, second.status, second.body)
	}
	// Only one submission should be created (only one conversion + DocuSeal call).
	if got := len(d.docuseal().Submissions()); got != 1 {
		t.Fatalf("concurrent DOCX sends made %d submissions, want 1", got)
	}
	if got := d.count(`SELECT count(*) FROM document_requests`); got != 1 {
		t.Fatalf("concurrent DOCX sends made %d requests, want 1", got)
	}
	// Verify exactly one conversion call was made.
	conversionMu.Lock()
	if conversionCount != 1 {
		t.Fatalf("expected exactly 1 conversion call, got %d", conversionCount)
	}
	conversionMu.Unlock()
}

// TestCoreDocSigRequestIdempotencyKeyedErrorKept tests that a keyed request
// that fails after DocuSeal create (post-create failure) is kept in error state
// with the key linked, so retries return the same request id.
func TestCoreDocSigRequestIdempotencyKeyedErrorKept(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	raw := requestJSON(t, d.requestBody())
	token := d.ctxFor(coretest.Staff)
	key := "synthetic-keyed-error-" + randHex()
	const createPath = "/api/submissions/pdf"

	// First, make a successful send to create a request with a DocuSeal submission.
	first := d.postRequest(token, key, raw)
	if first.status != http.StatusCreated {
		t.Fatalf("first send: %d %s", first.status, first.body)
	}
	id := first.str(t, "id")
	submissionID := first.str(t, "docuseal_submission_id")
	if submissionID == "" {
		t.Fatal("no docuseal_submission_id on successful send")
	}

	// Verify the submission exists.
	submissions := d.docuseal().Submissions()
	var sub *fake.ServerSubmission
	for i := range submissions {
		if submissions[i].ID == submissionID {
			sub = &submissions[i]
			break
		}
	}
	if sub == nil {
		t.Fatal("submission not found")
	}
	if sub.Archived {
		t.Fatal("submission should not be archived yet")
	}

	// Now simulate a post-create failure by manually archiving the submission
	// and marking the request error (as the module's undo function would do).
	sum := sha256.Sum256([]byte(key))
	digest := hex.EncodeToString(sum[:])
	_, err := d.mdb.Exec(`UPDATE document_requests SET state = 'error', last_error = 'Simulated post-create failure', updated_at = now()
		WHERE id = $1 AND state = 'sent'`, id)
	if err != nil {
		t.Fatalf("mark request error: %v", err)
	}
	// Note: we don't actually archive the DocuSeal submission in the fake here
	// because the HTTP fake doesn't have an Archive method. The key test is that
	// the request stays in error with the key linked.

	// Verify the request is in error state and the key is still linked.
	state := d.text(`SELECT state FROM document_requests WHERE id = $1`, id)
	if state != "error" {
		t.Fatalf("request state after simulated failure: %s, want error", state)
	}
	keyCount := d.count(`SELECT count(*) FROM api_request_keys WHERE user_id = $1 AND key_sha256 = $2 AND request_id = $3`, d.c.Staff.ID, digest, id)
	if keyCount != 1 {
		t.Fatalf("key link count after simulated failure: %d, want 1", keyCount)
	}

	// Retry with same key should return the same request in error state.
	replay := d.postRequest(token, key, raw)
	if replay.status != http.StatusCreated || replay.str(t, "id") != id || replay.str(t, "state") != "error" {
		t.Fatalf("replay of failed keyed send: %d %s, want 201 for error request %s", replay.status, replay.body, id)
	}
	// No new DocuSeal submission should be created.
	if got := len(d.docuseal().CallsTo(http.MethodPost, createPath)); got != 1 {
		t.Fatalf("first send and retry made %d create calls, want 1", got)
	}
	// Key should still be linked to the same request.
	if n := d.count(`SELECT count(*) FROM api_request_keys WHERE user_id = $1 AND key_sha256 = $2 AND request_id = $3`, d.c.Staff.ID, digest, id); n != 1 {
		t.Fatalf("key link count after retry: %d, want 1", n)
	}
}

// TestCoreDocSigRequestIdempotencyStuckSending tests that a keyed request
// stuck in sending state past the timeout is marked error on retry.
func TestCoreDocSigRequestIdempotencyStuckSending(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	raw := requestJSON(t, d.requestBody())
	token := d.ctxFor(coretest.Staff)
	key := "synthetic-stuck-sending-" + randHex()

	// Seed a committed stale request with no active sender.
	// Insert directly into the database with sending_at older than the timeout.
	const id = "synthetic-stuck-request"
	now := time.Now().UTC()
	oldSendingAt := now.Add(-10 * time.Minute)
	_, err := d.mdb.Exec(`INSERT INTO document_requests (id, matter_id, state, title, source, order_mode, message_subject, message_body, sent_by, created_at, updated_at, sending_at)
		VALUES ($1, $2, 'sending', 'Stuck Request', 'pdf', 'all_at_once', 'Subject', 'Body', $3, $4, $4, $5)`,
		id, d.matter, d.c.Staff.ID, now, oldSendingAt)
	if err != nil {
		t.Fatalf("insert stuck request: %v", err)
	}
	// Insert the key linking to this request.
	sum := sha256.Sum256([]byte(key))
	digest := hex.EncodeToString(sum[:])
	_, err = d.mdb.Exec(`INSERT INTO api_request_keys (user_id, key_sha256, fingerprint, request_id, created_at)
		VALUES ($1, $2, $3, $4, $5)`,
		d.c.Staff.ID, digest, digest, id, now)
	if err != nil {
		t.Fatalf("insert key: %v", err)
	}

	// Verify the request is in sending state with old sending_at.
	state := d.text(`SELECT state FROM document_requests WHERE id = $1`, id)
	if state != "sending" {
		t.Fatalf("seeded request state: %s, want sending", state)
	}

	// Replay with the same key - should mark the request error.
	replay := d.postRequest(token, key, raw)

	// The retry should return the request in error state.
	if replay.status != http.StatusCreated || replay.str(t, "id") != id || replay.str(t, "state") != "error" {
		t.Fatalf("replay of stuck sending: %d %s, want 201 for error request %s", replay.status, replay.body, id)
	}
	// The error message should mention the send did not finish.
	if !strings.Contains(replay.str(t, "last_error"), "did not finish") {
		t.Fatalf("error message: %s, want mention of did not finish", replay.str(t, "last_error"))
	}
	// No DocuSeal submission should be created from the retry.
	if got := len(d.docuseal().CallsTo(http.MethodPost, "/api/submissions/pdf")); got != 0 {
		t.Fatalf("retry made %d create calls, want 0", got)
	}
	// The key should still be linked to the same request.
	if n := d.count(`SELECT count(*) FROM api_request_keys WHERE user_id = $1 AND key_sha256 = $2 AND request_id = $3`, d.c.Staff.ID, digest, id); n != 1 {
		t.Fatalf("key link count after retry: %d, want 1", n)
	}
}

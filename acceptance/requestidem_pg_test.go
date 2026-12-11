package acceptance

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"
)

func (d *docEnv) postRequest(token, key string, body []byte) resp {
	d.t.Helper()
	r, err := d.postRequestContext(d.ctx, token, key, body)
	if err != nil {
		d.t.Fatal(err)
	}
	return r
}

func (d *docEnv) postRequestContext(ctx context.Context, token, key string, body []byte) (resp, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.modURL()+"/api/requests", bytes.NewReader(body))
	if err != nil {
		return resp{}, err
	}
	req.Header.Set(coretest.ContextHeader, token)
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return resp{}, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	return resp{status: res.StatusCode, body: b}, err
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
	var random [3081]byte
	rand.Read(random[:])
	key := base64.RawURLEncoding.EncodeToString(random[:]) // 4108 ASCII characters.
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

func TestCoreDocSigRequestIdempotencyArchivedSend(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	body := d.requestBody()
	body["signers"] = []map[string]any{{"contact_id": d.avery, "deliver_by": []string{"portal"}}}
	raw := requestJSON(t, body)
	token := d.ctxFor(coretest.Staff)
	key := "synthetic-archived-" + randHex()
	const reason = "The copy for the client portal couldn't be filed on the matter."

	d.tr.failNext(http.MethodPost, "/api/v1/files", 1)
	first := d.postRequest(token, key, raw)
	if first.status != http.StatusBadGateway || first.str(t, "code") != "send_failed" {
		t.Fatalf("failed send: %d %s", first.status, first.body)
	}
	if subs := d.docuseal().Submissions(); len(subs) != 1 || !subs[0].Archived {
		t.Fatalf("failed send should leave one archived submission, got %+v", subs)
	}
	sum := sha256.Sum256([]byte(key))
	id := d.text(`SELECT k.request_id FROM api_request_keys k JOIN document_requests r ON r.id = k.request_id
		WHERE k.user_id = $1 AND k.key_sha256 = $2 AND r.state = 'error' AND r.last_error = $3`,
		d.c.Staff.ID, hex.EncodeToString(sum[:]), reason)
	replay := d.postRequest(token, key, raw)
	if replay.status != http.StatusCreated || replay.str(t, "id") != id || replay.str(t, "state") != "error" || replay.str(t, "last_error") != reason {
		t.Fatalf("replay of archived send: %d %s, want 201 for failed request %s", replay.status, replay.body, id)
	}
	if got := len(d.docuseal().CallsTo(http.MethodPost, "/api/submissions/pdf")); got != 1 {
		t.Fatalf("failed send and replay made %d create calls, want 1", got)
	}
}

func TestCoreDocSigRequestIdempotencyConcurrent(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	body := d.requestBody()
	versionPrefix := "/api/v1/files/" + body["file_id"].(string) + "/versions/"
	d.checkConcurrentRequests(body, func(r *http.Request) bool {
		return r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, versionPrefix) && strings.HasSuffix(r.URL.Path, "/download")
	})
}

func TestCoreDocSigRequestIdempotencyConcurrentDOCX(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	docx := d.upload(d.c.Staff, d.matter, "Letter.docx", "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
		[]byte("synthetic docx body"))
	body := map[string]any{
		"matter_id": d.matter, "file_id": docx,
		"signers": []map[string]any{{"contact_id": d.avery}},
		"fields":  []map[string]any{placed("s1", "signature", 1, 0.1, 0.8)},
	}
	d.checkConcurrentRequests(body, func(r *http.Request) bool {
		return r.Method == http.MethodPost && r.URL.Path == "/api/v1/files/"+docx+"/conversions"
	})
	if calls := d.c.Converter.Calls(); len(calls) != 1 || calls[0].To != "pdf" {
		t.Fatalf("converter calls %+v, want one PDF conversion", calls)
	}
	pdfs := 0
	for _, file := range d.files(d.matter) {
		if strings.HasSuffix(jsonStr(t, file, "name"), ".pdf") {
			pdfs++
		}
	}
	if pdfs != 1 {
		t.Fatalf("found %d PDFs on the matter, want 1", pdfs)
	}
}

func (d *docEnv) checkConcurrentRequests(body map[string]any, beforeInsert func(*http.Request) bool) {
	t := d.t
	t.Helper()
	ctx := requestTestContext(t)
	raw := requestJSON(t, body)
	token := d.ctxFor(coretest.Staff)
	key := "synthetic-concurrent-" + randHex()
	preparing, holdPreparation, releasePreparation := requestGate(ctx)
	creating, holdCreate, releaseCreate := requestGate(ctx)
	defer releasePreparation()
	defer releaseCreate()
	d.setHold(func(r *http.Request) {
		switch {
		case beforeInsert(r):
			holdPreparation()
		case r.Method == http.MethodPost && r.URL.Path == "/api/submissions/pdf":
			holdCreate()
		}
	})
	defer d.setHold(nil)
	type result struct {
		response resp
		err      error
	}
	start := func() <-chan result {
		ch := make(chan result, 1)
		go func() {
			r, err := d.postRequestContext(ctx, token, key, raw)
			ch <- result{r, err}
		}()
		return ch
	}
	first := start()
	select {
	case <-preparing:
	case returned := <-first:
		t.Fatalf("first call returned before preparation: %d %s (%v)", returned.response.status, returned.response.body, returned.err)
	case <-ctx.Done():
		t.Fatalf("waiting for first call to reach preparation: %v", ctx.Err())
	}
	second := start()
	// The first call is still before the insert. Observe the second in Postgres
	// before releasing the first, so a replay after a completed send can't pass.
	const keyWait = `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'advisory' AND objsubid = 1 AND NOT granted
		AND database = (SELECT oid FROM pg_database WHERE datname = current_database()))`
	probe := time.NewTicker(5 * time.Millisecond)
	defer probe.Stop()
	for {
		var waiting bool
		if err := d.mdb.QueryRowContext(ctx, keyWait).Scan(&waiting); err != nil {
			t.Fatalf("checking for a request waiting on the key: %v", err)
		}
		if waiting {
			break
		}
		select {
		case returned := <-second:
			t.Fatalf("second call returned without waiting on the key: %d %s (%v)", returned.response.status, returned.response.body, returned.err)
		case <-creating:
			t.Fatal("a call reached DocuSeal before the first call finished preparing")
		case <-ctx.Done():
			t.Fatalf("waiting for second call to block on the key: %v", ctx.Err())
		case <-probe.C:
		}
	}
	releasePreparation()
	var replay, sender result
	select {
	case replay = <-second:
	case <-ctx.Done():
		t.Fatalf("waiting for replay while DocuSeal is held: %v", ctx.Err())
	}
	releaseCreate()
	select {
	case sender = <-first:
	case <-ctx.Done():
		t.Fatalf("waiting for original send: %v", ctx.Err())
	}
	if sender.err != nil || replay.err != nil {
		t.Fatalf("send error %v, replay error %v", sender.err, replay.err)
	}
	sent, again := sender.response, replay.response

	if sent.status != http.StatusCreated || again.status != http.StatusCreated || sent.str(t, "id") != again.str(t, "id") {
		t.Fatalf("concurrent sends: %d %s and %d %s, want 201 and the same request", sent.status, sent.body, again.status, again.body)
	}
	if sent.str(t, "state") != "sent" || again.str(t, "state") != "sending" {
		t.Fatalf("concurrent sends: send response %s, replay response %s, want sent and sending", sent.body, again.body)
	}
	if got := len(d.docuseal().Submissions()); got != 1 {
		t.Fatalf("concurrent sends made %d submissions, want 1", got)
	}
	if got := d.count(`SELECT count(*) FROM document_requests`); got != 1 {
		t.Fatalf("concurrent sends made %d requests, want 1", got)
	}
}

func requestGate(ctx context.Context) (reached <-chan struct{}, hold, release func()) {
	entered, released := make(chan struct{}), make(chan struct{})
	var first sync.Once
	return entered, func() {
		wait := false
		first.Do(func() {
			wait = true
			close(entered)
		})
		if wait {
			select {
			case <-released:
			case <-ctx.Done():
			}
		}
	}, sync.OnceFunc(func() { close(released) })
}

func requestTestContext(t *testing.T) context.Context {
	t.Helper()
	deadline, ok := t.Deadline()
	if !ok {
		// CI disables the suite deadline. Use Go's usual test budget for these waits.
		deadline = time.Now().Add(10 * time.Minute)
	}
	ctx, cancel := context.WithDeadline(t.Context(), deadline)
	t.Cleanup(cancel)
	return ctx
}

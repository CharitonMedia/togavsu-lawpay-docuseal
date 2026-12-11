package acceptance

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"
)

func (d *docEnv) postRequest(token, key string, body []byte) resp {
	d.t.Helper()
	r, err := d.postRequestContext(requestTestContext(d.t), token, key, body)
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
	return resp{status: res.StatusCode, body: b, header: res.Header}, err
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

func TestCoreDocSigRequestIdempotencyConcurrentReplays(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	ctx := requestTestContext(t)
	raw := requestJSON(t, d.requestBody())
	token := d.ctxFor(coretest.Staff)
	key := "synthetic-committed-" + randHex()
	first := d.postRequest(token, key, raw)
	if first.status != http.StatusCreated {
		t.Fatalf("first send: %d %s", first.status, first.body)
	}
	id := first.str(t, "id")

	// Hold this key's lock to verify that committed replays bypass it.
	digest := sha256.Sum256([]byte(key))
	lockHash := sha256.Sum256([]byte("api_request_keys\x00" + d.c.Staff.ID + "\x00" + hex.EncodeToString(digest[:])))
	tx, err := d.mdb.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, int64(binary.BigEndian.Uint64(lockHash[:]))); err != nil {
		t.Fatal(err)
	}

	start := make(chan struct{})
	type result struct {
		replay resp
		err    error
	}
	replays := make(chan result, 2)
	for range 2 {
		go func() {
			<-start
			replay, err := d.postRequestContext(ctx, token, key, raw)
			replays <- result{replay, err}
		}()
	}
	close(start)
	for range 2 {
		select {
		case out := <-replays:
			if out.err != nil || out.replay.status != http.StatusCreated || out.replay.str(t, "id") != id || out.replay.str(t, "state") != "sent" {
				t.Errorf("replay: %d %s (%v), want 201 and sent for %s", out.replay.status, out.replay.body, out.err, id)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

func TestCoreDocSigRequestIdempotencyConcurrentDOCX(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	body := d.docxRequestBody()
	conversionPath := "/api/v1/files/" + body["file_id"].(string) + "/conversions"
	d.checkConcurrentRequests(body, func(r *http.Request) bool {
		return r.Method == http.MethodPost && r.URL.Path == conversionPath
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

func (d *docEnv) docxRequestBody() map[string]any {
	d.t.Helper()
	docx := d.upload(d.c.Staff, d.matter, "Letter.docx", "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
		[]byte("synthetic docx body"))
	return map[string]any{
		"matter_id": d.matter, "file_id": docx,
		"signers": []map[string]any{{"contact_id": d.avery}},
		"fields":  []map[string]any{placed("s1", "signature", 1, 0.1, 0.8)},
	}
}

func TestCoreDocSigRequestIdempotencyDOCXCleanup(t *testing.T) {
	for _, mode := range []string{"keyed", "unkeyed"} {
		t.Run(mode, func(t *testing.T) {
			d := newDocEnv(t, docOpts{edition: "pro"})
			body := d.docxRequestBody()
			token := d.ctxFor(coretest.Staff)
			key := ""
			if mode == "keyed" {
				key = "synthetic-docx-cleanup-" + randHex()
			}

			body["subject"] = "First line\nSecond line"
			invalid := d.postRequest(token, key, requestJSON(t, body))
			if invalid.status != http.StatusUnprocessableEntity || invalid.str(t, "code") != "validation_failed" {
				t.Fatalf("invalid subject: %d %s", invalid.status, invalid.body)
			}
			if calls := d.c.Converter.Calls(); len(calls) != 0 {
				t.Fatalf("invalid request made %d conversions, want 0", len(calls))
			}
			delete(body, "subject")
			raw := requestJSON(t, body)

			d.tr.failNextLike(http.MethodGet, "/api/v1/files/", "/download", 1)
			failed := d.postRequest(token, key, raw)
			if failed.status != http.StatusServiceUnavailable || failed.str(t, "code") != "unavailable" {
				t.Fatalf("converted PDF download: %d %s", failed.status, failed.body)
			}
			if n := len(d.c.Converter.Calls()); n != 1 {
				t.Fatalf("failed request made %d conversions, want 1", n)
			}
			if files := d.files(d.matter); len(files) != 1 || files[0]["id"] != body["file_id"] {
				t.Fatalf("after failed download, active matter files = %+v, want only the original DOCX", files)
			}
			if n := d.count(`SELECT count(*) FROM api_request_keys`); n != 0 {
				t.Fatalf("failed request left %d key rows, want 0", n)
			}
			if n := d.count(`SELECT count(*) FROM document_requests`); n != 0 {
				t.Fatalf("failed download left %d requests, want 0", n)
			}

			retry := d.postRequest(token, key, raw)
			if retry.status != http.StatusCreated || retry.str(t, "state") != "sent" {
				t.Fatalf("retry: %d %s, want 201 and sent", retry.status, retry.body)
			}
			if n := len(d.c.Converter.Calls()); n != 2 {
				t.Fatalf("failed request and retry made %d conversions, want 2", n)
			}
			if n := len(d.files(d.matter)); n != 2 {
				t.Fatalf("after retry, found %d active matter files, want the DOCX and one PDF", n)
			}
		})
	}
}

func TestCoreDocSigRequestIdempotencyDOCXCancellation(t *testing.T) {
	ctx := requestTestContext(t)
	converting := make(chan struct{})
	var first sync.Once
	d := newDocEnv(t, docOpts{edition: "pro", maxOpenConns: 1, afterCoreCall: func(r *http.Request, res *http.Response) error {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/conversions") {
			return nil
		}
		hold := false
		first.Do(func() { hold = true })
		if !hold {
			return nil
		}
		// The core made the PDF. Hold its buffered response until the caller cancels.
		body, err := io.ReadAll(res.Body)
		if err != nil {
			return err
		}
		_ = res.Body.Close()
		res.Body = io.NopCloser(bytes.NewReader(body))
		close(converting)
		select {
		case <-r.Context().Done():
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}})
	raw := requestJSON(t, d.docxRequestBody())
	token := d.ctxFor(coretest.Staff)
	key := "synthetic-cancel-" + randHex()
	cleaning, holdCleanup, releaseCleanup := requestGate(ctx)
	defer releaseCleanup()
	d.setHold(func(r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/trash") {
			holdCleanup()
		}
	})
	defer d.setHold(nil)

	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	req := httptest.NewRequestWithContext(callCtx, http.MethodPost, "/api/requests", bytes.NewReader(raw))
	req.Header.Set(coretest.ContextHeader, token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", key)
	recorded := httptest.NewRecorder()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		d.server().Handler().ServeHTTP(recorded, req)
	}()
	select {
	case <-converting:
	case <-finished:
		t.Fatalf("first call returned before conversion: %d %s", recorded.Code, recorded.Body)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	cancel()
	select {
	case <-cleaning:
	case <-finished:
		t.Fatalf("first call returned before trying to remove the converted PDF: %d %s", recorded.Code, recorded.Body)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	// The retry needs the same lock and the only database connection while cleanup waits.
	retry, err := d.postRequestContext(ctx, token, key, raw)
	if err != nil || retry.status != http.StatusCreated || retry.str(t, "state") != "sent" {
		t.Fatalf("retry after cancellation: %d %s (%v), want 201 and sent", retry.status, retry.body, err)
	}
	releaseCleanup()
	select {
	case <-finished:
	case <-ctx.Done():
		t.Fatalf("waiting for the cancelled call to finish: %v", ctx.Err())
	}
	if files := d.files(d.matter); len(files) != 2 {
		t.Fatalf("after cancellation and retry, active matter files = %+v, want the DOCX and one PDF", files)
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
	first := make(chan result, 1)
	go func() {
		r, err := d.postRequestContext(ctx, token, key, raw)
		first <- result{r, err}
	}()
	select {
	case <-preparing:
	case returned := <-first:
		t.Fatalf("first call returned before preparation: %d %s (%v)", returned.response.status, returned.response.body, returned.err)
	case <-ctx.Done():
		t.Fatalf("waiting for first call to reach preparation: %v", ctx.Err())
	}
	busy, err := d.postRequestContext(ctx, token, key, raw)
	if err != nil {
		t.Fatalf("second call while the first is preparing: %v", err)
	}
	const retryMessage = "A request with this key is still being prepared. Retry with the same key and body."
	if busy.status != http.StatusConflict || busy.header.Get("Retry-After") != "1" ||
		busy.str(t, "code") != "request_in_progress" || busy.str(t, "message") != retryMessage {
		t.Fatalf("second call while the first is preparing: %d %s, Retry-After %q", busy.status, busy.body, busy.header.Get("Retry-After"))
	}
	releasePreparation()
	select {
	case <-creating:
	case returned := <-first:
		t.Fatalf("first call returned before reaching DocuSeal: %d %s (%v)", returned.response.status, returned.response.body, returned.err)
	case <-ctx.Done():
		t.Fatalf("waiting for the first call to commit and reach DocuSeal: %v", ctx.Err())
	}
	again, err := d.postRequestContext(ctx, token, key, raw)
	if err != nil {
		t.Fatalf("replaying the request while DocuSeal is held: %v", err)
	}
	releaseCreate()
	var sender result
	select {
	case sender = <-first:
	case <-ctx.Done():
		t.Fatalf("waiting for original send: %v", ctx.Err())
	}
	if sender.err != nil {
		t.Fatalf("original send: %v", sender.err)
	}
	sent := sender.response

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

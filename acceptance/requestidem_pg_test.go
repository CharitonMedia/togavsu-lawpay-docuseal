package acceptance

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"hash/fnv"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CharitonMedia/togavsu-lawpay-docuseal/adapters"
	"github.com/CharitonMedia/togavsu-lawpay-docuseal/fake"
	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"
)

const (
	docxPDF            = "%PDF-1.4\n% synthetic DOCX converted to PDF\n%%EOF\n"
	requestWait        = 5 * time.Second
	pdfCreatePath      = "/api/submissions/pdf"
	otherDocuSealHost  = "docuseal-other.example.com"
	portalCopyFilename = "Letter (sent for signature).pdf"
)

func (d *docEnv) postRequest(token, key string, body []byte) resp {
	d.t.Helper()
	ctx, cancel := context.WithTimeout(d.t.Context(), requestWait)
	defer cancel()
	return waitRequest(d.t, ctx, d.startRequest(ctx, token, key, body))
}

type requestResult struct {
	resp resp
	err  error
}

func (d *docEnv) startRequest(ctx context.Context, token, key string, body []byte) <-chan requestResult {
	result := make(chan requestResult, 1)
	url := d.modURL() + "/api/requests"
	go func() {
		r, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			result <- requestResult{err: err}
			return
		}
		r.Header.Set(coretest.ContextHeader, token)
		r.Header.Set("Content-Type", "application/json")
		if key != "" {
			r.Header.Set("Idempotency-Key", key)
		}
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			result <- requestResult{err: err}
			return
		}
		defer res.Body.Close()
		raw, err := io.ReadAll(res.Body)
		result <- requestResult{resp{res.StatusCode, raw}, err}
	}()
	return result
}

func waitRequest(t *testing.T, ctx context.Context, result <-chan requestResult) resp {
	t.Helper()
	select {
	case got := <-result:
		if got.err != nil {
			t.Fatal(got.err)
		}
		return got.resp
	case <-ctx.Done():
		t.Fatalf("waiting for request response: %v", ctx.Err())
		return resp{}
	}
}

func waitRequestBarrier(t *testing.T, ctx context.Context, reached <-chan struct{}, stage string) {
	t.Helper()
	select {
	case <-reached:
	case <-ctx.Done():
		t.Fatalf("waiting for %s: %v", stage, ctx.Err())
	}
}

func holdRequest(ctx context.Context, reached chan<- struct{}, release <-chan struct{}) {
	select {
	case reached <- struct{}{}:
	default:
	}
	select {
	case <-release:
	case <-ctx.Done():
	}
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
	d.c.Converter.SetResult("pdf", []byte(docxPDF))
	docx := d.upload(d.c.Staff, d.matter, "Letter.docx", "application/vnd.openxmlformats-officedocument.wordprocessingml.document", []byte("synthetic DOCX body"))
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
		"signers": []map[string]any{{"role": "Client", "contact_id": d.avery}, {"role": "Firm", "user_id": d.riley}},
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
	// Map to visible ASCII so HTTP preserves the full key.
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
	if got := len(d.docuseal().CallsTo(http.MethodPost, pdfCreatePath)); got != 1 {
		t.Fatalf("first send and retry made %d create calls, want 1", got)
	}
}

func TestCoreDocSigRequestIdempotencyConcurrent(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	raw := requestJSON(t, d.requestBodyTemplate())
	token := d.ctxFor(coretest.Staff)
	key := "synthetic-concurrent-" + randHex()

	ctx, cancel := context.WithTimeout(t.Context(), requestWait)
	defer cancel()
	// Each GetMatter call here follows an initial key miss and precedes the insert.
	reached := make(chan struct{}, 2)
	release := make(chan struct{})
	releaseBoth := sync.OnceFunc(func() { close(release) })
	defer releaseBoth()
	d.setCoreHold(func(r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/matters/"+d.matter {
			holdRequest(ctx, reached, release)
		}
	})
	first := d.startRequest(ctx, token, key, raw)
	second := d.startRequest(ctx, token, key, raw)
	waitRequestBarrier(t, ctx, reached, "first template lookup")
	waitRequestBarrier(t, ctx, reached, "second template lookup")
	releaseBoth()

	d.assertSameRequest(waitRequest(t, ctx, first), waitRequest(t, ctx, second))
	if n := len(d.docuseal().CallsTo(http.MethodPost, "/api/submissions")); n != 1 {
		t.Fatalf("template sends made %d DocuSeal create calls, want 1", n)
	}
}

func TestCoreDocSigRequestIdempotencyConcurrentDOCX(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro", maxModuleConns: 2})
	body := d.requestBodyDOCX()
	beforeFiles := len(d.files(d.matter))
	// Exercise the saved layout read while the key transaction holds a connection.
	fields := body["fields"]
	delete(body, "fields")
	body["use_layout"] = true
	layout := d.api(http.MethodPut, "/api/layouts/"+body["file_id"].(string), coretest.Staff, map[string]any{
		"signers": []map[string]string{{"key": "s1", "role": "Signer"}}, "fields": fields,
	})
	if layout.status != http.StatusOK {
		t.Fatalf("save layout: %d %s", layout.status, layout.body)
	}
	raw := requestJSON(t, body)
	token := d.ctxFor(coretest.Staff)
	key := "synthetic-concurrent-docx-" + randHex()

	ctx, cancel := context.WithTimeout(t.Context(), requestWait)
	defer cancel()
	reached, release := make(chan struct{}, 1), make(chan struct{})
	releaseConversion := sync.OnceFunc(func() { close(release) })
	defer releaseConversion()
	d.setCoreHold(func(r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/conversions") {
			holdRequest(ctx, reached, release)
		}
	})
	first := d.startRequest(ctx, token, key, raw)
	waitRequestBarrier(t, ctx, reached, "the first DOCX conversion")
	second := d.startRequest(ctx, token, key, raw)

	// Observe the second request waiting for the first one's lock in Postgres.
	d.waitForKeyLock(ctx, requestKeyDigest(key))
	releaseConversion()
	d.assertSameRequest(waitRequest(t, ctx, first), waitRequest(t, ctx, second))
	if calls := d.c.Converter.Calls(); len(calls) != 1 {
		t.Fatalf("converter called %d times, want 1", len(calls))
	}
	if added := len(d.files(d.matter)) - beforeFiles; added != 1 {
		t.Fatalf("concurrent sends added %d files, want one converted PDF", added)
	}
}

func (d *docEnv) waitForKeyLock(ctx context.Context, digest string) {
	d.t.Helper()
	h := fnv.New64a()
	_, _ = h.Write([]byte(d.c.Staff.ID + "\x00" + digest))
	high, low := h.Sum64()>>32, h.Sum64()&0xffffffff
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var waiting bool
		err := d.mdb.QueryRowContext(ctx, `SELECT EXISTS (SELECT FROM pg_locks
			WHERE locktype = 'advisory' AND NOT granted AND classid = $1::oid AND objid = $2::oid
			AND objsubid = 1 AND database = (SELECT oid FROM pg_database WHERE datname = current_database()))`,
			uint32(high), uint32(low)).Scan(&waiting)
		if err != nil {
			d.t.Fatalf("checking for the key lock: %v", err)
		}
		if waiting {
			return
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			d.t.Fatalf("second request never waited for the key lock: %v", ctx.Err())
		}
	}
}

func (d *docEnv) assertSameRequest(first, second resp) {
	t := d.t
	t.Helper()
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

func TestCoreDocSigRequestIdempotencySingleConnection(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro", maxModuleConns: 1})
	raw := requestJSON(t, d.requestBody())
	token := d.ctxFor(coretest.Staff)
	key := "synthetic-single-connection-" + randHex()
	first := d.postRequest(token, key, raw)
	replay := d.postRequest(token, key, raw)
	d.assertSameRequest(first, replay)
	if signers, _ := replay.json(t)["signers"].([]any); len(signers) != 1 {
		t.Fatalf("replay signers: %v, want one", signers)
	}
}

func TestCoreDocSigRequestIdempotencyKeyedErrorKept(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	raw := requestJSON(t, d.portalRequestBody())
	token := d.ctxFor(coretest.Staff)
	key := "synthetic-keyed-error-" + randHex()

	d.tr.failNext(http.MethodPost, "/api/v1/files", 1)
	first := d.postRequest(token, key, raw)
	if first.status != http.StatusBadGateway || first.str(t, "code") != "send_failed" ||
		!strings.Contains(first.str(t, "message"), "couldn't be shared") {
		t.Fatalf("send with refused portal upload: %d %s", first.status, first.body)
	}
	d.assertArchivedSend()
	id := d.keyedRequestID(key)
	d.assertErrorReplay(d.postRequest(token, key, raw), id, "couldn't be shared")
	d.assertArchivedSend()
}

func TestCoreDocSigRequestIdempotencyStuckSending(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		name := "expired lease"
		if legacy {
			name = "before the lease"
		}
		t.Run(name, func(t *testing.T) {
			d := newDocEnv(t, docOpts{edition: "pro"})
			raw := requestJSON(t, d.requestBody())
			token := d.ctxFor(coretest.Staff)
			key := "synthetic-stuck-sending-" + randHex()
			const id = "synthetic-stuck-request"
			d.execRequestSQL(`INSERT INTO document_requests (id, matter_id, state, title, source, order_mode, sent_by,
				created_at, updated_at, send_lease_until) VALUES ($1, $2, 'sending', 'Stuck Request', 'pdf', 'all_at_once', $3,
				now() - interval '1 hour', now(), CASE WHEN $4 THEN NULL ELSE now() - interval '1 minute' END)`,
				id, d.matter, d.c.Staff.ID, legacy)
			fingerprint := sha256.Sum256(append([]byte(d.matter+"\x00"), raw...))
			d.execRequestSQL(`INSERT INTO api_request_keys (user_id, key_sha256, fingerprint, request_id, created_at)
				VALUES ($1, $2, $3, $4, now())`, d.c.Staff.ID, requestKeyDigest(key), hex.EncodeToString(fingerprint[:]), id)
			if legacy {
				recent := d.postRequest(token, key, raw)
				if recent.status != http.StatusCreated || recent.str(t, "state") != "sending" {
					t.Fatalf("legacy send in the grace period: %d %s", recent.status, recent.body)
				}
				d.execRequestSQL(`UPDATE document_requests SET updated_at = now() - interval '1 hour' WHERE id = $1`, id)
			}
			d.assertErrorReplay(d.postRequest(token, key, raw), id, "did not finish")
			d.assertErrorReplay(d.postRequest(token, key, raw), id, "did not finish")
			if got := len(d.docuseal().CallsTo(http.MethodPost, pdfCreatePath)); got != 0 {
				t.Fatalf("retry made %d create calls, want 0", got)
			}
			if linked := d.keyedRequestID(key); linked != id {
				t.Fatalf("key links to %s, want %s", linked, id)
			}
		})
	}
}

func TestCoreDocSigRequestIdempotencyFinalSendRace(t *testing.T) {
	for _, beforeCore := range []bool{false, true} {
		name := "shared before rollback"
		if beforeCore {
			name = "shared publish arrives after rollback"
		}
		t.Run(name, func(t *testing.T) {
			reached, allow := make(chan struct{}, 1), make(chan struct{})
			isShare := func(req *http.Request) bool {
				return req.Method == http.MethodPost && req.URL.Path == "/api/v1/files" &&
					strings.HasPrefix(req.Header.Get("Idempotency-Key"), "lpds-sent-")
			}
			d := newDocEnv(t, docOpts{edition: "pro", afterCore: func(req *http.Request, res *http.Response) error {
				if !beforeCore && isShare(req) && res.StatusCode == http.StatusCreated {
					holdRequest(t.Context(), reached, allow)
				}
				return nil
			}})
			if beforeCore {
				d.setCoreHold(func(req *http.Request) {
					if isShare(req) {
						holdRequest(t.Context(), reached, allow)
					}
				})
			}
			raw := requestJSON(t, d.portalRequestBody())
			token := d.ctxFor(coretest.Staff)
			key := "synthetic-final-send-race-" + randHex()
			before := len(d.files(d.matter))
			ctx, cancel := context.WithTimeout(t.Context(), requestWait)
			defer cancel()
			release := sync.OnceFunc(func() { close(allow) })
			defer release()

			sender := d.startRequest(ctx, token, key, raw)
			waitRequestBarrier(t, ctx, reached, "the shared portal publication")
			id := d.keyedRequestID(key)
			if n := d.count(`SELECT count(*) FROM document_requests WHERE id = $1
				AND sent_file_id IS NULL AND send_portal_upload_id IS NOT NULL`, id); n != 1 {
				t.Fatal("share intent was not stored before publication")
			}
			if !beforeCore {
				d.portalCopy(true)
			}

			d.execRequestSQL(`UPDATE document_requests SET created_at = now() - interval '1 hour' WHERE id = $1`, id)
			active := d.postRequest(token, key, raw)
			if active.status != http.StatusCreated || active.str(t, "id") != id || active.str(t, "state") != "sending" ||
				active.str(t, "status") != "sending" || active.str(t, "label") != "Sending" {
				t.Fatalf("retry with an active lease: %d %s", active.status, active.body)
			}

			// Let recovery finish before the original sender resumes.
			d.execRequestSQL(`UPDATE document_requests SET send_lease_until = now() - interval '1 second' WHERE id = $1`, id)
			d.assertErrorReplay(d.postRequest(token, key, raw), id, "did not finish")
			copyID := d.portalCopy(false)
			if n := d.count(`SELECT count(*) FROM document_requests WHERE id = $1 AND send_cleanup_pending`, id); n != 0 {
				t.Fatal("rollback did not finish while the sender was paused")
			}
			d.assertArchivedSend()
			release()
			first := waitRequest(t, ctx, sender)
			if first.status != http.StatusConflict || first.str(t, "code") != "send_aborted" {
				t.Fatalf("send after losing its lease: %d %s", first.status, first.body)
			}
			if file := d.portalCopy(false); file != copyID || len(d.files(d.matter))-before != 1 {
				t.Fatalf("late publication changed the portal copy: %s, first %s", file, copyID)
			}
			if n := d.count(`SELECT count(*) FROM signer_deliveries WHERE request_id = $1 AND status = 'sent'`, id); n != 0 {
				t.Fatalf("aborted send delivered %d links, want 0", n)
			}
			d.assertErrorReplay(d.postRequest(token, key, raw), id, "did not finish")
		})
	}
}

func TestCoreDocSigRequestIdempotencyFinalUpdateFailure(t *testing.T) {
	for _, unshareFails := range []bool{false, true} {
		name := "undo"
		if unshareFails {
			name = "unshare refused"
		}
		t.Run(name, func(t *testing.T) {
			var d *docEnv
			d = newDocEnv(t, docOpts{edition: "pro"})
			if unshareFails {
				d.tr.failNextLike(http.MethodPatch, "/api/v1/files/", "", 1)
			}
			raw := requestJSON(t, d.portalRequestBody())
			token, key := d.ctxFor(coretest.Staff), "synthetic-final-update-"+randHex()
			d.execRequestSQL(`CREATE FUNCTION refuse_final_send() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN RAISE EXCEPTION 'synthetic failure saving sent state'; END $$`)
			d.execRequestSQL(`CREATE TRIGGER refuse_final_send BEFORE UPDATE OF state ON document_requests
				FOR EACH ROW WHEN (NEW.state = 'sent') EXECUTE FUNCTION refuse_final_send()`)
			first := d.postRequest(token, key, raw)
			if first.status != http.StatusBadGateway || !strings.Contains(first.str(t, "message"), "final send status") {
				t.Fatalf("failed final update: %d %s", first.status, first.body)
			}
			d.assertArchivedSend()
			id := d.keyedRequestID(key)
			if unshareFails {
				file := d.portalCopy(true)
				ex := d.api(http.MethodGet, "/api/exceptions?kind=portal_copy_shared", coretest.Admin, nil)
				rows := list(ex.json(t))
				if len(rows) != 1 || rows[0]["title"] != "A shared portal copy needs attention" || rows[0]["transaction_id"] != file {
					t.Fatalf("portal copy exception: %d %s", ex.status, ex.body)
				}
				if n := d.c.Count(`SELECT count(*) FROM core.notifications WHERE title = $1`, "A shared portal copy needs attention"); n == 0 {
					t.Fatal("the portal copy exception did not notify staff")
				}
			}
			d.assertErrorReplay(d.postRequest(token, key, raw), id, "final send status")
			d.portalCopy(false)
		})
	}
}

func TestCoreDocSigRequestIdempotencyDeliveryRecovery(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro", texting: true})
	body := d.portalRequestBody()
	body["signers"] = []map[string]any{{"contact_id": d.avery, "deliver_by": []string{"email", "text"}}}
	body["reminders"] = map[string]int{"every_days": 1, "max": 1}
	raw := requestJSON(t, body)
	token, key := d.ctxFor(coretest.Staff), "synthetic-delivery-recovery-"+randHex()
	d.execRequestSQL(`CREATE FUNCTION refuse_delivery_claim() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'synthetic interruption before calling mail or texting'; END $$`)
	d.execRequestSQL(`CREATE TRIGGER refuse_delivery_claim BEFORE INSERT ON signer_deliveries
		FOR EACH ROW WHEN (NEW.code = 'delivery_attempting') EXECUTE FUNCTION refuse_delivery_claim()`)
	first := d.postRequest(token, key, raw)
	if first.status != http.StatusCreated || first.str(t, "state") != "sent" {
		t.Fatalf("send with interrupted link delivery: %d %s", first.status, first.body)
	}
	id := first.str(t, "id")
	sid := d.text(`SELECT id FROM signers WHERE request_id = $1 AND status = 'sent' AND initial_delivery_pending`, id)
	if n := d.count(`SELECT count(*) FROM reminder_schedule WHERE signer_id = $1 AND next_at IS NOT NULL`, sid); n != 1 {
		t.Fatal("the reminder was not scheduled with the signer transition")
	}
	const deliveries = `SELECT count(*) FROM signer_deliveries WHERE request_id = $1 AND status = 'sent'`
	if n := d.count(deliveries, id); n != 0 {
		t.Fatalf("interrupted send made %d deliveries, want 0", n)
	}
	d.execRequestSQL(`DROP TRIGGER refuse_delivery_claim ON signer_deliveries`)
	d.sweep()
	d.sweep()
	if d.sent(sid, "email", "link") != 1 || d.sent(sid, "text", "link") != 1 {
		t.Fatal("recovery did not send one initial email and one text")
	}
	if n := d.count(`SELECT count(*) FROM signers WHERE id = $1 AND initial_delivery_pending`, sid); n != 0 {
		t.Fatal("initial delivery remained pending")
	}
	d.assertSameRequest(first, d.postRequest(token, key, raw))
}

func TestCoreDocSigRequestIdempotencyLostDeliveryResult(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro", texting: true})
	body := d.portalRequestBody()
	body["signers"] = []map[string]any{{"contact_id": d.avery, "deliver_by": []string{"email", "text"}}}
	d.execRequestSQL(`CREATE FUNCTION refuse_delivery_result() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'synthetic interruption after mail accepted delivery'; END $$`)
	d.execRequestSQL(`CREATE TRIGGER refuse_delivery_result BEFORE UPDATE ON signer_deliveries
		FOR EACH ROW WHEN (NEW.channel = 'email' AND NEW.status = 'sent') EXECUTE FUNCTION refuse_delivery_result()`)
	raw := requestJSON(t, body)
	first := d.postRequest(d.ctxFor(coretest.Staff), "synthetic-lost-delivery-result-"+randHex(), raw)
	if first.status != http.StatusCreated {
		t.Fatalf("send: %d %s", first.status, first.body)
	}
	sid := d.text(`SELECT id FROM signers WHERE request_id = $1 AND initial_delivery_pending`, first.str(t, "id"))
	if n := len(d.tr.of(http.MethodPost, "/api/v1/mail/messages")); n != 1 {
		t.Fatalf("first send made %d mails, want 1", n)
	}
	d.execRequestSQL(`DROP TRIGGER refuse_delivery_result ON signer_deliveries`)
	d.execRequestSQL(`UPDATE signer_deliveries SET at = now() - interval '1 hour' WHERE signer_id = $1 AND code = 'delivery_attempting'`, sid)
	d.sweep()
	d.sweep()
	if n := len(d.tr.of(http.MethodPost, "/api/v1/mail/messages")); n != 1 {
		t.Fatalf("recovery made %d mails, want 1 total", n)
	}
	if d.sent(sid, "text", "link") != 1 {
		t.Fatal("recovery did not send the text that had not started")
	}
	if note := d.text(`SELECT delivery_note FROM signers WHERE id = $1`, sid); !strings.Contains(note, "email delivery outcome is unknown") {
		t.Fatalf("delivery note: %q", note)
	}
}

func TestCoreDocSigRequestIdempotencyLostShareResponse(t *testing.T) {
	var lost atomic.Bool
	d := newDocEnv(t, docOpts{edition: "pro", afterCore: func(req *http.Request, res *http.Response) error {
		if req.Method == http.MethodPost && req.URL.Path == "/api/v1/files" &&
			strings.HasPrefix(req.Header.Get("Idempotency-Key"), "lpds-sent-") &&
			res.StatusCode == http.StatusCreated && lost.CompareAndSwap(false, true) {
			return io.ErrUnexpectedEOF
		}
		return nil
	}})
	raw := requestJSON(t, d.portalRequestBody())
	token, key := d.ctxFor(coretest.Staff), "synthetic-lost-share-"+randHex()
	first := d.postRequest(token, key, raw)
	if first.status != http.StatusBadGateway || !strings.Contains(first.str(t, "message"), "couldn't be shared") {
		t.Fatalf("lost share response: %d %s", first.status, first.body)
	}
	id := d.keyedRequestID(key)
	d.portalCopy(false)
	d.assertArchivedSend()
	d.assertErrorReplay(d.postRequest(token, key, raw), id, "couldn't be shared")
}

func TestCoreDocSigRequestIdempotencyLostCreateResponse(t *testing.T) {
	var bounded, cleanupBounded atomic.Bool
	d := newDocEnv(t, docOpts{edition: "pro", afterDocuSeal: func(req *http.Request, _ *http.Response) error {
		if req.Method == http.MethodPost && req.URL.Path == pdfCreatePath {
			deadline, ok := req.Context().Deadline()
			bounded.Store(ok && time.Until(deadline) <= 5*time.Minute)
			// DocuSeal created the submission before the HTTP response timed out.
			return context.DeadlineExceeded
		}
		if req.Method == http.MethodDelete {
			deadline, ok := req.Context().Deadline()
			cleanupBounded.Store(ok && time.Until(deadline) <= time.Minute && req.Context().Err() == nil)
		}
		return nil
	}})
	raw := requestJSON(t, d.requestBody())
	token, key := d.ctxFor(coretest.Staff), "synthetic-lost-create-"+randHex()
	first := d.postRequest(token, key, raw)
	if first.status != http.StatusBadGateway || first.str(t, "code") != "docuseal_failed" {
		t.Fatalf("lost create response: %d %s", first.status, first.body)
	}
	if !bounded.Load() || !cleanupBounded.Load() {
		t.Fatal("create and cleanup must have separate bounded contexts")
	}
	d.assertArchivedSend()
	d.assertErrorReplay(d.postRequest(token, key, raw), d.keyedRequestID(key), "may need checking")
}

func TestCoreDocSigRequestIdempotencyCleanupUsesOrigin(t *testing.T) {
	otherKey := "synthetic-docuseal-" + randHex()
	other := fake.NewDocuSealServer(otherKey)
	defer other.Close()
	other.Pro = true
	otherBase := "https://" + otherDocuSealHost
	otherDS := adapters.NewDocuSealHTTP(otherBase, otherKey, &http.Client{Transport: other.TransportFor(otherDocuSealHost)})
	unrelated := createUnrelatedSubmission(t, otherDS)
	d := newDeferredCleanupEnv(t, other)
	key, raw := d.leaveFailedSubmission()
	original := d.docuseal().Last()
	if unrelated.ID != original.ID {
		t.Fatalf("fixtures need the same numeric ID, got %s and %s", unrelated.ID, original.ID)
	}

	d.setting("docuseal_base_url", otherBase)
	d.setting("docuseal_api_key", otherKey)
	d.sweep()
	d.assertArchivedSend()
	if other.Last().Archived {
		t.Fatal("the new instance's unrelated submission was archived")
	}
	id := d.keyedRequestID(key)
	d.assertErrorReplay(d.postRequest(d.ctxFor(coretest.Staff), key, raw), id, "final send status")
	if n := d.count(`SELECT count(*) FROM document_requests WHERE id = $1 AND send_cleanup_pending`, id); n != 0 {
		t.Fatal("cleanup is still pending after the original was archived")
	}
}

func TestCoreDocSigRequestIdempotencyCleanupVerifiesExternalID(t *testing.T) {
	d := newDeferredCleanupEnv(t, nil)
	key, _ := d.leaveFailedSubmission()
	id := d.keyedRequestID(key)
	ds := adapters.NewDocuSealHTTP(d.docuseal().BaseURL(), d.secrets["docuseal_api_key"], &http.Client{Transport: d.docuseal().Transport()})
	unrelated := createUnrelatedSubmission(t, ds)
	d.execRequestSQL(`UPDATE document_requests SET docuseal_submission_id = $2 WHERE id = $1`, id, unrelated.ID)
	d.sweep()
	for _, sub := range d.docuseal().Submissions() {
		if sub.Archived {
			t.Fatalf("cleanup archived submission %s despite an unverified stored ID", sub.ID)
		}
	}
	d.assertCleanupException("docuseal_orphan", id)
	if n := d.count(`SELECT count(*) FROM document_requests WHERE id = $1 AND send_cleanup_pending`, id); n != 1 {
		t.Fatal("cleanup dropped the unverified submission")
	}
}

func newDeferredCleanupEnv(t *testing.T, other *fake.DocuSealServer) *docEnv {
	t.Helper()
	var lost atomic.Bool
	return newDocEnv(t, docOpts{edition: "pro", otherDocuSeal: other, afterDocuSeal: func(req *http.Request, _ *http.Response) error {
		if req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/api/submissions/") &&
			lost.CompareAndSwap(false, true) {
			return io.ErrUnexpectedEOF
		}
		return nil
	}})
}

func (d *docEnv) leaveFailedSubmission() (string, []byte) {
	d.t.Helper()
	d.execRequestSQL(`CREATE FUNCTION refuse_sent_state() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'synthetic final update failure'; END $$`)
	d.execRequestSQL(`CREATE TRIGGER refuse_sent_state BEFORE UPDATE OF state ON document_requests
		FOR EACH ROW WHEN (NEW.state = 'sent') EXECUTE FUNCTION refuse_sent_state()`)
	raw := requestJSON(d.t, d.requestBody())
	key := "synthetic-deferred-cleanup-" + randHex()
	first := d.postRequest(d.ctxFor(coretest.Staff), key, raw)
	if first.status != http.StatusBadGateway || d.docuseal().Last().Archived {
		d.t.Fatalf("expected a failed send with active submission: %d %s", first.status, first.body)
	}
	return key, raw
}

func createUnrelatedSubmission(t *testing.T, ds adapters.DocuSeal) adapters.Submission {
	t.Helper()
	sub, err := ds.CreateFromPDF(t.Context(), adapters.PDFRequest{Name: "Other letter", File: []byte(taggedPDF),
		Submitters: []adapters.SubmitterRequest{{Role: "Client", Email: "sample@example.com"}}})
	if err != nil {
		t.Fatal(err)
	}
	return sub
}

func (d *docEnv) assertCleanupException(kind, id string) {
	d.t.Helper()
	res := d.api(http.MethodGet, "/api/exceptions?kind="+kind, coretest.Admin, nil)
	rows := list(res.json(d.t))
	if res.status != http.StatusOK || len(rows) != 1 || rows[0]["signing_id"] != id {
		d.t.Fatalf("cleanup exception %s: %d %s", kind, res.status, res.body)
	}
}

func TestCoreDocSigRequestIdempotencyLegacyArtifactsUnverified(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	ds := adapters.NewDocuSealHTTP(d.docuseal().BaseURL(), d.secrets["docuseal_api_key"], &http.Client{Transport: d.docuseal().Transport()})
	sub := createUnrelatedSubmission(t, ds)
	file := d.upload(d.c.Staff, d.matter, portalCopyFilename, "application/pdf", []byte(sigPDF))
	d.c.Admin.Must(http.StatusOK, http.MethodPatch, "/api/v1/files/"+file, map[string]bool{"shared_with_client": true})

	const id = "synthetic-legacy-send"
	d.execRequestSQL(`INSERT INTO document_requests (id, matter_id, state, title, source, order_mode, sent_by, created_at, updated_at)
		VALUES ($1, $2, 'sending', 'Letter', 'pdf', 'all_at_once', $3, now() - interval '1 hour', now() - interval '1 hour')`,
		id, d.matter, d.c.Staff.ID)
	d.execRequestSQL(`INSERT INTO signers (id, request_id, position, role_label, role_kind, contact_id, deliver_by, sign_order, status)
		VALUES ('synthetic-legacy-signer', $1, 1, 'Client', 'client', $2, ARRAY['portal'], 1, 'waiting')`, id, d.avery)

	d.sweep()
	d.sweep()
	if n := d.count(`SELECT count(*) FROM document_requests WHERE id = $1 AND state = 'error' AND send_cleanup_pending`, id); n != 1 {
		t.Fatal("legacy artifacts were marked clean without recorded IDs")
	}
	d.assertCleanupException("docuseal_orphan", id)
	d.assertCleanupException("portal_copy_shared", id)
	if d.docuseal().Last().ID != sub.ID || d.docuseal().Last().Archived || d.portalCopy(true) != file {
		t.Fatal("cleanup changed a legacy artifact it could not link to the request")
	}
}

func TestCoreDocSigRequestIdempotencyDOCXValidationBeforeConversion(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	body := d.requestBodyDOCX()
	before := len(d.files(d.matter))
	body["fields"] = []map[string]any{placed("missing", "signature", 1, 0.1, 0.8)}
	bad := d.postRequest(d.ctxFor(coretest.Staff), "synthetic-invalid-docx-"+randHex(), requestJSON(t, body))
	if bad.status != http.StatusUnprocessableEntity || bad.str(t, "code") != "validation_failed" {
		t.Fatalf("bad layout: %d %s", bad.status, bad.body)
	}
	if calls := d.c.Converter.Calls(); len(calls) != 0 {
		t.Fatalf("invalid request converted %d files", len(calls))
	}
	if len(d.files(d.matter)) != before {
		t.Fatal("invalid DOCX request created a file")
	}
}

func TestCoreDocSigRequestIdempotencyDOCXConversionRecovery(t *testing.T) {
	for _, loseResponse := range []bool{false, true} {
		name := "rollback"
		if loseResponse {
			name = "lost response"
		}
		t.Run(name, func(t *testing.T) {
			var lost atomic.Bool
			d := newDocEnv(t, docOpts{edition: "pro", afterCore: func(req *http.Request, res *http.Response) error {
				if loseResponse && req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/conversions") &&
					res.StatusCode == http.StatusCreated && lost.CompareAndSwap(false, true) {
					return io.ErrUnexpectedEOF
				}
				return nil
			}})
			body := d.requestBodyDOCX()
			source := body["file_id"].(string)
			d.c.Admin.Must(http.StatusOK, http.MethodPatch, "/api/v1/files/"+source, map[string]bool{"shared_with_client": true})
			raw := requestJSON(t, body)
			token, key := d.ctxFor(coretest.Staff), "synthetic-conversion-recovery-"+randHex()
			before := len(d.files(d.matter))
			if !loseResponse {
				d.execRequestSQL(`CREATE FUNCTION refuse_request_insert() RETURNS trigger LANGUAGE plpgsql AS $$
					BEGIN RAISE EXCEPTION 'synthetic request rollback'; END $$`)
				d.execRequestSQL(`CREATE TRIGGER refuse_request_insert BEFORE INSERT ON document_requests
					FOR EACH ROW EXECUTE FUNCTION refuse_request_insert()`)
			}
			first := d.postRequest(token, key, raw)
			if first.status < http.StatusInternalServerError || d.count(`SELECT count(*) FROM api_request_keys`) != 0 {
				t.Fatalf("failed first send: %d %s", first.status, first.body)
			}
			if !loseResponse {
				d.execRequestSQL(`DROP TRIGGER refuse_request_insert ON document_requests`)
			}
			for _, f := range d.files(d.matter) {
				if f["id"] != source && f["shared_with_client"] == true {
					t.Fatalf("the failed conversion created a shared copy: %v", f)
				}
			}
			retry := d.postRequest(token, key, raw)
			if retry.status != http.StatusCreated || retry.str(t, "state") != "sent" {
				t.Fatalf("conversion retry: %d %s", retry.status, retry.body)
			}
			if calls := d.c.Converter.Calls(); len(calls) != 1 {
				t.Fatalf("converter called %d times, want 1", len(calls))
			}
			if added := len(d.files(d.matter)) - before; added != 1 {
				t.Fatalf("send added %d files, want one converted PDF", added)
			}
		})
	}
}

func TestCoreDocSigRequestIdempotencyDOCXStaleCache(t *testing.T) {
	for _, move := range []bool{false, true} {
		name := "trashed"
		if move {
			name = "moved"
		}
		t.Run(name, func(t *testing.T) {
			d := newDocEnv(t, docOpts{edition: "pro"})
			raw := requestJSON(t, d.requestBodyDOCX())
			token := d.ctxFor(coretest.Staff)
			first := d.postRequest(token, "", raw)
			if first.status != http.StatusCreated {
				t.Fatalf("first send: %d %s", first.status, first.body)
			}
			old := d.text(`SELECT pdf_file_id FROM request_conversion_uploads`)
			if move {
				matter := d.clientMatter("Destination matter")
				d.c.Admin.Must(http.StatusOK, http.MethodPatch, "/api/v1/files/"+old, map[string]string{"matter_id": matter})
			} else {
				d.c.Admin.Must(http.StatusOK, http.MethodPost, "/api/v1/files/"+old+"/trash", nil)
			}
			next := d.postRequest(token, "", raw)
			if next.status != http.StatusCreated || next.str(t, "state") != "sent" {
				t.Fatalf("send after cached file was %s: %d %s", name, next.status, next.body)
			}
			if calls := d.c.Converter.Calls(); len(calls) != 2 {
				t.Fatalf("want a fresh conversion, got %d converter calls", len(calls))
			}
			if current := d.text(`SELECT pdf_file_id FROM request_conversion_uploads`); current == "" || current == old {
				t.Fatalf("cache did not record the replacement PDF: %q", current)
			}
		})
	}
}

func TestCoreDocSigRequestIdempotencyDOCXIgnoresLookalikes(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	raw := requestJSON(t, d.requestBodyDOCX())
	token, key := d.ctxFor(coretest.Staff), "synthetic-docx-lookalikes-"+randHex()
	d.tr.failNextLike(http.MethodPost, "/api/v1/files/", "/conversions", 1)
	first := d.postRequest(token, key, raw)
	if first.status != http.StatusBadGateway {
		t.Fatalf("interrupted conversion: %d %s", first.status, first.body)
	}
	identity := d.text(`SELECT identity FROM request_conversion_uploads`)
	recorded := d.text(`SELECT input_file_id FROM request_conversion_uploads`)
	name := "Signing copy " + identity
	lookalike := d.upload(d.c.Staff, d.matter, name+".pdf", "application/pdf", []byte(sigPDF))
	otherInput := d.upload(d.c.Staff, d.matter, name+".docx",
		"application/vnd.openxmlformats-officedocument.wordprocessingml.document", []byte("another DOCX"))
	// Even a manually added conversion link can't turn an uploaded file
	// into the editor's original conversion version.
	d.c.Admin.Must(http.StatusCreated, http.MethodPost, "/api/v1/files/"+lookalike+"/links",
		map[string]string{"to_file_id": recorded, "relationship": "conversion_of"})
	d.execRequestSQL(`UPDATE request_conversion_uploads SET started_at = now() - interval '1 hour'`)
	retry := d.postRequest(token, key, raw)
	if retry.status != http.StatusCreated || !bytes.Equal(d.docuseal().Last().File, []byte(docxPDF)) {
		t.Fatalf("retry did not use the editor's PDF: %d %s", retry.status, retry.body)
	}
	if info := d.c.Admin.Must(http.StatusOK, http.MethodGet, "/api/v1/files/"+otherInput, nil).JSON; info["trashed_at"] != nil {
		t.Fatal("recovery trashed a lookalike DOCX")
	}
	if info := d.c.Admin.Must(http.StatusOK, http.MethodGet, "/api/v1/files/"+recorded, nil).JSON; info["trashed_at"] == nil {
		t.Fatal("recovery left the recorded temporary DOCX active")
	}
}

func TestCoreDocSigRequestIdempotencyDOCXPublishRetry(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro", maxModuleConns: 1})
	raw := requestJSON(t, d.requestBodyDOCX())
	before := len(d.files(d.matter))
	token, key := d.ctxFor(coretest.Staff), "synthetic-publish-retry-"+randHex()
	d.tr.failNext(http.MethodPost, "/api/v1/files", 1)

	first := d.postRequest(token, key, raw)
	if first.status != http.StatusBadGateway || first.str(t, "code") != "conversion_failed" {
		t.Fatalf("failed input publication: %d %s", first.status, first.body)
	}
	uploadID := d.text(`SELECT upload_id FROM request_conversion_uploads`)
	retry := d.postRequest(token, key, raw)
	if retry.status != http.StatusCreated || retry.str(t, "state") != "sent" {
		t.Fatalf("publication retry: %d %s", retry.status, retry.body)
	}
	if n := d.count(`SELECT count(*) FROM request_conversion_uploads WHERE upload_id = $1`, uploadID); n != 1 {
		t.Fatal("retry replaced the staged upload")
	}
	if added := len(d.files(d.matter)) - before; added != 1 {
		t.Fatalf("send added %d files, want one converted PDF", added)
	}
}

func TestCoreDocSigRequestIdempotencyDOCXConversionInFlight(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	raw := requestJSON(t, d.requestBodyDOCX())
	token, key := d.ctxFor(coretest.Staff), "synthetic-conversion-in-flight-"+randHex()
	d.tr.failNextLike(http.MethodPost, "/api/v1/files/", "/conversions", 1)

	first := d.postRequest(token, key, raw)
	if first.status != http.StatusBadGateway || first.str(t, "code") != "conversion_failed" {
		t.Fatalf("failed conversion call: %d %s", first.status, first.body)
	}
	retry := d.postRequest(token, key, raw)
	if retry.status != http.StatusConflict || retry.str(t, "code") != "conversion_in_progress" {
		t.Fatalf("retry during possible conversion: %d %s", retry.status, retry.body)
	}
	if calls := d.c.Converter.Calls(); len(calls) != 0 {
		t.Fatalf("the converter received %d calls during recovery", len(calls))
	}
	d.execRequestSQL(`UPDATE request_conversion_uploads SET started_at = now() - interval '1 hour'`)
	retry = d.postRequest(token, key, raw)
	if retry.status != http.StatusCreated || retry.str(t, "state") != "sent" {
		t.Fatalf("retry after conversion grace period: %d %s", retry.status, retry.body)
	}
	if calls := d.c.Converter.Calls(); len(calls) != 1 {
		t.Fatalf("converter called %d times, want 1", len(calls))
	}
}

func (d *docEnv) execRequestSQL(q string, args ...any) {
	d.t.Helper()
	if _, err := d.mdb.ExecContext(d.t.Context(), q, args...); err != nil {
		d.t.Fatal(err)
	}
}

func (d *docEnv) portalCopy(shared bool) string {
	d.t.Helper()
	for _, file := range d.files(d.matter) {
		if file["name"] == portalCopyFilename {
			if file["shared_with_client"] != shared {
				d.t.Fatalf("portal copy has shared_with_client=%v, want %t", file["shared_with_client"], shared)
			}
			return jsonStr(d.t, file, "id")
		}
	}
	d.t.Fatal("no filed portal copy")
	return ""
}

func requestKeyDigest(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

func (d *docEnv) keyedRequestID(key string) string {
	d.t.Helper()
	return d.text(`SELECT request_id FROM api_request_keys WHERE user_id = $1 AND key_sha256 = $2`,
		d.c.Staff.ID, requestKeyDigest(key))
}

func (d *docEnv) portalRequestBody() map[string]any {
	d.t.Helper()
	body := d.requestBody()
	body["signers"] = []map[string]any{{"contact_id": d.avery, "deliver_by": []string{"portal"}}}
	return body
}

func (d *docEnv) assertArchivedSend() {
	d.t.Helper()
	subs := d.docuseal().Submissions()
	if len(subs) != 1 || !subs[0].Archived {
		d.t.Fatalf("want one archived DocuSeal submission, got %+v", subs)
	}
	if got := len(d.docuseal().CallsTo(http.MethodPost, pdfCreatePath)); got != 1 {
		d.t.Fatalf("got %d DocuSeal create calls, want 1", got)
	}
}

func (d *docEnv) assertErrorReplay(replay resp, id, reason string) {
	t := d.t
	t.Helper()
	if replay.status != http.StatusCreated || replay.str(t, "id") != id || replay.str(t, "state") != "error" ||
		replay.str(t, "status") != "error" || replay.str(t, "label") != "Error" ||
		!strings.Contains(replay.str(t, "last_error"), reason) {
		t.Fatalf("replay: %d %s, want 201 for error request %s with %q", replay.status, replay.body, id, reason)
	}
	if state := d.text(`SELECT state FROM document_requests WHERE id = $1`, id); state != "error" {
		t.Fatalf("stored state: %s, want error", state)
	}
}

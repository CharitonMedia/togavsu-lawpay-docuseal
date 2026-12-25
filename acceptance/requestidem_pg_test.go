package acceptance

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	lawpaydocuseal "github.com/CharitonMedia/togavsu-lawpay-docuseal"
	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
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
	return postRequestAt(ctx, d.modURL(), token, key, body)
}

func postRequestAt(ctx context.Context, baseURL, token, key string, body []byte) (resp, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/api/requests", bytes.NewReader(body))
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
	if n := d.count(`SELECT count(*) FROM api_request_claims`); n != 0 {
		t.Fatalf("finished send left %d preparation claims", n)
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

	d.tr.rejectNext(http.MethodPost, "/api/v1/files")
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

func TestCoreDocSigRequestIdempotencyTerminalFailure(t *testing.T) {
	for _, branch := range []string{"archived", "refused", "orphan"} {
		for _, mode := range []string{"transient", "persistent"} {
			t.Run(branch+"/"+mode, func(t *testing.T) {
				ctx := requestTestContext(t)
				var terminal, fallback atomic.Int32
				d := newDocEnv(t, docOpts{edition: "pro", failArchive: branch == "orphan", wrapDB: func(db *sql.DB) *sql.DB {
					return withRequestDBFault(t, ctx, db, requestDBFault{beforeStatement: func(query string) error {
						if strings.HasPrefix(query, "UPDATE document_requests SET state = 'error'") {
							if attempt := terminal.Add(1); mode == "persistent" || attempt == 1 {
								return errors.New("synthetic terminal update failure")
							}
						}
						if strings.HasPrefix(query, "INSERT INTO document_request_failures") && fallback.Add(1) == 1 {
							return errors.New("synthetic fallback write failure")
						}
						return nil
					}})
				}})
				body := d.requestBody()
				wantCode, reason := "send_failed", "The copy for the client portal couldn't be filed on the matter."
				if branch == "refused" {
					d.setting("docuseal_api_key", "dsk_"+randHex())
					wantCode, reason = "docuseal_failed", "DocuSeal refused the request: "
				} else {
					body["signers"] = []map[string]any{{"contact_id": d.avery, "deliver_by": []string{"portal"}}}
					d.tr.rejectNext(http.MethodPost, "/api/v1/files")
				}
				raw := requestJSON(t, body)
				token, key := d.ctxFor(coretest.Staff), "synthetic-terminal-update-"+randHex()

				first := d.postRequest(token, key, raw)
				if first.status != http.StatusBadGateway || first.str(t, "code") != wantCode {
					t.Fatalf("failed send: %d %s", first.status, first.body)
				}
				subs := d.docuseal().Submissions()
				if branch == "refused" {
					if len(subs) != 0 {
						t.Fatalf("refusal made a submission: %+v", subs)
					}
				} else {
					if len(subs) != 1 || subs[0].Archived != (branch == "archived") {
						t.Fatalf("unexpected submission after %s: %+v", branch, subs)
					}
					if branch == "orphan" {
						reason = "Orphan DocuSeal submission " + subs[0].ID + " could not be archived after: " + reason
					}
				}
				id := d.text(`SELECT request_id FROM api_request_keys`)
				state := d.text(`SELECT CASE WHEN dispatch_pending THEN 'pending' ELSE state END FROM document_requests WHERE id = $1`, id)
				savedReason := d.text(`SELECT COALESCE((SELECT reason FROM document_request_failures WHERE request_id = $1), '')`, id)
				if mode == "transient" {
					if terminal.Load() != 2 || fallback.Load() != 0 || state != "error" || savedReason != "" {
						t.Fatalf("terminal attempts %d, fallback attempts %d, state %q, fallback reason %q", terminal.Load(), fallback.Load(), state, savedReason)
					}
					savedReason = d.text(`SELECT last_error FROM document_requests WHERE id = $1`, id)
				} else if terminal.Load() < 3 || fallback.Load() != 2 || state != "pending" {
					t.Fatalf("terminal attempts %d, fallback attempts %d, state %q, fallback reason %q", terminal.Load(), fallback.Load(), state, savedReason)
				}
				if !strings.HasPrefix(savedReason, reason) {
					t.Fatalf("saved reason %q, want %q", savedReason, reason)
				}
				d.checkFailedRequestReads(token, key, raw, id, savedReason)
				if got := len(d.docuseal().CallsTo(http.MethodPost, "/api/submissions/pdf")); got != 1 {
					t.Fatalf("failed send and replay made %d create calls, want 1", got)
				}
			})
		}
	}
}

func (d *docEnv) checkFailedRequestReads(token, key string, raw []byte, id, reason string) {
	t := d.t
	t.Helper()
	check := func(source string, request map[string]any) {
		if request["id"] != id || request["state"] != "error" || request["status"] != "error" || request["last_error"] != reason {
			t.Fatalf("%s: %+v, want request %s with error %q", source, request, id, reason)
		}
	}
	replay := d.postRequest(token, key, raw)
	if replay.status != http.StatusCreated {
		t.Fatalf("replay: %d %s", replay.status, replay.body)
	}
	check("replay", replay.json(t))
	check("GET by id", d.request(id))
	for _, status := range []string{"", "&status=error", "&status=sending"} {
		list := d.api(http.MethodGet, "/api/requests?matter_id="+d.matter+status, coretest.Staff, nil)
		if list.status != http.StatusOK {
			t.Fatalf("staff list %q: %d %s", status, list.status, list.body)
		}
		rows := list.json(t)["data"].([]any)
		if status == "&status=sending" {
			if len(rows) != 0 {
				t.Fatalf("sending filter: %+v, want no rows", rows)
			}
			continue
		}
		if len(rows) != 1 {
			t.Fatalf("staff list %q: %+v, want one row", status, rows)
		}
		check("staff list "+status, rows[0].(map[string]any))
	}
}

func TestCoreDocSigRequestIdempotencyCannotVoidSavedFailure(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	raw := requestJSON(t, d.requestBody())
	first := d.postRequest(d.ctxFor(coretest.Staff), "synthetic-void-failure-"+randHex(), raw)
	if first.status != http.StatusCreated || first.str(t, "state") != "sent" {
		t.Fatalf("send: %d %s", first.status, first.body)
	}
	id := first.str(t, "id")
	if _, err := d.mdb.ExecContext(t.Context(), `INSERT INTO document_request_failures (request_id, reason, clear_submission)
		VALUES ($1, 'Saved send failure', false)`, id); err != nil {
		t.Fatal(err)
	}
	if got := d.request(id)["state"]; got != "error" {
		t.Fatalf("request state = %q, want error", got)
	}
	voided := d.api(http.MethodPost, "/api/requests/"+id+"/void", coretest.Staff, map[string]any{"reason": "Duplicate"})
	if voided.status != http.StatusConflict || voided.str(t, "code") != "not_voidable" {
		t.Fatalf("void with a saved failure: %d %s, want 409 not_voidable", voided.status, voided.body)
	}
	if state := d.text(`SELECT state FROM document_requests WHERE id = $1`, id); state != "sent" {
		t.Fatalf("stored state = %q, want sent", state)
	}
	if subs := d.docuseal().Submissions(); len(subs) != 1 || subs[0].Archived {
		t.Fatalf("unexpected DocuSeal submissions after void: %+v", subs)
	}
}

func TestCoreDocSigRequestIdempotencySentUpdate(t *testing.T) {
	for _, mode := range []string{"transient", "persistent"} {
		t.Run(mode, func(t *testing.T) {
			ctx := requestTestContext(t)
			var sentWrites atomic.Int32
			var writesDown atomic.Bool
			writesDown.Store(mode == "persistent")
			defer writesDown.Store(false)
			d := newDocEnv(t, docOpts{edition: "pro", wrapDB: func(db *sql.DB) *sql.DB {
				return withRequestDBFault(t, ctx, db, requestDBFault{beforeStatement: func(query string) error {
					if strings.HasPrefix(query, "UPDATE document_requests SET state = 'sent'") {
						if attempt := sentWrites.Add(1); writesDown.Load() || attempt == 1 {
							return errors.New("synthetic sent update failure")
						}
					}
					if strings.HasPrefix(query, "UPDATE document_requests SET state = 'error'") {
						return errors.New("synthetic error update failure")
					}
					return nil
				}})
			}})
			raw := requestJSON(t, d.requestBody())
			token, key := d.ctxFor(coretest.Staff), "synthetic-sent-update-"+randHex()
			first := d.postRequest(token, key, raw)
			if mode == "transient" {
				if first.status != http.StatusCreated || first.str(t, "state") != "sent" || sentWrites.Load() != 2 {
					t.Fatalf("send after transient write error: %d %s, %d writes", first.status, first.body, sentWrites.Load())
				}
				return
			}
			if first.status != http.StatusServiceUnavailable || first.str(t, "code") != "request_claim_uncertain" || sentWrites.Load() < 3 {
				t.Fatalf("send with sent writes down: %d %s, %d writes", first.status, first.body, sentWrites.Load())
			}
			if subs := d.docuseal().Submissions(); len(subs) != 1 || subs[0].Archived {
				t.Fatalf("expected one active submission, got %+v", subs)
			}
			id := d.text(`SELECT request_id FROM api_request_keys`)
			writesDown.Store(false)
			waitRequestCondition(t, "the saved send outcome to settle", func() bool {
				return d.text(`SELECT state FROM document_requests WHERE id = $1`, id) == "sent"
			})
			replay := d.postRequest(token, key, raw)
			if replay.status != http.StatusCreated || replay.str(t, "id") != id || replay.str(t, "state") != "sent" {
				t.Fatalf("replay of the recovered send: %d %s", replay.status, replay.body)
			}
			if n := len(d.docuseal().CallsTo(http.MethodPost, docuSealPDFCreate)); n != 1 {
				t.Fatalf("sent outcome recovery made %d create calls total, want one", n)
			}
		})
	}
}

func TestCoreDocSigRequestIdempotencySentAcknowledgment(t *testing.T) {
	for _, mode := range []string{"sent", "voided"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			written, holdAck, releaseAck := requestGate(ctx)
			defer releaseAck()
			var sentWrites atomic.Int32
			d := newDocEnv(t, docOpts{edition: "pro", wrapDB: func(db *sql.DB) *sql.DB {
				return withRequestDBFault(t, ctx, db, requestDBFault{afterExec: func(query string) error {
					if strings.HasPrefix(query, "UPDATE document_requests SET state = 'sent'") && sentWrites.Add(1) == 1 {
						holdAck()
						return errors.New("synthetic lost sent acknowledgment")
					}
					return nil
				}})
			}})
			raw := requestJSON(t, d.requestBody())
			token, key := d.ctxFor(coretest.Staff), "synthetic-sent-ack-"+randHex()
			finished := make(chan struct{})
			var first resp
			var firstErr error
			go func() {
				defer close(finished)
				first, firstErr = d.postRequestContext(ctx, token, key, raw)
			}()
			select {
			case <-written:
			case <-finished:
				t.Fatalf("send finished before its sent update: %d %s (%v)", first.status, first.body, firstErr)
			}
			id := d.text(`SELECT request_id FROM api_request_keys`)
			if mode == "voided" {
				voided := d.api(http.MethodPost, "/api/requests/"+id+"/void", coretest.Staff, map[string]string{"reason": "Withdrawn"})
				if voided.status != http.StatusOK || voided.str(t, "state") != "voided" {
					t.Fatalf("void during the lost acknowledgment: %d %s", voided.status, voided.body)
				}
			}
			releaseAck()
			<-finished
			if firstErr != nil || first.status != http.StatusCreated || first.str(t, "state") != mode {
				t.Fatalf("send after lost sent acknowledgment: %d %s (%v), want %s", first.status, first.body, firstErr, mode)
			}
			replay := d.postRequest(token, key, raw)
			if replay.status != http.StatusCreated || replay.str(t, "state") != mode || replay.str(t, "id") != id {
				t.Fatalf("replay after lost sent acknowledgment: %d %s", replay.status, replay.body)
			}
			if subs := d.docuseal().Submissions(); len(subs) != 1 || subs[0].Archived != (mode == "voided") || sentWrites.Load() != 1 {
				t.Fatalf("submissions after lost sent acknowledgment: %+v, sent writes %d", subs, sentWrites.Load())
			}
			if mode == "voided" && d.mailsWith(d.avery, "Sign here:") != 0 {
				t.Fatal("the send invited a signer after the request was voided")
			}
		})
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

func TestCoreDocSigRequestIdempotencyKeySavedBeforeClaimInsert(t *testing.T) {
	for _, mode := range []string{"same body", "different body"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			inserting, holdInsert, releaseInsert := requestGate(ctx)
			defer releaseInsert()
			d := newDocEnv(t, docOpts{edition: "pro", wrapDB: func(db *sql.DB) *sql.DB {
				return withRequestDBFault(t, ctx, db, requestDBFault{beforeStatement: func(query string) error {
					if strings.HasPrefix(query, "INSERT INTO api_request_claims") {
						holdInsert()
					}
					return nil
				}})
			}})
			body := d.docxRequestBody()
			raw := requestJSON(t, body)
			winnerBody := raw
			if mode == "different body" {
				body["title"] = "A different letter"
				winnerBody = requestJSON(t, body)
			}
			token, key := d.ctxFor(coretest.Staff), "synthetic-claim-insert-"+randHex()
			type result struct {
				response resp
				err      error
			}
			finished := make(chan result, 1)
			go func() {
				response, err := d.postRequestContext(ctx, token, key, raw)
				finished <- result{response, err}
			}()
			select {
			case <-inserting:
			case out := <-finished:
				t.Fatalf("request finished before claim insert: %d %s (%v)", out.response.status, out.response.body, out.err)
			}
			winner := d.postRequest(token, key, winnerBody)
			if winner.status != http.StatusCreated || winner.str(t, "state") != "sent" {
				t.Fatalf("winning request: %d %s", winner.status, winner.body)
			}
			releaseInsert()
			out := <-finished
			if out.err != nil {
				t.Fatal(out.err)
			}
			if mode == "same body" {
				if out.response.status != http.StatusCreated || out.response.str(t, "id") != winner.str(t, "id") {
					t.Fatalf("delayed request: %d %s, want replay of %s", out.response.status, out.response.body, winner.body)
				}
			} else if out.response.status != http.StatusUnprocessableEntity || out.response.str(t, "code") != "idempotency_key_reused" {
				t.Fatalf("delayed request with a different body: %d %s, want 422 idempotency_key_reused", out.response.status, out.response.body)
			}
			if conversions := len(d.c.Converter.Calls()); conversions != 1 {
				t.Fatalf("made %d conversions, want only the winning conversion", conversions)
			}
			if claims := d.count(`SELECT count(*) FROM api_request_claims`); claims != 0 {
				t.Fatalf("left %d temporary claims, want 0", claims)
			}
		})
	}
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

	// Allow plain reads only. This blocks both claim writes and SELECT FOR UPDATE.
	tx, err := d.mdb.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `LOCK TABLE api_request_claims, api_request_keys IN EXCLUSIVE MODE`); err != nil {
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
			select {
			case <-start:
			case <-ctx.Done():
				return
			}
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

func TestCoreDocSigRequestIdempotencyLegacyKey(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	ctx := requestTestContext(t)
	raw := requestJSON(t, d.requestBody())
	token := d.ctxFor(coretest.Staff)
	first := d.postRequest(token, "", raw)
	if first.status != http.StatusCreated {
		t.Fatalf("send for legacy key: %d %s", first.status, first.body)
	}
	id := first.str(t, "id")
	key := "synthetic-legacy-" + randHex()
	digest := sha256.Sum256([]byte(key))
	fingerprint := sha256.Sum256(append([]byte(d.matter+"\x00"), raw...))
	if _, err := d.mdb.ExecContext(ctx, `INSERT INTO api_request_keys
		(user_id, key_sha256, fingerprint, request_id, created_at) VALUES ($1, $2, $3, $4, now())`,
		d.c.Staff.ID, hex.EncodeToString(digest[:]), hex.EncodeToString(fingerprint[:]), id); err != nil {
		t.Fatal(err)
	}
	replay := d.postRequest(token, key, raw)
	if replay.status != http.StatusCreated || replay.str(t, "id") != id || replay.str(t, "state") != "sent" {
		t.Fatalf("legacy replay: %d %s, want 201 and sent for %s", replay.status, replay.body, id)
	}
	if n := d.count(`SELECT count(*) FROM api_request_claims`); n != 0 {
		t.Fatalf("legacy replay wrote %d claims, want 0", n)
	}
}

func TestCoreDocSigRequestIdempotencyConcurrentDOCX(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro", maxOpenConns: 1})
	body := d.docxRequestBody()
	otherBody := maps.Clone(body)
	otherBody["file_id"] = d.upload(d.c.Staff, d.matter, "Independent.pdf", "application/pdf", []byte(sigPDF))
	other := requestJSON(t, otherBody)
	conversionPath := "/api/v1/files/" + body["file_id"].(string) + "/conversions"
	ctx := requestTestContext(t)
	converting, holdConversion, releaseConversion := requestGate(ctx)
	defer releaseConversion()
	d.setHold(func(r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == conversionPath {
			holdConversion()
		}
	})
	defer d.setHold(nil)
	key := "synthetic-concurrent-docx-" + randHex()
	token := d.ctxFor(coretest.Staff)
	raw := requestJSON(t, body)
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
	case <-converting:
	case returned := <-first:
		t.Fatalf("first call returned before conversion: %d %s (%v)", returned.response.status, returned.response.body, returned.err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	d.mu.Lock()
	stats := d.moduleDB.Stats()
	d.mu.Unlock()
	if stats.MaxOpenConnections != 1 {
		t.Fatalf("module database connection limit = %d, want 1", stats.MaxOpenConnections)
	}
	busy := d.postRequest(token, key, raw)
	if busy.status != http.StatusConflict || busy.header.Get("Retry-After") != "1" || busy.str(t, "code") != "request_in_progress" {
		t.Fatalf("same-key call: %d %s, Retry-After %q", busy.status, busy.body, busy.header.Get("Retry-After"))
	}
	if n := len(d.c.Converter.Calls()); n != 0 {
		t.Fatalf("same-key competitor made %d conversions while the first call was held, want 0", n)
	}
	ids := map[string]bool{}
	for _, independentKey := range []string{"synthetic-independent-" + randHex(), ""} {
		r := d.postRequest(token, independentKey, other)
		if r.status != http.StatusCreated || r.str(t, "state") != "sent" {
			t.Fatalf("independent call with key %q: %d %s", independentKey, r.status, r.body)
		}
		ids[r.str(t, "id")] = true
	}
	releaseConversion()
	select {
	case sent := <-first:
		if sent.err != nil || sent.response.status != http.StatusCreated || sent.response.str(t, "state") != "sent" {
			t.Fatalf("original call: %d %s (%v)", sent.response.status, sent.response.body, sent.err)
		}
		ids[sent.response.str(t, "id")] = true
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if len(ids) != 3 || d.count(`SELECT count(*) FROM document_requests`) != 3 {
		t.Fatalf("expected three distinct requests, got %v", ids)
	}
	if calls := d.c.Converter.Calls(); len(calls) != 1 || calls[0].To != "pdf" {
		t.Fatalf("converter calls %+v, want one PDF conversion", calls)
	}
	pdfs := 0
	for _, file := range d.files(d.matter) {
		if strings.HasSuffix(jsonStr(t, file, "name"), ".pdf") {
			pdfs++
		}
	}
	if pdfs != 2 {
		t.Fatalf("found %d PDFs on the matter, want the independent calls' PDF and one converted PDF", pdfs)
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

func TestCoreDocSigRequestIdempotencyOwnerReconnect(t *testing.T) {
	for _, mode := range []string{"dead session", "failed probe"} {
		t.Run(mode, func(t *testing.T) {
			ctx := requestTestContext(t)
			var armed, faulted atomic.Bool
			d := newDocEnv(t, docOpts{edition: "pro", lockConnector: func(db *sql.DB) driver.Connector {
				return requestFaults(t, ctx, db, requestDBFault{beforeStatement: func(query string) error {
					check := mode == "dead session" && strings.HasPrefix(query, "SELECT pg_try_advisory_lock") ||
						mode == "failed probe" && strings.HasPrefix(query, "SELECT CASE WHEN pg_try_advisory_lock")
					if check && armed.Load() && faulted.CompareAndSwap(false, true) {
						return errors.New("synthetic advisory lock failure")
					}
					return nil
				}})
			}})
			body := d.docxRequestBody()
			raw := requestJSON(t, body)
			token, key := d.ctxFor(coretest.Staff), "synthetic-owner-recovery-"+randHex()

			const ownerLock = ` FROM pg_locks WHERE locktype = 'advisory' AND granted
				AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`
			var pid int
			var lockID int64
			if err := d.mdb.QueryRowContext(ctx, `SELECT pid, (classid::bigint << 32) | objid::bigint`+ownerLock).
				Scan(&pid, &lockID); err != nil {
				t.Fatal(err)
			}
			if mode == "dead session" {
				var killed bool
				if err := d.mdb.QueryRowContext(ctx, `SELECT pg_terminate_backend($1)`, pid).Scan(&killed); err != nil || !killed {
					t.Fatalf("terminating owner session %d: %t, %v", pid, killed, err)
				}
				if _, err := d.mdb.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, lockID); err != nil {
					t.Fatalf("waiting for the terminated session to release its lock: %v", err)
				}
			} else {
				d.insertPreparingClaim(ctx, key, raw, "previous-process-"+randHex(), "")
			}
			armed.Store(true)
			first := d.postRequest(token, key, raw)
			if !faulted.Load() || first.status != http.StatusServiceUnavailable || first.header.Get("Retry-After") != "1" {
				t.Fatalf("owner lock unavailable: %d %s, Retry-After %q, injected fault %t", first.status, first.body, first.header.Get("Retry-After"), faulted.Load())
			}
			if len(d.c.Converter.Calls()) != 0 || len(d.docuseal().Submissions()) != 0 {
				t.Fatal("the request ran before the owner lock was available")
			}
			retry := d.postRequest(token, key, raw)
			if retry.status != http.StatusCreated || retry.str(t, "state") != "sent" {
				t.Fatalf("retry on a healthy session: %d %s", retry.status, retry.body)
			}
			if newPID := d.count(`SELECT pid` + ownerLock); newPID == pid {
				t.Fatalf("retry kept the original owner session %d", pid)
			}
		})
	}
}

func TestCoreDocSigRequestIdempotencyLegacyWriterWins(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	ctx := requestTestContext(t)
	raw := requestJSON(t, d.docxRequestBody())
	token, key := d.ctxFor(coretest.Staff), "synthetic-legacy-winner-"+randHex()
	legacy := d.postRequest(token, "", raw)
	if legacy.status != http.StatusCreated {
		t.Fatalf("legacy send: %d %s", legacy.status, legacy.body)
	}
	id := legacy.str(t, "id")

	downloading, holdDownload, releaseDownload := requestGate(ctx)
	defer releaseDownload()
	d.setHold(func(r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/download") {
			holdDownload()
		}
	})
	defer d.setHold(nil)
	type result struct {
		response resp
		err      error
	}
	finished := make(chan result, 1)
	go func() {
		response, err := d.postRequestContext(ctx, token, key, raw)
		finished <- result{response, err}
	}()
	select {
	case <-downloading:
	case out := <-finished:
		t.Fatalf("request finished before the legacy key was saved: %d %s (%v)", out.response.status, out.response.body, out.err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	digest := sha256.Sum256([]byte(key))
	fingerprint := sha256.Sum256(append([]byte(d.matter+"\x00"), raw...))
	if _, err := d.mdb.ExecContext(ctx, `INSERT INTO api_request_keys (user_id, key_sha256, fingerprint, request_id, created_at)
		VALUES ($1, $2, $3, $4, now())`, d.c.Staff.ID, hex.EncodeToString(digest[:]), hex.EncodeToString(fingerprint[:]), id); err != nil {
		t.Fatal(err)
	}
	releaseDownload()
	select {
	case out := <-finished:
		if out.err != nil || out.response.status != http.StatusCreated || out.response.str(t, "id") != id {
			t.Fatalf("competing send: %d %s (%v), want the legacy request %s", out.response.status, out.response.body, out.err, id)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if len(d.docuseal().Submissions()) != 1 || d.count(`SELECT count(*) FROM document_requests`) != 1 ||
		d.count(`SELECT count(*) FROM api_request_claims`) != 0 || len(d.files(d.matter)) != 3 {
		t.Fatal("the competing send did not replay the winner and retain both converted PDFs")
	}
}

func TestCoreDocSigRequestIdempotencyStaleClaim(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	ctx := requestTestContext(t)
	body := d.docxRequestBody()
	delete(body, "matter_id")
	raw := requestJSON(t, body)
	oldPDF := d.upload(d.c.Staff, d.matter, "Old conversion.pdf", "application/pdf", []byte(sigPDF))
	key := "synthetic-stale-claim-" + randHex()
	owner := "other-process-" + randHex()
	d.insertPreparingClaim(ctx, key, raw, owner, oldPDF)
	conn, err := d.mdb.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		_ = conn.Close()
	}()
	lockID := testRequestOwnerLockID(owner)
	var locked bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1)`, lockID).Scan(&locked); err != nil || !locked {
		t.Fatalf("acquiring other process lock: locked %t, error %v", locked, err)
	}
	token := d.c.ContextFor(coretest.Staff, modID, d.matter)
	busy := d.postRequest(token, key, raw)
	if busy.status != http.StatusConflict || busy.header.Get("Retry-After") != "1" || busy.str(t, "code") != "request_in_progress" {
		t.Fatalf("live owner: %d %s, Retry-After %q", busy.status, busy.body, busy.header.Get("Retry-After"))
	}
	if n := len(d.c.Converter.Calls()); n != 0 || len(d.tr.of(http.MethodPost, "/api/v1/files/"+oldPDF+"/trash")) != 0 {
		t.Fatal("the live owner's claim was used for cleanup or conversion")
	}
	var unlocked bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_advisory_unlock($1)`, lockID).Scan(&unlocked); err != nil || !unlocked {
		t.Fatalf("releasing other process lock: unlocked %t, error %v", unlocked, err)
	}
	changed := maps.Clone(body)
	changed["title"] = "A different document"
	otherMatter := d.c.ContextFor(coretest.Staff, modID, d.clientMatter("A different matter"))
	for _, mismatch := range []resp{d.postRequest(token, key, requestJSON(t, changed)), d.postRequest(otherMatter, key, raw)} {
		if mismatch.status != http.StatusUnprocessableEntity || mismatch.str(t, "code") != "idempotency_key_reused" {
			t.Fatalf("stale claim with a different fingerprint: %d %s", mismatch.status, mismatch.body)
		}
	}
	if len(d.c.Converter.Calls()) != 0 || len(d.tr.of(http.MethodPost, "/api/v1/files/"+oldPDF+"/trash")) != 0 ||
		len(d.docuseal().Submissions()) != 0 {
		t.Fatal("a different fingerprint caused cleanup or a send")
	}
	var checkedBeforeConversion atomic.Bool
	d.setHold(func(r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/conversions") {
			checkedBeforeConversion.Store(len(d.tr.of(http.MethodGet, "/api/v1/files/"+oldPDF)) > 0)
		}
	})
	defer d.setHold(nil)
	first := d.postRequest(token, key, raw)
	if first.status != http.StatusCreated || first.str(t, "state") != "sent" {
		t.Fatalf("takeover: %d %s", first.status, first.body)
	}
	var probeReleased bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1)`, lockID).Scan(&probeReleased); err != nil || !probeReleased {
		t.Fatalf("the takeover kept the other process's lock: acquired %t, error %v", probeReleased, err)
	}
	if !checkedBeforeConversion.Load() {
		t.Fatal("takeover did not check the old PDF before starting conversion")
	}
	replay := d.postRequest(token, key, raw)
	if replay.status != http.StatusCreated || replay.str(t, "id") != first.str(t, "id") {
		t.Fatalf("takeover replay: %d %s", replay.status, replay.body)
	}
	if calls := len(d.c.Converter.Calls()); calls != 1 {
		t.Fatalf("takeover and replay made %d conversions, want 1", calls)
	}
	if n := d.count(`SELECT count(*) FROM document_requests`); n != 1 {
		t.Fatalf("takeover and replay made %d requests, want 1", n)
	}
	files := d.files(d.matter)
	active := map[string]bool{}
	for _, file := range files {
		active[jsonStr(t, file, "id")] = true
	}
	if len(files) != 3 || !active[oldPDF] || !active[body["file_id"].(string)] {
		t.Fatalf("active matter files = %+v, want the DOCX and both PDFs", files)
	}
}

func (d *docEnv) insertPreparingClaim(ctx context.Context, key string, raw []byte, owner, pdf string) {
	d.t.Helper()
	digest := sha256.Sum256([]byte(key))
	fingerprint := sha256.Sum256(append([]byte(d.matter+"\x00"), raw...))
	var file map[string]any
	if pdf != "" {
		file = d.c.Staff.Must(http.StatusOK, http.MethodGet, "/api/v1/files/"+pdf, nil).JSON
	}
	if _, err := d.mdb.ExecContext(ctx, `INSERT INTO api_request_claims
		(user_id, key_sha256, fingerprint, claim_owner, claim_id, converted_document_id, converted_document_version_id,
		 converted_document_matter_id, converted_document_contact_id, converted_document_folder_id, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, NULLIF($6, ''), $7, $8, $9, $10, now(), now())`,
		d.c.Staff.ID, hex.EncodeToString(digest[:]), hex.EncodeToString(fingerprint[:]), owner, randHex(), pdf,
		file["current_version_id"], file["matter_id"], file["contact_id"], file["folder_id"]); err != nil {
		d.t.Fatal(err)
	}
}

func testRequestOwnerLockID(owner string) int64 {
	return testRequestLockID("lawpay-docuseal request owner", owner)
}

func testRequestLockID(namespace, id string) int64 {
	digest := sha256.Sum256([]byte(namespace + "\x00" + id))
	return int64(binary.BigEndian.Uint64(digest[:]))
}

func TestCoreDocSigRequestIdempotencyTakeoverCleanupRetry(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	ctx := requestTestContext(t)
	body := d.docxRequestBody()
	raw := requestJSON(t, body)
	oldPDF := d.upload(d.c.Staff, d.matter, "Old conversion.pdf", "application/pdf", []byte(sigPDF))
	key := "synthetic-cleanup-retry-" + randHex()
	d.insertPreparingClaim(ctx, key, raw, "previous-process-"+randHex(), oldPDF)
	pdfPath := "/api/v1/files/" + oldPDF
	d.tr.failNext(http.MethodGet, pdfPath, 1)

	token := d.ctxFor(coretest.Staff)
	first := d.postRequest(token, key, raw)
	if first.status != http.StatusServiceUnavailable || first.str(t, "code") != "unavailable" {
		t.Fatalf("first takeover: %d %s, want the synthetic file lookup error", first.status, first.body)
	}
	if got := d.text(`SELECT converted_document_id FROM api_request_claims WHERE reclaimable`); got != oldPDF {
		t.Fatalf("recorded PDF after failed cleanup = %q, want %q", got, oldPDF)
	}
	if calls := len(d.c.Converter.Calls()); calls != 0 {
		t.Fatalf("failed cleanup made %d conversions, want 0", calls)
	}
	owner := d.text(`SELECT claim_owner FROM api_request_claims`)
	var unlocked bool
	if err := d.mdb.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock($1)`, testRequestOwnerLockID(owner)).
		Scan(&unlocked); err != nil || unlocked {
		t.Fatalf("the first server should still hold its advisory lock: probed %t, error %v", unlocked, err)
	}
	other := d.secondRequestServer(ctx)
	retry, err := postRequestAt(ctx, other.URL, token, key, raw)
	if err != nil {
		t.Fatal(err)
	}
	if retry.status != http.StatusCreated || retry.str(t, "state") != "sent" {
		t.Fatalf("retry after failed cleanup: %d %s", retry.status, retry.body)
	}
	if got := len(d.tr.of(http.MethodGet, pdfPath)); got < 2 {
		t.Fatalf("takeover made %d file checks, want at least two", got)
	}
	file := d.c.Staff.Must(http.StatusOK, http.MethodGet, pdfPath, nil).JSON
	if file["trashed_at"] != nil || len(d.tr.of(http.MethodPost, pdfPath+"/trash")) != 0 {
		t.Fatalf("takeover touched the old PDF: %+v", file)
	}
}

func TestCoreDocSigRequestIdempotencyPurgedPDF(t *testing.T) {
	for _, mode := range []string{"confirmed purge", "ambiguous purge", "inaccessible"} {
		t.Run(mode, func(t *testing.T) {
			var purgedPath atomic.Pointer[string]
			d := newDocEnv(t, docOpts{edition: "pro", afterCoreCall: func(req *http.Request, res *http.Response) error {
				pdfPath := purgedPath.Load()
				if mode == "confirmed purge" && pdfPath != nil && req.Method == http.MethodGet && req.URL.Path == *pdfPath &&
					res.StatusCode == http.StatusNotFound {
					res.StatusCode = http.StatusGone
				}
				return nil
			}})
			raw := requestJSON(t, d.docxRequestBody())
			oldPDF := d.upload(d.c.Staff, d.matter, "Old conversion.pdf", "application/pdf", []byte(sigPDF))
			pdfPath := "/api/v1/files/" + oldPDF
			token, key := d.ctxFor(coretest.Staff), "synthetic-cleanup-purge-"+randHex()
			d.insertPreparingClaim(t.Context(), key, raw, "previous-process-"+randHex(), oldPDF)
			if mode == "inaccessible" {
				// Attorneys, staff and admins read every file on a matter, attorney-only ones
				// included, so no flag the files API sets hides a file from the sender. The
				// core keeps a trust record off the files API for every caller; only the core
				// itself gives a file that class, so the test sets it on the stored row.
				if n := d.c.Count(`WITH hidden AS (UPDATE core.files SET financial_class = 'trust_record' WHERE id = $1 RETURNING 1)
					SELECT count(*) FROM hidden`, oldPDF); n != 1 {
					t.Fatalf("marked %d files as a trust record, want 1", n)
				}
				d.c.Staff.Must(http.StatusNotFound, http.MethodGet, pdfPath, nil)
			} else {
				d.c.Admin.Must(http.StatusOK, http.MethodPost, pdfPath+"/trash", nil)
				d.c.Admin.Must(http.StatusNoContent, http.MethodPost, pdfPath+"/purge", map[string]string{"confirm_name": "Old conversion.pdf"})
				purgedPath.Store(&pdfPath)
			}

			first := d.postRequest(token, key, raw)
			if mode == "confirmed purge" {
				if first.status != http.StatusCreated || first.str(t, "state") != "sent" ||
					d.count(`SELECT count(*) FROM api_request_claims`) != 0 || len(d.c.Converter.Calls()) != 1 {
					t.Fatalf("retry after confirmed purge: %d %s", first.status, first.body)
				}
			} else {
				if first.status != http.StatusServiceUnavailable || first.str(t, "code") != "request_pdf_cleanup_unconfirmed" ||
					d.text(`SELECT converted_document_id FROM api_request_claims WHERE reclaimable`) != oldPDF ||
					len(d.c.Converter.Calls()) != 0 {
					t.Fatalf("retry without purge confirmation: %d %s", first.status, first.body)
				}
			}
			if calls := len(d.tr.of(http.MethodPost, pdfPath+"/trash")); calls != 0 {
				t.Fatalf("made %d trash calls for an unavailable PDF", calls)
			}
		})
	}
}

func TestCoreDocSigRequestIdempotencyPreservesChangedPDF(t *testing.T) {
	for _, mode := range []string{"revised", "moved", "legacy claim", "used by another request"} {
		t.Run(mode, func(t *testing.T) {
			d := newDocEnv(t, docOpts{edition: "pro"})
			body := d.docxRequestBody()
			raw := requestJSON(t, body)
			name := "Old conversion.pdf"
			oldPDF := d.upload(d.c.Staff, d.matter, name, "application/pdf", []byte(sigPDF))
			pdfPath := "/api/v1/files/" + oldPDF
			token, key := d.ctxFor(coretest.Staff), "synthetic-cleanup-changed-"+randHex()
			d.insertPreparingClaim(t.Context(), key, raw, "previous-process-"+randHex(), oldPDF)
			switch mode {
			case "revised":
				upload := d.stageFile(d.c.Staff, d.matter, name, "application/pdf", []byte(sigPDF+"\n"))
				d.c.Staff.Must(http.StatusCreated, http.MethodPost, pdfPath+"/versions", map[string]string{"upload_id": upload})
			case "moved":
				folder := d.c.Staff.Must(http.StatusCreated, http.MethodPost, "/api/v1/folders",
					map[string]string{"name": "Reviewed documents", "matter_id": d.matter}).JSON
				d.c.Staff.Must(http.StatusOK, http.MethodPost, pdfPath+"/move", map[string]any{"folder_id": folder["id"]})
			case "legacy claim":
				if _, err := d.mdb.ExecContext(t.Context(), `UPDATE api_request_claims SET converted_document_version_id = NULL`); err != nil {
					t.Fatal(err)
				}
			case "used by another request":
				body["file_id"] = oldPDF
				sent := d.postRequest(token, "", requestJSON(t, body))
				if sent.status != http.StatusCreated || sent.str(t, "state") != "sent" {
					t.Fatalf("send using the earlier PDF: %d %s", sent.status, sent.body)
				}
			}
			first := d.postRequest(token, key, raw)
			if first.status != http.StatusCreated || first.str(t, "state") != "sent" {
				t.Fatalf("retry after a change to the old PDF: %d %s", first.status, first.body)
			}
			file := d.c.Staff.Must(http.StatusOK, http.MethodGet, pdfPath, nil).JSON
			if file["trashed_at"] != nil || len(d.tr.of(http.MethodPost, pdfPath+"/trash")) != 0 ||
				d.count(`SELECT count(*) FROM api_request_claims`) != 0 || len(d.c.Converter.Calls()) != 1 {
				t.Fatalf("retry did not preserve the earlier PDF and send a new conversion: %+v", file)
			}
		})
	}
}

func TestCoreDocSigRequestIdempotencyLegacyKeyKeepsCleanup(t *testing.T) {
	for _, mode := range []string{"key already saved", "key saved during takeover"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			takingOver, holdTakeover, releaseTakeover := requestGate(ctx)
			defer releaseTakeover()
			var brokenPath atomic.Pointer[string]
			d := newDocEnv(t, docOpts{edition: "pro", afterCoreCall: func(r *http.Request, resp *http.Response) error {
				if path := brokenPath.Load(); path != nil && r.Method == http.MethodGet && r.URL.Path == *path {
					resp.StatusCode = http.StatusServiceUnavailable
				}
				return nil
			}, wrapDB: func(db *sql.DB) *sql.DB {
				return withRequestDBFault(t, ctx, db, requestDBFault{beforeStatement: func(query string) error {
					if mode == "key saved during takeover" && strings.HasPrefix(query, "UPDATE api_request_claims SET claim_owner") {
						holdTakeover()
					}
					return nil
				}})
			}})
			raw := requestJSON(t, d.docxRequestBody())
			token, key := d.ctxFor(coretest.Staff), "synthetic-legacy-cleanup-"+randHex()
			legacy := d.postRequest(token, "", raw)
			if legacy.status != http.StatusCreated || legacy.str(t, "state") != "sent" {
				t.Fatalf("legacy send: %d %s", legacy.status, legacy.body)
			}
			id := legacy.str(t, "id")
			oldPDF := d.upload(d.c.Staff, d.matter, "Old conversion.pdf", "application/pdf", []byte(sigPDF))
			d.insertPreparingClaim(ctx, key, raw, "previous-process-"+randHex(), oldPDF)
			pdfPath := "/api/v1/files/" + oldPDF
			brokenPath.Store(&pdfPath)
			saveKey := func() {
				digest := sha256.Sum256([]byte(key))
				fingerprint := sha256.Sum256(append([]byte(d.matter+"\x00"), raw...))
				if _, err := d.mdb.ExecContext(ctx, `INSERT INTO api_request_keys (user_id, key_sha256, fingerprint, request_id, created_at)
					VALUES ($1, $2, $3, $4, now())`, d.c.Staff.ID, hex.EncodeToString(digest[:]), hex.EncodeToString(fingerprint[:]), id); err != nil {
					t.Fatal(err)
				}
			}
			var first resp
			if mode == "key already saved" {
				saveKey()
				first = d.postRequest(token, key, raw)
			} else {
				finished := make(chan struct{})
				var firstErr error
				go func() {
					defer close(finished)
					first, firstErr = d.postRequestContext(ctx, token, key, raw)
				}()
				select {
				case <-takingOver:
				case <-finished:
					t.Fatalf("send finished before taking over the claim: %d %s (%v)", first.status, first.body, firstErr)
				}
				saveKey()
				releaseTakeover()
				<-finished
				if firstErr != nil {
					t.Fatal(firstErr)
				}
			}
			if first.status != http.StatusCreated || first.str(t, "id") != id {
				t.Fatalf("cleanup blocked replay of the legacy key: %d %s", first.status, first.body)
			}
			waitRequestCondition(t, "the legacy cleanup to be recorded separately", func() bool {
				return d.count(`SELECT count(*) FROM request_pdf_cleanups WHERE document_id = $1`, oldPDF) == 1
			})
			retry := d.postRequest(token, key, raw)
			if retry.status != http.StatusCreated || retry.str(t, "id") != id {
				t.Fatalf("retry did not replay the legacy request: %d %s", retry.status, retry.body)
			}
			brokenPath.Store(nil)
			waitRequestCondition(t, "the abandoned conversion to settle", func() bool {
				return d.count(`SELECT count(*) FROM request_pdf_cleanups WHERE document_id = $1`, oldPDF) == 0
			})
			if d.count(`SELECT count(*) FROM api_request_claims`) != 0 || len(d.tr.of(http.MethodPost, pdfPath+"/trash")) != 0 ||
				len(d.c.Converter.Calls()) != 1 || len(d.docuseal().Submissions()) != 1 {
				t.Fatal("retry failed to preserve the old PDF or repeated preparation or submission")
			}
		})
	}
}

func (d *docEnv) secondRequestServer(ctx context.Context) *httptest.Server {
	d.t.Helper()
	d.mu.Lock()
	cfg := d.moduleConfig
	d.mu.Unlock()
	cfg.DB = d.c.ModuleDB(modID)
	second := lawpaydocuseal.New(cfg)
	if err := second.StartRequestClaims(ctx); err != nil {
		d.t.Fatal(err)
	}
	d.t.Cleanup(second.CloseRequestClaims)
	other := httptest.NewServer(second.Handler())
	d.t.Cleanup(other.Close)
	return other
}

func TestCoreDocSigRequestIdempotencyLostClaimCleansDOCX(t *testing.T) {
	ctx := requestTestContext(t)
	converted, holdConversion, releaseConversion := requestGate(ctx)
	defer releaseConversion()
	var brokenPath atomic.Pointer[string]
	d := newDocEnv(t, docOpts{edition: "pro", afterCoreCall: func(r *http.Request, _ *http.Response) error {
		if path := brokenPath.Load(); path != nil && r.Method == http.MethodGet && r.URL.Path == *path {
			return errors.New("synthetic loss of access to the abandoned conversion")
		}
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/conversions") {
			holdConversion()
		}
		return nil
	}})
	body := d.docxRequestBody()
	raw := requestJSON(t, body)
	token, key := d.ctxFor(coretest.Staff), "synthetic-lost-claim-"+randHex()
	type result struct {
		r   resp
		err error
	}
	finished := make(chan result, 1)
	go func() {
		r, err := d.postRequestContext(ctx, token, key, raw)
		finished <- result{r, err}
	}()
	select {
	case <-converted:
	case done := <-finished:
		t.Fatalf("request returned before conversion: %d %s (%v)", done.r.status, done.r.body, done.err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	var pdf string
	for _, file := range d.files(d.matter) {
		if file["id"] != body["file_id"] {
			pdf = jsonStr(t, file, "id")
		}
	}
	if pdf == "" {
		t.Fatal("the conversion did not leave a PDF")
	}
	pdfPath := "/api/v1/files/" + pdf
	attempt := d.text(`SELECT claim_id FROM api_request_claims`)
	brokenPath.Store(&pdfPath)
	replacement := randHex()
	if _, err := d.mdb.ExecContext(ctx, `UPDATE api_request_claims SET claim_owner = $1, claim_id = $2`,
		"replacement-process-"+randHex(), replacement); err != nil {
		t.Fatal(err)
	}
	releaseConversion()
	select {
	case done := <-finished:
		if done.err != nil || done.r.status != http.StatusServiceUnavailable || done.r.str(t, "code") != "request_claim_uncertain" {
			t.Fatalf("request after losing claim: %d %s (%v)", done.r.status, done.r.body, done.err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if got := d.text(`SELECT document_id FROM request_pdf_cleanups WHERE attempt_id = $1`, attempt); got != pdf {
		t.Fatalf("cleanup for the displaced attempt references %q, want %q", got, pdf)
	}
	if files := d.files(d.matter); len(files) != 2 {
		t.Fatalf("after losing claim, active matter files = %+v, want the DOCX and PDF", files)
	}
	if got := d.text(`SELECT claim_id FROM api_request_claims`); got != replacement {
		t.Fatalf("replacement claim = %q, want %q", got, replacement)
	}
	brokenPath.Store(nil)
	waitRequestCondition(t, "the displaced attempt's cleanup to settle", func() bool {
		return d.count(`SELECT count(*) FROM request_pdf_cleanups WHERE attempt_id = $1`, attempt) == 0
	})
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
			if files := d.files(d.matter); len(files) != 2 {
				t.Fatalf("after failed download, active matter files = %+v, want the original DOCX and retained PDF", files)
			}
			if n := d.count(`SELECT (SELECT count(*) FROM api_request_keys) + (SELECT count(*) FROM api_request_claims)`); n != 0 {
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
			if n := len(d.files(d.matter)); n != 3 {
				t.Fatalf("after retry, found %d active matter files, want the DOCX and both PDFs", n)
			}
		})
	}
}

func TestCoreDocSigRequestIdempotencyCleanupDatabaseError(t *testing.T) {
	for _, mode := range []string{"read", "delete"} {
		t.Run(mode, func(t *testing.T) {
			ctx := requestTestContext(t)
			var fail atomic.Bool
			var faults atomic.Int32
			fail.Store(true)
			d := newDocEnv(t, docOpts{edition: "pro", wrapDB: func(db *sql.DB) *sql.DB {
				return withRequestDBFault(t, ctx, db, requestDBFault{beforeStatement: func(query string) error {
					cleanupRead := mode == "read" && strings.Contains(query, "api_request_claims") && strings.HasSuffix(query, "FOR UPDATE")
					cleanupDelete := mode == "delete" && strings.HasPrefix(query, "DELETE FROM api_request_claims")
					if fail.Load() && (cleanupRead || cleanupDelete) {
						faults.Add(1)
						return errors.New("synthetic cleanup database failure")
					}
					return nil
				}})
			}})
			body := d.docxRequestBody()
			raw := requestJSON(t, body)
			token, key := d.ctxFor(coretest.Staff), "synthetic-cleanup-db-"+randHex()
			d.tr.failNextLike(http.MethodGet, "/api/v1/files/", "/download", 1)
			first := d.postRequest(token, key, raw)
			if first.status != http.StatusServiceUnavailable || faults.Load() == 0 {
				t.Fatalf("first send: %d %s, cleanup database faults %d", first.status, first.body, faults.Load())
			}
			oldPDF := d.text(`SELECT converted_document_id FROM api_request_claims`)
			if oldPDF == "" {
				t.Fatal("failed cleanup lost the recorded PDF")
			}
			fail.Store(false)
			retry := d.postRequest(token, key, raw)
			if retry.status != http.StatusCreated || retry.str(t, "state") != "sent" {
				t.Fatalf("retry after cleanup database error: %d %s", retry.status, retry.body)
			}
			files := d.files(d.matter)
			if len(files) != 3 {
				t.Fatalf("active matter files = %+v, want the DOCX and both PDFs", files)
			}
		})
	}
}

func TestCoreDocSigRequestIdempotencyUnrecordedPDFCleanup(t *testing.T) {
	ctx := requestTestContext(t)
	var recordFault, readFault atomic.Bool
	d := newDocEnv(t, docOpts{edition: "pro", wrapDB: func(db *sql.DB) *sql.DB {
		return withRequestDBFault(t, ctx, db, requestDBFault{beforeStatement: func(query string) error {
			if strings.HasPrefix(query, "UPDATE api_request_claims SET converted_document_id") && recordFault.CompareAndSwap(false, true) {
				return errors.New("synthetic PDF record failure")
			}
			if strings.Contains(query, "api_request_claims") && strings.HasSuffix(query, "FOR UPDATE") && readFault.CompareAndSwap(false, true) {
				return errors.New("synthetic cleanup read failure")
			}
			return nil
		}})
	}})
	body := d.docxRequestBody()
	raw := requestJSON(t, body)
	token, key := d.ctxFor(coretest.Staff), "synthetic-unrecorded-pdf-"+randHex()
	first := d.postRequest(token, key, raw)
	if first.status != http.StatusBadGateway || !recordFault.Load() || !readFault.Load() {
		t.Fatalf("send with record and read faults: %d %s, faults %t and %t", first.status, first.body, recordFault.Load(), readFault.Load())
	}
	if files := d.files(d.matter); len(files) != 2 {
		t.Fatalf("after failed record and read, active files = %+v, want the DOCX and retained PDF", files)
	}
	if len(d.c.Converter.Calls()) != 1 || len(d.docuseal().Submissions()) != 0 {
		t.Fatal("failed preparation should convert once and make no submissions")
	}
	retry := d.postRequest(token, key, raw)
	if retry.status != http.StatusCreated || retry.str(t, "state") != "sent" || len(d.files(d.matter)) != 3 {
		t.Fatalf("retry after preserving the unrecorded PDF: %d %s", retry.status, retry.body)
	}
}

func TestCoreDocSigRequestIdempotencyRetriesClaimRelease(t *testing.T) {
	ctx := requestTestContext(t)
	releasing, holdRelease, finishRelease := requestGate(ctx)
	defer finishRelease()
	background, holdBackground, finishBackground := requestGate(ctx)
	defer finishBackground()
	saved := make(chan struct{})
	var savedOnce sync.Once
	var recordFault, cleanupFault atomic.Bool
	var releaseWrites atomic.Int32
	d := newDocEnv(t, docOpts{edition: "pro", afterCoreCall: func(r *http.Request, response *http.Response) error {
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/files/") &&
			recordFault.Load() && cleanupFault.CompareAndSwap(false, true) {
			response.StatusCode = http.StatusServiceUnavailable
		}
		return nil
	}, wrapDB: func(db *sql.DB) *sql.DB {
		return withRequestDBFault(t, ctx, db, requestDBFault{
			beforeStatement: func(query string) error {
				if strings.HasPrefix(query, "UPDATE api_request_claims SET converted_document_id") && recordFault.CompareAndSwap(false, true) {
					return errors.New("synthetic PDF record failure")
				}
				if strings.HasPrefix(query, "UPDATE api_request_claims SET reclaimable = true") {
					if releaseWrites.Add(1) <= 3 {
						holdRelease()
						return errors.New("synthetic claim release failure")
					}
					holdBackground()
				}
				return nil
			},
			afterExec: func(query string) error {
				if strings.HasPrefix(query, "UPDATE api_request_claims SET reclaimable = true") {
					savedOnce.Do(func() { close(saved) })
				}
				return nil
			},
		})
	}})
	body := d.docxRequestBody()
	raw := requestJSON(t, body)
	token, key := d.ctxFor(coretest.Staff), "synthetic-release-retry-"+randHex()
	type result struct {
		response resp
		err      error
	}
	finished := make(chan result, 1)
	go func() {
		response, err := d.postRequestContext(ctx, token, key, raw)
		finished <- result{response, err}
	}()
	select {
	case <-releasing:
	case out := <-finished:
		t.Fatalf("request finished before release: %d %s (%v)", out.response.status, out.response.body, out.err)
	case <-ctx.Done():
		t.Fatalf("claim release never started: %v", ctx.Err())
	}
	busy := d.postRequest(token, key, raw)
	if busy.status != http.StatusConflict || busy.str(t, "code") != "request_in_progress" {
		t.Fatalf("retry while release is in flight: %d %s, want 409 request_in_progress", busy.status, busy.body)
	}
	finishRelease()
	var first result
	select {
	case first = <-finished:
	case <-ctx.Done():
		t.Fatalf("send never returned after the release failed: %v", ctx.Err())
	}
	if first.err != nil || first.response.status != http.StatusBadGateway {
		t.Fatalf("send with an unrecorded PDF: %d %s (%v)", first.response.status, first.response.body, first.err)
	}
	select {
	case <-background:
	case <-ctx.Done():
		t.Fatalf("background release never started: %v", ctx.Err())
	}
	other := d.secondRequestServer(ctx)
	blocked, err := postRequestAt(ctx, other.URL, token, key, raw)
	if err != nil || blocked.status != http.StatusConflict || blocked.str(t, "code") != "request_in_progress" {
		t.Fatalf("retry on the other server before release: %d %s (%v), want 409 request_in_progress", blocked.status, blocked.body, err)
	}
	if conversions := len(d.c.Converter.Calls()); conversions != 1 {
		t.Fatalf("made %d conversions before the release succeeded, want 1", conversions)
	}
	finishBackground()
	select {
	case <-saved:
	case <-ctx.Done():
		t.Fatalf("background release never saved the claim: %v", ctx.Err())
	}
	files := d.files(d.matter)
	if len(files) != 2 {
		t.Fatalf("files before cleanup = %+v, want the DOCX and its unrecorded conversion", files)
	}
	for _, file := range files {
		if file["id"] == body["file_id"] {
			continue
		}
		if got := d.text(`SELECT converted_document_id FROM api_request_claims WHERE reclaimable`); got != file["id"] {
			t.Fatalf("background release saved PDF %q, want %s", got, file["id"])
		}
		if got := d.text(`SELECT converted_document_version_id FROM api_request_claims WHERE reclaimable`); got != file["current_version_id"] {
			t.Fatalf("background release saved version %q, want %s", got, file["current_version_id"])
		}
	}
	retry, err := postRequestAt(ctx, other.URL, token, key, raw)
	if err != nil || retry.status != http.StatusCreated || retry.str(t, "state") != "sent" {
		t.Fatalf("retry on the other server after autonomous release: %d %s (%v)", retry.status, retry.body, err)
	}
	if files := d.files(d.matter); len(files) != 3 {
		t.Fatalf("active files = %+v, want the DOCX and both PDFs", files)
	}
	if conversions := len(d.c.Converter.Calls()); conversions != 2 {
		t.Fatalf("made %d conversions after successful retry, want 2", conversions)
	}
}

func TestCoreDocSigRequestIdempotencyFinalCommitError(t *testing.T) {
	for _, mode := range []string{"applied", "rolled back"} {
		t.Run(mode, func(t *testing.T) {
			ctx := requestTestContext(t)
			var armed, faulted atomic.Bool
			d := newDocEnv(t, docOpts{edition: "pro", maxOpenConns: 1,
				afterCoreCall: func(r *http.Request, _ *http.Response) error {
					// The converted PDF has been recorded. The next commit is the final one.
					if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/download") {
						armed.Store(true)
					}
					return nil
				},
				wrapDB: func(db *sql.DB) *sql.DB {
					return withCommitFault(t, ctx, db, func(tx driver.Tx) error {
						if !armed.Load() || !faulted.CompareAndSwap(false, true) {
							return tx.Commit()
						}
						finish := tx.Commit
						if mode == "rolled back" {
							finish = tx.Rollback
						}
						if err := finish(); err != nil {
							return err
						}
						return errors.New("synthetic commit acknowledgement lost")
					})
				},
			})
			raw := requestJSON(t, d.docxRequestBody())
			token := d.ctxFor(coretest.Staff)
			key := "synthetic-commit-error-" + randHex()
			first := d.postRequest(token, key, raw)
			if !faulted.Load() {
				t.Fatalf("final commit fault did not run (%d %s)", first.status, first.body)
			}
			if mode == "rolled back" {
				if first.status != http.StatusServiceUnavailable || first.str(t, "code") != "request_claim_uncertain" ||
					!strings.Contains(first.str(t, "message"), "Retry with the same key") {
					t.Fatalf("rolled back final commit: %d %s, want 503 with a same-key retry", first.status, first.body)
				}
				if len(d.files(d.matter)) != 2 || d.count(`SELECT (SELECT count(*) FROM api_request_keys) + (SELECT count(*) FROM api_request_claims)`) != 0 ||
					d.count(`SELECT count(*) FROM document_requests`) != 0 || len(d.docuseal().Submissions()) != 0 {
					t.Fatal("rolled back final commit did not preserve the PDF or left a key, request or submission")
				}
				first = d.postRequest(token, key, raw)
			}
			if first.status != http.StatusCreated || first.str(t, "state") != "sent" {
				t.Fatalf("send after final commit error: %d %s, want 201 and sent", first.status, first.body)
			}
			replay := d.postRequest(token, key, raw)
			if replay.status != http.StatusCreated || replay.str(t, "id") != first.str(t, "id") || replay.str(t, "state") != "sent" {
				t.Fatalf("replay after final commit error: %d %s", replay.status, replay.body)
			}
			wantFiles := 2
			if mode == "rolled back" {
				wantFiles++
			}
			if len(d.files(d.matter)) != wantFiles || d.count(`SELECT count(*) FROM document_requests`) != 1 || len(d.docuseal().Submissions()) != 1 {
				t.Fatal("expected the retained files, one request and one submission")
			}
		})
	}
}

func TestCoreDocSigRequestIdempotencyUnkeyedDOCXCommitError(t *testing.T) {
	for _, mode := range []string{"confirmed rollback", "unknown rolled back", "unknown applied"} {
		t.Run(mode, func(t *testing.T) {
			ctx := requestTestContext(t)
			var armed, faulted atomic.Bool
			d := newDocEnv(t, docOpts{edition: "pro", maxOpenConns: 1,
				afterCoreCall: func(r *http.Request, _ *http.Response) error {
					if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/download") {
						armed.Store(true)
					}
					return nil
				},
				wrapDB: func(db *sql.DB) *sql.DB {
					return withCommitFault(t, ctx, db, func(tx driver.Tx) error {
						if !armed.Load() || !faulted.CompareAndSwap(false, true) {
							return tx.Commit()
						}
						finish := tx.Rollback
						if mode == "unknown applied" {
							finish = tx.Commit
						}
						if err := finish(); err != nil {
							return err
						}
						if mode == "confirmed rollback" {
							return pgx.ErrTxCommitRollback
						}
						return errors.New("synthetic commit acknowledgement lost")
					})
				},
			})
			body := d.docxRequestBody()
			first := d.postRequest(d.ctxFor(coretest.Staff), "", requestJSON(t, body))
			wantStatus := http.StatusBadGateway
			if mode == "unknown applied" {
				wantStatus = http.StatusServiceUnavailable
			}
			if !faulted.Load() || first.status != wantStatus {
				t.Fatalf("unkeyed commit error: %d %s, faulted %t", first.status, first.body, faulted.Load())
			}
			files := d.files(d.matter)
			requests := d.count(`SELECT count(*) FROM document_requests`)
			if mode == "unknown applied" {
				if len(files) != 2 || requests != 1 {
					t.Fatalf("applied commit left files %+v and %d requests, want the DOCX, converted PDF and request", files, requests)
				}
				if id := first.str(t, "request_id"); id == "" || id != d.text(`SELECT id FROM document_requests`) ||
					strings.Contains(first.str(t, "message"), "same key") {
					t.Fatalf("applied unkeyed commit did not return the saved request ID and status advice: %s", first.body)
				}
			} else if len(files) != 2 || requests != 0 {
				t.Fatalf("rolled back commit left files %+v and %d requests, want the DOCX and retained PDF", files, requests)
			}
			if n := len(d.docuseal().Submissions()); n != 0 {
				t.Fatalf("unkeyed commit error made %d submissions, want 0", n)
			}
		})
	}
}

// withCommitFault opens another pool with the module login and wraps only driver commits.
func withCommitFault(t *testing.T, ctx context.Context, db *sql.DB, commit func(driver.Tx) error) *sql.DB {
	t.Helper()
	return withRequestDBFault(t, ctx, db, requestDBFault{commit: commit})
}

type requestDBFault struct {
	commit          func(driver.Tx) error
	beforeStatement func(string) error
	afterExec       func(string) error
}

func withRequestDBFault(t *testing.T, ctx context.Context, db *sql.DB, fault requestDBFault) *sql.DB {
	t.Helper()
	wrapped := sql.OpenDB(requestFaults(t, ctx, db, fault))
	t.Cleanup(func() { _ = wrapped.Close() })
	return wrapped
}

func requestFaults(t *testing.T, ctx context.Context, db *sql.DB, fault requestDBFault) driver.Connector {
	t.Helper()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	var config *pgx.ConnConfig
	if err := conn.Raw(func(raw any) error {
		config = raw.(*stdlib.Conn).Conn().Config()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return requestFaultConnector{Connector: stdlib.GetConnector(*config), fault: fault}
}

type requestFaultConnector struct {
	driver.Connector
	fault requestDBFault
}

func (c requestFaultConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return requestFaultConn{Conn: conn.(*stdlib.Conn), fault: c.fault}, nil
}

type requestFaultConn struct {
	*stdlib.Conn
	fault requestDBFault
}

func (c requestFaultConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.Conn.BeginTx(ctx, opts)
	if err != nil || c.fault.commit == nil {
		return tx, err
	}
	return commitFaultTx{Tx: tx, commit: c.fault.commit}, nil
}

func (c requestFaultConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if c.fault.beforeStatement != nil {
		if err := c.fault.beforeStatement(query); err != nil {
			return nil, err
		}
	}
	res, err := c.Conn.ExecContext(ctx, query, args)
	if err == nil && c.fault.afterExec != nil {
		err = c.fault.afterExec(query)
	}
	return res, err
}

func (c requestFaultConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if c.fault.beforeStatement != nil {
		if err := c.fault.beforeStatement(query); err != nil {
			return nil, err
		}
	}
	return c.Conn.QueryContext(ctx, query, args)
}

type commitFaultTx struct {
	driver.Tx
	commit func(driver.Tx) error
}

func (tx commitFaultTx) Commit() error { return tx.commit(tx.Tx) }

func TestCoreDocSigRequestIdempotencyDOCXCancellation(t *testing.T) {
	ctx := requestTestContext(t)
	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()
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
		case <-callCtx.Done():
			return r.Context().Err()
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
		if callCtx.Err() != nil && r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/files/") &&
			!strings.HasSuffix(r.URL.Path, "/download") {
			holdCleanup()
		}
	})
	defer d.setHold(nil)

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
		t.Fatalf("first call returned before checking the converted PDF: %d %s", recorded.Code, recorded.Body)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	// The claim remains busy until cleanup finishes, but cleanup leaves the connection free.
	d.mu.Lock()
	stats := d.moduleDB.Stats()
	d.mu.Unlock()
	if stats.MaxOpenConnections != 1 {
		t.Fatalf("module database connection limit = %d, want 1", stats.MaxOpenConnections)
	}
	busy := d.postRequest(token, key, raw)
	if busy.status != http.StatusConflict || busy.header.Get("Retry-After") != "1" || busy.str(t, "code") != "request_in_progress" {
		t.Fatalf("retry while cleanup waits: %d %s, Retry-After %q", busy.status, busy.body, busy.header.Get("Retry-After"))
	}
	releaseCleanup()
	select {
	case <-finished:
	case <-ctx.Done():
		t.Fatalf("waiting for the cancelled call to finish: %v", ctx.Err())
	}
	retry := d.postRequest(token, key, raw)
	if retry.status != http.StatusCreated || retry.str(t, "state") != "sent" {
		t.Fatalf("retry after cancellation: %d %s, want 201 and sent", retry.status, retry.body)
	}
	if files := d.files(d.matter); len(files) != 3 {
		t.Fatalf("after cancellation and retry, active matter files = %+v, want the DOCX and both PDFs", files)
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

package acceptance

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"
)

const docuSealPDFCreate = "/api/submissions/pdf"

// lostDispatch is a keyed request whose commit acknowledgment was lost: the
// row is saved on "sending" with a dispatch that never started.
type lostDispatch struct {
	*docEnv
	token, key, id string
	raw            []byte
	// restore ends the database outage that followed the lost acknowledgment.
	restore func()
}

// loseCommitBeforeDispatch leaves a request as lostDispatch describes. The
// recovery sweep runs beside every request and takes the same dispatch lock as
// a replay, so whichever takes it first recovers the request and the other
// leaves it alone. With sweep false the sweep cannot list dispatches, and only
// a request the test makes can recover this one.
func loseCommitBeforeDispatch(t *testing.T, sweep bool) lostDispatch {
	t.Helper()
	ctx := requestTestContext(t)
	var armed, lost, blockRead atomic.Bool
	d := newDocEnv(t, docOpts{edition: "pro", maxOpenConns: 1,
		afterCoreCall: func(r *http.Request, _ *http.Response) error {
			if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/download") {
				armed.Store(true)
			}
			return nil
		},
		wrapDB: func(db *sql.DB) *sql.DB {
			return withRequestDBFault(t, ctx, db, requestDBFault{
				commit: func(tx driver.Tx) error {
					err := tx.Commit()
					if err == nil && armed.Load() && lost.CompareAndSwap(false, true) {
						blockRead.Store(true)
						return errors.New("synthetic lost request commit acknowledgment")
					}
					return err
				},
				beforeStatement: func(query string) error {
					if !sweep && strings.HasPrefix(query, "SELECT request_id FROM document_request_dispatches") {
						return errors.New("synthetic stopped recovery sweep")
					}
					if blockRead.Load() && (strings.Contains(query, "FOR UPDATE") || strings.Contains(query, "document_request_dispatches")) {
						return errors.New("synthetic outage after request commit")
					}
					return nil
				},
			})
		},
	})
	l := lostDispatch{docEnv: d, raw: requestJSON(t, d.docxRequestBody()), token: d.ctxFor(coretest.Staff),
		key: "synthetic-pre-dispatch-" + randHex(), restore: func() { blockRead.Store(false) }}
	first := d.postRequest(l.token, l.key, l.raw)
	if !lost.Load() || first.status != http.StatusServiceUnavailable {
		t.Fatalf("send after lost commit: %d %s, faulted %t", first.status, first.body, lost.Load())
	}
	l.id = d.text(`SELECT request_id FROM api_request_keys`)
	if first.str(t, "request_id") != l.id || !strings.Contains(first.str(t, "message"), "same key and body") {
		t.Fatalf("committed keyed request did not return status and retry advice: %s", first.body)
	}
	if d.count(`SELECT count(*) FROM document_request_dispatches WHERE request_id = $1 AND NOT started`, l.id) != 1 {
		t.Fatal("request committed without its pre-dispatch marker")
	}
	return l
}

// recovered checks the replay of a request that stopped before its dispatch.
func (l lostDispatch) recovered(t *testing.T, replay resp) {
	t.Helper()
	if replay.status != http.StatusCreated || replay.str(t, "id") != l.id || replay.str(t, "state") != "error" ||
		replay.str(t, "last_error") != "The request stopped before it could be sent." {
		t.Fatalf("replay after database recovery: %d %s", replay.status, replay.body)
	}
	if n := len(l.docuseal().CallsTo(http.MethodPost, docuSealPDFCreate)); n != 0 {
		t.Fatalf("recovery made %d DocuSeal creates before the dispatch started", n)
	}
	if n := len(l.files(l.matter)); n != 2 {
		t.Fatalf("recovery left %d files, want the original DOCX and its PDF", n)
	}
}

func TestCoreDocSigRequestIdempotencyRecoveryBeforeDispatch(t *testing.T) {
	l := loseCommitBeforeDispatch(t, false)
	l.restore()
	l.recovered(t, l.postRequest(l.token, l.key, l.raw))
}

// A replay that finds the dispatch lock held leaves the request to the holder
// and answers "sending". If the holder goes away without finishing, the
// recovery sweep finishes the request with no further call from anyone.
func TestCoreDocSigRequestIdempotencyReplayWhileDispatchLocked(t *testing.T) {
	ctx := requestTestContext(t)
	l := loseCommitBeforeDispatch(t, true)
	holder, err := l.mdb.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = holder.Raw(func(any) error { return driver.ErrBadConn })
		_ = holder.Close()
	}()
	lockID := testRequestLockID("lawpay-docuseal request dispatch", l.id)
	// The outage still keeps the sweep and every request away from the dispatch.
	if _, err := holder.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, lockID); err != nil {
		t.Fatalf("holding the dispatch lock: %v", err)
	}
	l.restore()
	replay := l.postRequest(l.token, l.key, l.raw)
	if replay.status != http.StatusCreated || replay.str(t, "id") != l.id || replay.str(t, "state") != "sending" {
		t.Fatalf("replay while another session holds the dispatch: %d %s", replay.status, replay.body)
	}
	if l.count(`SELECT count(*) FROM document_request_dispatches WHERE request_id = $1 AND NOT started`, l.id) != 1 {
		t.Fatal("the dispatch was settled while another session held its lock")
	}
	var unlocked bool
	if err := holder.QueryRowContext(ctx, `SELECT pg_advisory_unlock($1)`, lockID).Scan(&unlocked); err != nil || !unlocked {
		t.Fatalf("releasing the dispatch lock: unlocked %t, error %v", unlocked, err)
	}
	waitRequestCondition(t, "the recovery sweep to finish the request", func() bool {
		return l.text(`SELECT state FROM document_requests WHERE id = $1`, l.id) == "error"
	})
	l.recovered(t, l.postRequest(l.token, l.key, l.raw))
}

func TestCoreDocSigRequestIdempotencyRecoveryAfterCreate(t *testing.T) {
	for _, mode := range []string{"GET", "second instance"} {
		t.Run(mode, func(t *testing.T) {
			ctx := requestTestContext(t)
			var lost atomic.Bool
			d := newDocEnv(t, docOpts{edition: "pro",
				afterDocuSealCall: func(r *http.Request, res *http.Response) error {
					if r.Method == http.MethodPost && r.URL.Path == docuSealPDFCreate &&
						res.StatusCode < http.StatusMultipleChoices && lost.CompareAndSwap(false, true) {
						return errors.New("synthetic lost DocuSeal create acknowledgment")
					}
					return nil
				},
				wrapDB: func(db *sql.DB) *sql.DB {
					return withRequestDBFault(t, ctx, db, requestDBFault{beforeStatement: func(query string) error {
						if strings.HasPrefix(query, "SELECT request_id FROM document_request_dispatches") ||
							(mode == "second instance" && strings.HasPrefix(query, "SELECT EXISTS (SELECT 1 FROM document_request_dispatches")) {
							return errors.New("synthetic outage on original recovery path")
						}
						return nil
					}})
				},
			})
			body := d.requestBody()
			body["signers"] = []map[string]any{{"contact_id": d.avery, "deliver_by": []string{"portal"}}}
			raw := requestJSON(t, body)
			token, key := d.ctxFor(coretest.Staff), "synthetic-lost-create-"+randHex()
			first := d.postRequest(token, key, raw)
			if !lost.Load() || first.status != http.StatusBadGateway || first.str(t, "code") != "docuseal_failed" {
				t.Fatalf("send after lost DocuSeal response: %d %s, faulted %t", first.status, first.body, lost.Load())
			}
			id := d.text(`SELECT request_id FROM api_request_keys`)
			created := d.docuseal().Last()
			if created.ID == "" || created.Submitters[0].ExternalID != modID+":"+id {
				t.Fatalf("created submission is missing the request's external ID: %+v", created)
			}
			if mode == "GET" {
				if g := d.request(id); g["state"] != "sent" || g["sent_file_id"] == nil {
					t.Fatalf("GET did not adopt the submission and file the portal copy: %+v", g)
				}
			} else {
				other := d.secondRequestServer(ctx)
				waitRequestCondition(t, "the second instance to adopt the submission with a fresh context", func() bool {
					replay, err := postRequestAt(ctx, other.URL, d.ctxFor(coretest.Staff), key, raw)
					if err != nil || replay.status != http.StatusCreated || replay.str(t, "id") != id {
						t.Fatalf("replay on the second instance: %d %s (%v)", replay.status, replay.body, err)
					}
					return replay.str(t, "state") == "sent"
				})
			}
			if got := d.text(`SELECT docuseal_submission_id FROM document_requests WHERE id = $1`, id); got != created.ID {
				t.Fatalf("request adopted submission %q, want %q", got, created.ID)
			}
			if n := len(d.docuseal().CallsTo(http.MethodPost, docuSealPDFCreate)); n != 1 {
				t.Fatalf("lost create response and recovery made %d DocuSeal creates, want one", n)
			}
		})
	}
}

func TestCoreDocSigRequestIdempotencyRecoveryAfterTerminalOutage(t *testing.T) {
	for _, mode := range []string{"refusal", "archive", "refusal with lock loss"} {
		t.Run(mode, func(t *testing.T) {
			ctx := requestTestContext(t)
			var down atomic.Bool
			var direct, outbox atomic.Int32
			d := newDocEnv(t, docOpts{edition: "pro", wrapDB: func(db *sql.DB) *sql.DB {
				return withRequestDBFault(t, ctx, db, requestDBFault{beforeStatement: func(query string) error {
					if strings.HasPrefix(query, "UPDATE document_requests SET state = 'error'") {
						direct.Add(1)
					} else if strings.HasPrefix(query, "INSERT INTO document_request_failures") {
						outbox.Add(1)
					} else {
						return nil
					}
					if down.Load() {
						return errors.New("synthetic terminal database outage")
					}
					return nil
				}})
			}})
			body := d.requestBody()
			reason, code := "DocuSeal refused the request: ", "docuseal_failed"
			if mode == "archive" {
				body["signers"] = []map[string]any{{"contact_id": d.avery, "deliver_by": []string{"portal"}}}
				d.tr.rejectNext(http.MethodPost, "/api/v1/files")
				reason, code = "The copy for the client portal couldn't be filed on the matter.", "send_failed"
			} else {
				d.setting("docuseal_api_key", "dsk_"+randHex())
			}
			raw := requestJSON(t, body)
			token, key := d.ctxFor(coretest.Staff), "synthetic-outcome-outage-"+randHex()
			down.Store(true)
			defer down.Store(false)
			first := d.postRequest(token, key, raw)
			if first.status != http.StatusBadGateway || first.str(t, "code") != code || direct.Load() < 3 || outbox.Load() < 3 {
				t.Fatalf("send with terminal writes down: %d %s, direct %d, outbox %d", first.status, first.body, direct.Load(), outbox.Load())
			}
			if mode != "archive" {
				d.setting("docuseal_api_key", d.secrets["docuseal_api_key"])
			}
			id := d.text(`SELECT request_id FROM api_request_keys`)
			if d.count(`SELECT count(*) FROM document_requests WHERE id = $1 AND dispatch_pending`, id) != 1 {
				t.Fatal("dispatch was not pending while terminal writes failed")
			}
			if mode == "refusal with lock loss" {
				lock := testRequestLockID("lawpay-docuseal request dispatch", id)
				var killed bool
				err := d.mdb.QueryRowContext(ctx, `SELECT pg_terminate_backend(pid) FROM pg_locks
					WHERE locktype = 'advisory' AND granted AND (classid::bigint << 32) | objid::bigint = $1
					AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`, lock).Scan(&killed)
				if err != nil || !killed {
					t.Fatalf("terminating the dispatch session: %t, %v", killed, err)
				}
				d.secondRequestServer(ctx)
				waitRequestCondition(t, "the second instance to see the missing submission", func() bool {
					return d.count(`SELECT count(*) FROM document_requests WHERE id = $1 AND state = 'error' AND dispatch_pending AND dispatch_unconfirmed`, id) == 1
				})
			}
			down.Store(false)
			waitRequestCondition(t, "the background worker to save the exact outcome", func() bool {
				return d.count(`SELECT count(*) FROM document_requests WHERE id = $1 AND state = 'error' AND NOT dispatch_pending AND NOT dispatch_unconfirmed`, id) == 1
			})
			replay := d.postRequest(token, key, raw)
			if replay.status != http.StatusCreated || replay.str(t, "id") != id || replay.str(t, "state") != "error" ||
				!strings.HasPrefix(replay.str(t, "last_error"), reason) {
				t.Fatalf("replay after terminal writes recover: %d %s", replay.status, replay.body)
			}
			submissions := d.docuseal().Submissions()
			if mode != "archive" && len(submissions) != 0 || mode == "archive" && (len(submissions) != 1 || !submissions[0].Archived) {
				t.Fatalf("unexpected submissions after %s: %+v", mode, submissions)
			}
			if n := len(d.docuseal().CallsTo(http.MethodPost, docuSealPDFCreate)); n != 1 {
				t.Fatalf("terminal recovery made %d creates total, want one", n)
			}
			if n := len(d.docuseal().CallsTo(http.MethodGet, "/api/submitters")); mode != "refusal with lock loss" && n != 0 {
				t.Fatalf("terminal recovery looked up a known outcome %d times", n)
			}
		})
	}
}

func TestCoreDocSigRequestIdempotencyExpiryAfterPreparation(t *testing.T) {
	var clock atomic.Pointer[testClock]
	d := newDocEnv(t, docOpts{edition: "pro", afterCoreCall: func(r *http.Request, _ *http.Response) error {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/download") {
			clock.Load().Advance(3 * time.Hour)
		}
		return nil
	}})
	clock.Store(d.clock)
	body := d.docxRequestBody()
	body["expire_days"] = 2
	raw := requestJSON(t, body)
	first := d.postRequest(d.ctxFor(coretest.Staff), "synthetic-expiry-"+randHex(), raw)
	if first.status != http.StatusCreated || first.str(t, "state") != "sent" {
		t.Fatalf("send after conversion: %d %s", first.status, first.body)
	}
	now := d.clock.Now()
	if got := first.str(t, "sent_at"); got != now.Format(time.RFC3339) {
		t.Fatalf("sent_at = %q, want %s after the PDF download", got, now)
	}
	expires := now.AddDate(0, 0, 2).Format(time.RFC3339)
	if got := first.str(t, "expires_at"); got != expires || d.docuseal().Last().ExpireAt != expires {
		t.Fatalf("expires_at = %q, DocuSeal = %q, want %s", got, d.docuseal().Last().ExpireAt, expires)
	}
}

func TestCoreDocSigDispatchContractAndFormReplay(t *testing.T) {
	for _, entry := range []string{"contract", "form"} {
		t.Run(entry, func(t *testing.T) {
			var lost, allowLookup atomic.Bool
			d := newDocEnv(t, docOpts{edition: "pro", consumer: entry == "contract",
				afterDocuSealCall: func(r *http.Request, res *http.Response) error {
					if r.URL.Path == docuSealPDFCreate && r.Method == http.MethodPost && lost.CompareAndSwap(false, true) {
						return errors.New("synthetic lost create response")
					}
					if r.URL.Path == "/api/submitters" && !allowLookup.Load() {
						return errors.New("synthetic unavailable external ID lookup")
					}
					return nil
				},
			})
			file := d.upload(d.c.Staff, d.matter, "Tagged.pdf", "application/pdf", []byte(taggedPDF))
			key := "synthetic-" + randHex()
			var id string
			var createInput, firstCreate map[string]any
			var form url.Values
			switch entry {
			case "contract":
				in := map[string]any{"matter_id": d.matter, "file_id": file, "title": "Original",
					"signers": []map[string]any{{"role": "client", "contact_id": d.avery}}}
				first := d.contractCallID("create", key, coretest.Staff, d.matter, in)
				if first["ok"] != true {
					t.Fatalf("first contract call: %+v", first)
				}
				id = d.text(`SELECT document_request_id FROM contract_requests WHERE request_id = $1`, key)
				firstCreate, createInput = first, in
				in["title"] = "Changed by retry"
				for _, answer := range []map[string]any{first, d.contractCallID("create", key, coretest.Staff, d.matter, in)} {
					result, _ := answer["result"].(map[string]any)
					if result["signature_request_id"] != id || result["status"] != "sent" {
						t.Fatalf("pending contract replay: %+v, want %s", answer, id)
					}
				}
			case "form":
				form = url.Values{"matter_id": {d.matter}, "file_id": {file}, "mode": {"as_is"}, "title": {"Original"},
					"idempotency_key": {key}, "signer_count": {"1"}, "signer_0_role": {"Client"}, "signer_0_person": {"contact:" + d.avery},
					"signer_0_email": {"true"}}
				first := d.form("/matter/sign", coretest.Staff, form)
				id = d.text(`SELECT request_id FROM form_sends WHERE idempotency_key = $1`, key)
				form.Set("title", "Changed by retry")
				for _, answer := range []resp{first, d.form("/matter/sign", coretest.Staff, form)} {
					if answer.status != http.StatusOK || !strings.Contains(string(answer.body), id) || !strings.Contains(string(answer.body), "still pending") {
						t.Fatalf("pending form replay: %d %s, want %s", answer.status, answer.body, id)
					}
				}
			}
			if !lost.Load() || id == "" {
				t.Fatalf("lost response = %t, linked request = %q", lost.Load(), id)
			}
			allowLookup.Store(true)
			waitRequestCondition(t, "the linked request to send", func() bool {
				if entry == "form" {
					answer := d.form("/matter/sign", coretest.Staff, form)
					if d.mailsWith(d.avery, "Sign here:") == 0 {
						return false
					}
					if answer.status != http.StatusOK || !strings.Contains(string(answer.body), "The existing request was reused.") {
						t.Fatalf("form replay that delivered the invitations: %d %s", answer.status, answer.body)
					}
					return true
				}
				return d.request(id)["state"] == "sent" && d.mailsWith(d.avery, "Sign here:") == 1
			})
			if entry == "contract" {
				sub := d.docuseal().Last().ID
				d.hook(d.docuseal().Sign(sub, "Client", d.clock.Now()))
				if got := d.contractCallID("create", key, coretest.Staff, d.matter, createInput); !reflect.DeepEqual(got, firstCreate) {
					t.Fatalf("replay after completion = %+v, first response = %+v", got, firstCreate)
				}
				if got := d.contractCallID("status", "synthetic-status-"+randHex(), coretest.Staff, d.matter,
					map[string]any{"signature_request_id": id}); got["result"].(map[string]any)["status"] != "completed" {
					t.Fatalf("status after completion = %+v", got)
				}
			}
			if d.count(`SELECT count(*) FROM document_requests WHERE title = 'Original'`) != 1 ||
				d.count(`SELECT count(*) FROM document_requests`) != 1 || len(d.docuseal().CallsTo(http.MethodPost, docuSealPDFCreate)) != 1 {
				t.Fatal("retry created another request or changed the first one")
			}
		})
	}
}

func TestCoreDocSigDispatchReplaysPublishedUpload(t *testing.T) {
	var lost atomic.Bool
	d := newDocEnv(t, docOpts{edition: "pro", afterCoreCall: func(r *http.Request, res *http.Response) error {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/files" && res.StatusCode < 300 && lost.CompareAndSwap(false, true) {
			return errors.New("synthetic lost publication response")
		}
		return nil
	}})
	body := d.requestBody()
	body["signers"] = []map[string]any{{"contact_id": d.avery, "deliver_by": []string{"portal"}}}
	token := d.ctxFor(coretest.Staff)
	first := d.postRequest(token, "synthetic-"+randHex(), requestJSON(t, body))
	if !lost.Load() || first.status != http.StatusServiceUnavailable {
		t.Fatalf("send after Core published: %d %s", first.status, first.body)
	}
	id := first.str(t, "request_id")
	waitRequestCondition(t, "the portal PDF to be attached", func() bool {
		return d.request(id)["sent_file_id"] != nil
	})
	pubs := d.tr.of(http.MethodPost, "/api/v1/files")
	if len(pubs) != 2 || len(d.tr.of(http.MethodPost, "/api/v1/file-uploads")) != 2 || len(d.files(d.matter)) != 2 {
		t.Fatalf("want one new upload, two publish attempts and one portal copy, got %d upload calls, %d publish calls, %d matter files",
			len(d.tr.of(http.MethodPost, "/api/v1/file-uploads")), len(pubs), len(d.files(d.matter)))
	}
	if pubs[0].Header.Get(coretest.ContextHeader) != token || pubs[1].Header.Get(coretest.ContextHeader) != token ||
		pubs[0].Header.Get("Idempotency-Key") != pubs[1].Header.Get("Idempotency-Key") {
		t.Fatalf("publication retry used a different authorization or key")
	}
}

func TestCoreDocSigDispatchUsesOriginalSenderAfterMatterDenial(t *testing.T) {
	var lost, allowLookup, denySender, denied, lookedUp atomic.Bool
	d := newDocEnv(t, docOpts{edition: "pro", afterDocuSealCall: func(r *http.Request, res *http.Response) error {
		if r.URL.Path == docuSealPDFCreate && r.Method == http.MethodPost && lost.CompareAndSwap(false, true) {
			return errors.New("synthetic lost create response")
		}
		if r.URL.Path == "/api/submitters" {
			if allowLookup.Load() {
				lookedUp.Store(true)
			} else {
				emptyDispatchLookup(res)
			}
		}
		return nil
	}, afterCoreCall: func(r *http.Request, res *http.Response) error {
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/matters/") && denySender.Load() {
			_ = res.Body.Close()
			res.StatusCode = http.StatusForbidden
			res.Body = io.NopCloser(strings.NewReader(`{"code":"forbidden","message":"synthetic matter access denial"}`))
			denied.Store(true)
		}
		return nil
	}})
	matter, _ := d.c.Matter("Estate of Quist", "", nil)
	d.c.Attorney.Must(http.StatusCreated, http.MethodPost, "/api/v1/matter-parties", map[string]any{
		"matter_id": matter, "contact_id": d.avery, "role": "client", "primary": true})
	file := d.upload(d.c.Attorney, matter, "Quist.pdf", "application/pdf", []byte(sigPDF))
	body := map[string]any{"matter_id": matter, "file_id": file, "title": "Quist send",
		"signers": []map[string]any{{"contact_id": d.avery, "deliver_by": []string{"portal"}}},
		"fields":  []map[string]any{placed("s1", "signature", 1, 0.1, 0.8)}}
	token := d.ctxFor(coretest.Attorney)
	first := d.postRequest(token, "synthetic-"+randHex(), requestJSON(t, body))
	if first.status != http.StatusBadGateway || !lost.Load() {
		t.Fatalf("send with lost response: %d %s", first.status, first.body)
	}
	id := first.str(t, "request_id")
	denySender.Store(true)
	allowLookup.Store(true)
	waitRequestCondition(t, "background recovery to find the submission", lookedUp.Load)
	if denied.Load() || len(d.tr.of(http.MethodPost, "/api/v1/files")) != 0 {
		t.Fatal("background recovery used the original viewer context")
	}
	if d.count(`SELECT count(*) FROM information_schema.columns WHERE table_name = 'document_requests' AND column_name = 'sender_context_sealed'`) != 0 {
		t.Fatal("the request schema still stores viewer context")
	}
	if r := d.api(http.MethodGet, "/api/requests/"+id, coretest.Attorney, nil); r.status != http.StatusNotFound || !denied.Load() {
		t.Fatalf("sender denied by matter access check: %d %s", r.status, r.body)
	}
	if d.count(`SELECT count(*) FROM document_requests WHERE id = $1 AND dispatch_pending`, id) != 1 || d.docuseal().Last().Archived {
		t.Fatal("missing authorization settled the submission")
	}
	denySender.Store(false)
	waitRequestCondition(t, "the sender to resume the dispatch", func() bool {
		r := d.api(http.MethodGet, "/api/requests/"+id, coretest.Attorney, nil)
		return r.status == http.StatusOK && r.str(t, "state") == "sent" && r.str(t, "sent_file_id") != ""
	})
	pubs := d.tr.of(http.MethodPost, "/api/v1/files")
	if len(pubs) != 1 || pubs[0].Header.Get(coretest.ContextHeader) == "" || d.docuseal().Last().Archived {
		t.Fatal("recovery used a different viewer or archived the submission")
	}
}

func TestCoreDocSigDispatchChecksAgainAfterEmptyLookup(t *testing.T) {
	var lookups atomic.Int32
	var allowLookup atomic.Bool
	d := newDocEnv(t, docOpts{edition: "pro", afterDocuSealCall: func(r *http.Request, res *http.Response) error {
		if r.URL.Path == docuSealPDFCreate && r.Method == http.MethodPost {
			return errors.New("synthetic lost create response")
		}
		if r.URL.Path == "/api/submitters" {
			lookups.Add(1)
			if !allowLookup.Load() {
				emptyDispatchLookup(res)
			}
		}
		return nil
	}})
	first := d.postRequest(d.ctxFor(coretest.Staff), "", requestJSON(t, d.requestBody()))
	if first.status != http.StatusBadGateway {
		t.Fatalf("send with lost response: %d %s", first.status, first.body)
	}
	id := first.str(t, "request_id")
	waitRequestCondition(t, "two background lookups", func() bool { return lookups.Load() >= 2 })
	if d.count(`SELECT count(*) FROM document_requests WHERE id = $1 AND dispatch_pending`, id) != 1 {
		t.Fatal("empty lookup settled the request")
	}
	allowLookup.Store(true)
	submission := d.docuseal().Last().ID
	waitRequestCondition(t, "background recovery to save the submission ID", func() bool {
		return d.text(`SELECT docuseal_submission_id FROM document_requests WHERE id = $1`, id) == submission
	})
	waitRequestCondition(t, "the sender to resume the first invitation", func() bool {
		return d.request(id)["state"] == "sent" && d.mailsWith(d.avery, "Sign here:") == 1
	})
	if len(d.docuseal().CallsTo(http.MethodPost, docuSealPDFCreate)) != 1 {
		t.Fatal("recovery issued another create")
	}
}

func TestCoreDocSigDispatchFindsSubmissionWhileReloadingSource(t *testing.T) {
	var lost, visible atomic.Bool
	d := newDocEnv(t, docOpts{edition: "pro",
		afterDocuSealCall: func(r *http.Request, res *http.Response) error {
			if r.Method == http.MethodPost && r.URL.Path == docuSealPDFCreate && lost.CompareAndSwap(false, true) {
				return errors.New("synthetic lost create response")
			}
			if r.URL.Path == "/api/submitters" && !visible.Load() {
				emptyDispatchLookup(res)
			}
			return nil
		},
		afterCoreCall: func(r *http.Request, _ *http.Response) error {
			if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/download") && lost.Load() {
				visible.Store(true)
			}
			return nil
		},
	})
	token, key := d.ctxFor(coretest.Staff), "synthetic-late-lookup-"+randHex()
	raw := requestJSON(t, d.requestBody())
	first := d.postRequest(token, key, raw)
	if first.status != http.StatusBadGateway || !lost.Load() {
		t.Fatalf("send with lost response: %d %s", first.status, first.body)
	}
	id, sub := first.str(t, "request_id"), d.docuseal().Last().ID
	waitRequestCondition(t, "the sender to adopt the submission that appeared after the first lookup", func() bool {
		r := d.postRequest(token, key, raw)
		return r.status == http.StatusCreated && r.str(t, "state") == "sent"
	})
	if !visible.Load() || len(d.docuseal().CallsTo(http.MethodPost, docuSealPDFCreate)) != 1 ||
		d.text(`SELECT docuseal_submission_id FROM document_requests WHERE id = $1`, id) != sub {
		t.Fatal("recovery posted again after the existing submission became visible")
	}
}

func TestCoreDocSigDispatchAdoptsExpiredSubmission(t *testing.T) {
	var allowLookup atomic.Bool
	d := newDocEnv(t, docOpts{edition: "pro", afterDocuSealCall: func(r *http.Request, res *http.Response) error {
		if r.URL.Path == docuSealPDFCreate && r.Method == http.MethodPost {
			return errors.New("synthetic lost create response")
		}
		if r.URL.Path == "/api/submitters" && !allowLookup.Load() {
			emptyDispatchLookup(res)
		}
		return nil
	}})
	body := d.requestBody()
	body["signers"] = []map[string]any{{"contact_id": d.avery, "deliver_by": []string{"email", "portal"}}}
	first := d.postRequest(d.ctxFor(coretest.Staff), "", requestJSON(t, body))
	if first.status != http.StatusBadGateway {
		t.Fatalf("send with lost response: %d %s", first.status, first.body)
	}
	id := first.str(t, "request_id")
	sub := d.docuseal().Last().ID
	d.hook(d.docuseal().Expire(sub, d.clock.Now()))
	allowLookup.Store(true)
	waitRequestCondition(t, "recovery to settle the expired submission", func() bool {
		return d.text(`SELECT state FROM document_requests WHERE id = $1`, id) == "expired"
	})
	if d.text(`SELECT docuseal_submission_id FROM document_requests WHERE id = $1`, id) != sub ||
		d.count(`SELECT count(*) FROM signers WHERE request_id = $1 AND status = 'stopped'`, id) != 1 ||
		len(d.tr.of(http.MethodPost, "/api/v1/mail/messages")) != 0 || len(d.tr.of(http.MethodPost, "/api/v1/files")) != 0 {
		t.Fatal("expired submission lost its ID or produced a signing invitation")
	}
}

func emptyDispatchLookup(res *http.Response) {
	_ = res.Body.Close()
	res.Body = io.NopCloser(strings.NewReader(`{"data":[]}`))
}

func TestCoreDocSigDispatchSavesArchiveIntentFirst(t *testing.T) {
	ctx := requestTestContext(t)
	var allowIntent, attempted, lostArchive atomic.Bool
	d := newDocEnv(t, docOpts{edition: "pro", wrapDB: func(db *sql.DB) *sql.DB {
		return withRequestDBFault(t, ctx, db, requestDBFault{beforeStatement: func(query string) error {
			if strings.Contains(query, "SET archive_reason") && !allowIntent.Load() {
				attempted.Store(true)
				return errors.New("synthetic archive intent write failure")
			}
			return nil
		}})
	}, afterDocuSealCall: func(r *http.Request, res *http.Response) error {
		if r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/submissions/") &&
			res.StatusCode < 300 && lostArchive.CompareAndSwap(false, true) {
			return errors.New("synthetic lost archive response")
		}
		return nil
	}})
	defer allowIntent.Store(true)
	body := d.requestBody()
	body["signers"] = []map[string]any{{"contact_id": d.avery, "deliver_by": []string{"portal"}}}
	d.tr.rejectNext(http.MethodPost, "/api/v1/files")
	first := d.postRequest(d.ctxFor(coretest.Staff), "synthetic-"+randHex(), requestJSON(t, body))
	if !attempted.Load() || first.status != http.StatusServiceUnavailable {
		t.Fatalf("send with archive intent write blocked: %d %s", first.status, first.body)
	}
	id := first.str(t, "request_id")
	sub := d.docuseal().Last().ID
	if d.count(`SELECT count(*) FROM document_requests WHERE id = $1 AND dispatch_pending`, id) != 1 ||
		len(d.docuseal().CallsTo(http.MethodDelete, "/api/submissions/"+sub)) != 0 {
		t.Fatal("attempted to archive without durable intent")
	}
	allowIntent.Store(true)
	waitRequestCondition(t, "saved intent to be used to archive", func() bool {
		return d.count(`SELECT count(*) FROM document_requests WHERE id = $1 AND state = 'error' AND NOT dispatch_pending`, id) == 1
	})
	if !lostArchive.Load() || !d.docuseal().Last().Archived || len(d.docuseal().CallsTo(http.MethodDelete, "/api/submissions/"+sub)) != 1 {
		t.Fatal("saved intent did not archive the original submission once")
	}
}

func TestCoreDocSigDispatchRecoversInvitationAndReminder(t *testing.T) {
	ctx := requestTestContext(t)
	var allowSchedule, allowReplay, lost atomic.Bool
	d := newDocEnv(t, docOpts{edition: "pro", wrapDB: func(db *sql.DB) *sql.DB {
		return withRequestDBFault(t, ctx, db, requestDBFault{beforeStatement: func(query string) error {
			if strings.Contains(query, "INSERT INTO reminder_schedule") && !allowSchedule.Load() {
				return errors.New("synthetic scheduling write failure")
			}
			if strings.HasPrefix(query, "INSERT INTO signer_deliveries") && lost.Load() && !allowReplay.Load() {
				return errors.New("synthetic invitation receipt write failure")
			}
			return nil
		}})
	}, afterCoreCall: func(r *http.Request, res *http.Response) error {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/mail/messages" && res.StatusCode < 300 && lost.CompareAndSwap(false, true) {
			return errors.New("synthetic lost invitation response")
		}
		return nil
	}})
	body := d.requestBody()
	body["reminders"] = map[string]int{"every_days": 2, "max": 3}
	first := d.postRequest(d.ctxFor(coretest.Staff), "synthetic-"+randHex(), requestJSON(t, body))
	if first.status != http.StatusServiceUnavailable {
		t.Fatalf("send after scheduling write failed: %d %s", first.status, first.body)
	}
	id := first.str(t, "request_id")
	if d.count(`SELECT count(*) FROM signers WHERE request_id = $1 AND status = 'waiting'`, id) != 1 ||
		d.count(`SELECT count(*) FROM signer_invitations WHERE request_id = $1`, id) != 0 ||
		len(d.tr.of(http.MethodPost, "/api/v1/mail/messages")) != 0 {
		t.Fatal("the signer advanced when the schedule could not be saved")
	}
	allowSchedule.Store(true)
	waitRequestCondition(t, "initial invitation to reach Core", func() bool {
		d.request(id)
		return lost.Load()
	})
	if d.count(`SELECT count(*) FROM signer_invitations WHERE request_id = $1`, id) != 1 ||
		d.count(`SELECT count(*) FROM reminder_schedule WHERE request_id = $1 AND every_days = 2 AND max_count = 3`, id) != 1 ||
		d.count(`SELECT count(*) FROM signers WHERE request_id = $1 AND status = 'sent'`, id) != 1 {
		t.Fatal("the signer transition did not save its invitation and reminder")
	}
	allowReplay.Store(true)
	waitRequestCondition(t, "invitation receipt to settle", func() bool {
		d.request(id)
		return d.count(`SELECT count(*) FROM signer_invitations WHERE request_id = $1`, id) == 0
	})
	calls := d.tr.of(http.MethodPost, "/api/v1/mail/messages")
	if n := d.mailsWith(d.avery, "Sign here:"); n != 1 || len(calls) < 2 {
		t.Fatalf("wanted one invitation and at least one retry, got %d mails and %d calls", n, len(calls))
	}
	for _, call := range calls {
		if key := call.Header.Get("Idempotency-Key"); key == "" || key != calls[0].Header.Get("Idempotency-Key") {
			t.Fatal("invitation retry changed the Core idempotency key")
		}
	}
}

func TestCoreDocSigDispatchTimelineReplay(t *testing.T) {
	for _, mode := range []string{"lost response", "rejected event"} {
		t.Run(mode, func(t *testing.T) {
			var lost atomic.Bool
			d := newDocEnv(t, docOpts{edition: "pro", afterCoreCall: func(r *http.Request, res *http.Response) error {
				if mode == "lost response" && r.Method == http.MethodPost && r.URL.Path == "/api/v1/events" &&
					res.StatusCode < 300 && lost.CompareAndSwap(false, true) {
					return errors.New("synthetic lost timeline response")
				}
				return nil
			}})
			if mode == "rejected event" {
				d.tr.rejectNext(http.MethodPost, "/api/v1/events")
			}
			token := d.ctxFor(coretest.Staff)
			first := d.postRequest(token, "synthetic-"+randHex(), requestJSON(t, d.requestBody()))
			if (mode == "lost response" && !lost.Load()) || first.status != http.StatusServiceUnavailable {
				t.Fatalf("send with an unconfirmed timeline event: %d %s", first.status, first.body)
			}
			id := first.str(t, "request_id")
			if d.count(`SELECT count(*) FROM document_requests WHERE id = $1 AND state = 'sent' AND sent_event_pending`, id) != 1 ||
				d.count(`SELECT count(*) FROM document_request_dispatches WHERE request_id = $1`, id) != 0 ||
				d.mailsWith(d.avery, "Sign here:") != 1 {
				t.Fatal("the timeline write blocked invitation delivery")
			}
			waitRequestCondition(t, "the sender to replay the timeline event", func() bool {
				d.request(id)
				return d.count(`SELECT count(*) FROM document_requests WHERE id = $1 AND sent_event_pending`, id) == 0
			})
			calls := d.tr.of(http.MethodPost, "/api/v1/events")
			if len(calls) != 2 || calls[0].Header.Get("Idempotency-Key") == "" ||
				calls[0].Header.Get("Idempotency-Key") != calls[1].Header.Get("Idempotency-Key") ||
				calls[0].Header.Get(coretest.ContextHeader) != token || calls[1].Header.Get(coretest.ContextHeader) == "" {
				t.Fatal("timeline replay did not preserve the sender and key")
			}
			n := 0
			for _, event := range d.timeline(d.matter) {
				if event["action"] == "signature.sent" {
					n++
				}
			}
			if n != 1 || d.mailsWith(d.avery, "Sign here:") != 1 {
				t.Fatalf("recovery wrote %d sent events and delivered %d invitations", n, d.mailsWith(d.avery, "Sign here:"))
			}
		})
	}
}

func TestCoreDocSigDispatchRecoversLaterSigningTurn(t *testing.T) {
	ctx := requestTestContext(t)
	var blocked atomic.Bool
	d := newDocEnv(t, docOpts{edition: "pro", wrapDB: func(db *sql.DB) *sql.DB {
		return withRequestDBFault(t, ctx, db, requestDBFault{beforeStatement: func(query string) error {
			if strings.Contains(query, "INSERT INTO reminder_schedule") && blocked.Load() {
				return errors.New("synthetic scheduling write failure during next turn")
			}
			return nil
		}})
	}})
	body := d.requestBody()
	body["order"] = "in_order"
	body["reminders"] = map[string]int{"every_days": 2, "max": 3}
	body["signers"] = []map[string]any{{"role": "Client", "contact_id": d.avery, "order": 1},
		{"role": "Other", "contact_id": d.taylor, "order": 2}}
	body["fields"] = []map[string]any{placed("s1", "signature", 1, 0.1, 0.7), placed("s2", "signature", 1, 0.1, 0.8)}
	g := d.sendDoc(body)
	id := jsonStr(t, g, "id")
	if d.count(`SELECT count(*) FROM document_request_dispatches WHERE request_id = $1`, id) != 0 {
		t.Fatal("initial dispatch was still in progress")
	}
	blocked.Store(true)
	d.hook(d.docuseal().Sign(d.docuseal().Last().ID, "Client", d.clock.Now()))
	if d.text(`SELECT status FROM signers WHERE request_id = $1 AND role_label = 'Other'`, id) != "waiting" ||
		d.mailsWith(d.taylor, "Sign here:") != 0 {
		t.Fatal("second signer advanced without a saved schedule")
	}
	blocked.Store(false)
	waitRequestCondition(t, "second signer invitation to be delivered", func() bool {
		return d.count(`SELECT count(*) FROM signer_deliveries WHERE request_id = $1 AND signer_id = (
			SELECT id FROM signers WHERE request_id = $1 AND role_label = 'Other') AND purpose = 'link' AND status = 'sent'`, id) == 1
	})
	if d.mailsWith(d.taylor, "Sign here:") != 1 || d.count(`SELECT count(*) FROM reminder_schedule WHERE request_id = $1`, id) != 2 {
		t.Fatal("recovery did not deliver one invitation and save the second schedule")
	}
}

func TestCoreDocSigDispatchResendsLaterInvitation(t *testing.T) {
	for _, mode := range []string{"forbidden", "lost reply"} {
		t.Run(mode, func(t *testing.T) {
			var lost atomic.Bool
			d := newDocEnv(t, docOpts{edition: "pro", texting: true, afterCoreCall: func(r *http.Request, res *http.Response) error {
				if mode == "lost reply" && r.Method == http.MethodPost && r.URL.Path == "/api/v1/mail/messages" &&
					r.Header.Get(coretest.ContextHeader) == "" && res.StatusCode == http.StatusOK && lost.CompareAndSwap(false, true) {
					return errors.New("synthetic lost service email reply")
				}
				return nil
			}})
			d.portalAccess(d.taylor)
			body := d.requestBody()
			body["order"] = "in_order"
			body["signers"] = []map[string]any{{"role": "Client", "contact_id": d.avery, "order": 1},
				{"role": "Other", "contact_id": d.taylor, "order": 2, "deliver_by": []string{"email", "text"}}}
			body["fields"] = []map[string]any{placed("s1", "signature", 1, 0.1, 0.7), placed("s2", "signature", 1, 0.1, 0.8)}
			g := d.sendDoc(body)
			id := jsonStr(t, g, "id")
			signer := d.text(`SELECT id FROM signers WHERE request_id = $1 AND role_label = 'Other'`, id)
			// Exercise staff recovery without the background worker taking the retry.
			d.server().CloseRequestClaims()
			if mode == "forbidden" {
				d.setHold(func(r *http.Request) {
					if r.Method == http.MethodPost && r.URL.Path == "/api/v1/mail/messages" && r.Header.Get(coretest.ContextHeader) == "" {
						d.tr.mu.Lock()
						d.tr.rules = append(d.tr.rules, &failRule{method: r.Method, path: r.URL.Path, n: 1, status: http.StatusForbidden})
						d.tr.mu.Unlock()
					}
				})
			}
			d.hook(d.docuseal().Sign(d.docuseal().Last().ID, "Client", d.clock.Now()))
			pending := d.count(`SELECT count(*) FROM signer_invitations WHERE signer_id = $1`, signer)
			failedMail := d.count(`SELECT count(*) FROM signer_deliveries WHERE signer_id = $1 AND purpose = 'link' AND channel = 'email' AND status = 'failed'`, signer)
			if mode == "forbidden" && (pending != 0 || failedMail != 1) {
				t.Fatalf("refused email left %d invitations and %d failed receipts", pending, failedMail)
			}
			if mode == "lost reply" && (!lost.Load() || pending != 1 || failedMail != 0) {
				t.Fatalf("lost reply left %d invitations and %d failed receipts", pending, failedMail)
			}
			if d.sent(signer, "text", "link") != 1 {
				t.Fatal("the text receipt was not saved")
			}
			path := "/api/requests/" + id + "/signers/" + signer + "/resend"
			if r := d.api(http.MethodPost, path, coretest.Staff, nil); r.status != http.StatusOK {
				t.Fatalf("resend: %d %s", r.status, r.body)
			}
			purpose := "resend"
			if mode == "lost reply" {
				purpose = "link"
				if len(d.textsTo(d.taylor)) != 1 || d.mailsWith(d.taylor, "review and sign it") != 1 {
					t.Fatal("resuming the pending invitation delivered a duplicate email or text")
				}
			}
			if d.sent(signer, "email", purpose) != 1 || d.count(`SELECT count(*) FROM signer_invitations WHERE signer_id = $1`, signer) != 0 {
				t.Fatal("staff did not deliver the email and settle the invitation")
			}
		})
	}
}

func TestCoreDocSigDispatchUnkeyedSavedID(t *testing.T) {
	ctx := requestTestContext(t)
	var allowOutcome atomic.Bool
	d := newDocEnv(t, docOpts{edition: "pro", wrapDB: func(db *sql.DB) *sql.DB {
		return withRequestDBFault(t, ctx, db, requestDBFault{beforeStatement: func(query string) error {
			if strings.HasPrefix(query, "UPDATE document_request_dispatches SET sent_outcome") && !allowOutcome.Load() {
				return errors.New("synthetic send outcome write failure")
			}
			return nil
		}})
	}})
	defer allowOutcome.Store(true)
	first := d.postRequest(d.ctxFor(coretest.Staff), "", requestJSON(t, d.requestBody()))
	if first.status != http.StatusServiceUnavailable || first.str(t, "code") != "request_claim_uncertain" {
		t.Fatalf("send after request commit and failed outcome write: %d %s", first.status, first.body)
	}
	id := first.str(t, "request_id")
	message := first.str(t, "message")
	if id == "" || id != d.text(`SELECT id FROM document_requests`) ||
		!strings.Contains(message, "Check the status") || strings.Contains(message, "key") {
		t.Fatalf("saved unkeyed send returned %s", first.body)
	}
	allowOutcome.Store(true)
	waitRequestCondition(t, "the saved request to settle", func() bool {
		return d.text(`SELECT state FROM document_requests WHERE id = $1`, id) == "sent"
	})
	if len(d.docuseal().CallsTo(http.MethodPost, docuSealPDFCreate)) != 1 {
		t.Fatal("unkeyed request created a second submission")
	}
}

func waitRequestCondition(t *testing.T, milestone string, ready func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(requestTestContext(t), 10*time.Second)
	defer cancel()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for !ready() {
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatalf("waiting for %s: %v", milestone, ctx.Err())
		}
	}
}

func TestCoreDocSigDispatchStartAcknowledgment(t *testing.T) {
	ctx := requestTestContext(t)
	var loseStart, blockCreate atomic.Bool
	d := newDocEnv(t, docOpts{edition: "pro",
		wrapDB: func(db *sql.DB) *sql.DB {
			return withRequestDBFault(t, ctx, db, requestDBFault{afterExec: func(q string) error {
				if strings.HasPrefix(q, "UPDATE document_request_dispatches SET started = true") && loseStart.Swap(false) {
					return errors.New("synthetic lost dispatch start acknowledgment")
				}
				return nil
			}})
		},
		lockConnector: func(db *sql.DB) driver.Connector {
			return requestFaults(t, ctx, db, requestDBFault{beforeStatement: func(q string) error {
				if strings.Contains(q, "SET create_attempted = true") && blockCreate.Load() {
					return errors.New("synthetic interruption between dispatch start and POST")
				}
				return nil
			}})
		},
	})
	body := d.requestBody()
	raw := requestJSON(t, body)
	token := d.ctxFor(coretest.Staff)
	loseStart.Store(true)
	first := d.postRequest(token, "synthetic-lost-start-"+randHex(), raw)
	if loseStart.Load() || first.status != http.StatusCreated || first.str(t, "state") != "sent" ||
		len(d.docuseal().Submissions()) != 1 {
		t.Fatalf("send after the lost start reply: %d %s", first.status, first.body)
	}

	for _, action := range []string{"resume", "void"} {
		t.Run(action, func(t *testing.T) {
			blockCreate.Store(true)
			key := "synthetic-started-" + randHex()
			first := d.postRequest(token, key, raw)
			if first.status != http.StatusServiceUnavailable {
				t.Fatalf("interrupted send: %d %s", first.status, first.body)
			}
			id := first.str(t, "request_id")
			waitRequestCondition(t, "DocuSeal to confirm the submission is absent", func() bool {
				return d.count(`SELECT count(*) FROM document_requests WHERE id = $1 AND state = 'error' AND dispatch_pending AND dispatch_unconfirmed`, id) == 1
			})
			if d.count(`SELECT count(*) FROM document_request_dispatches WHERE request_id = $1 AND started AND NOT create_attempted AND create_options IS NOT NULL`, id) != 1 {
				t.Fatal("the saved dispatch lost its original POST")
			}
			before := len(d.docuseal().Submissions())
			blockCreate.Store(false)
			if action == "void" {
				waitRequestCondition(t, "staff to void the pending send", func() bool {
					r := d.api(http.MethodPost, "/api/requests/"+id+"/void", coretest.Staff, map[string]string{"reason": "Send cancelled"})
					return r.status == http.StatusOK && r.str(t, "state") == "voided"
				})
				if len(d.docuseal().Submissions()) != before {
					t.Fatal("voiding the pending send posted a new submission")
				}
				return
			}
			if _, err := d.mdb.Exec(`UPDATE document_requests SET title = 'Changed local title' WHERE id = $1`, id); err != nil {
				t.Fatal(err)
			}
			file := body["file_id"].(string)
			version := d.text(`SELECT file_version_id FROM document_requests WHERE id = $1`, id)
			var options map[string]any
			rawOptions := d.text(`SELECT create_options FROM document_request_dispatches WHERE request_id = $1`, id)
			if err := json.Unmarshal([]byte(rawOptions), &options); err != nil || len(options) != 4 ||
				options["pdf_file_id"] != file || options["pdf_version_id"] != version || options["pdf_name"] != body["title"] || options["fields"] == nil {
				t.Fatalf("saved PDF options: %s (%v)", rawOptions, err)
			}
			upload := d.stageFile(d.c.Staff, d.matter, "Letter.pdf", "application/pdf", []byte(sigPDF+"\n"))
			d.c.Staff.Must(http.StatusCreated, http.MethodPost, "/api/v1/files/"+file+"/versions", map[string]string{"upload_id": upload})
			waitRequestCondition(t, "the sender to retry the saved POST", func() bool {
				r := d.postRequest(token, key, raw)
				return r.status == http.StatusCreated && r.str(t, "id") == id && r.str(t, "state") == "sent"
			})
			last := d.docuseal().Last()
			if len(d.docuseal().Submissions()) != before+1 || last.Name != body["title"] || string(last.File) != sigPDF ||
				last.Submitters[0].ExternalID != modID+":"+id {
				t.Fatalf("recovery posted a different document: %+v", last)
			}
		})
	}
}

func TestCoreDocSigDispatchReconcilesEarlySigners(t *testing.T) {
	for _, outcome := range []string{"partially_signed", "declined", "executed"} {
		t.Run(outcome, func(t *testing.T) {
			var allowLookup, lostPublication atomic.Bool
			d := newDocEnv(t, docOpts{edition: "pro", afterCoreCall: func(r *http.Request, res *http.Response) error {
				if outcome == "executed" && r.Method == http.MethodPost && r.URL.Path == "/api/v1/files" &&
					res.StatusCode == http.StatusCreated && lostPublication.CompareAndSwap(false, true) {
					return errors.New("synthetic lost executed publication response")
				}
				return nil
			}, afterDocuSealCall: func(r *http.Request, res *http.Response) error {
				if r.URL.Path == docuSealPDFCreate && r.Method == http.MethodPost {
					return errors.New("synthetic lost create response")
				}
				if r.URL.Path == "/api/submitters" && !allowLookup.Load() {
					emptyDispatchLookup(res)
				}
				return nil
			}})
			body := d.requestBody()
			switch outcome {
			case "partially_signed":
				body["order"] = "in_order"
				body["signers"] = []map[string]any{{"role": "Client", "contact_id": d.avery, "order": 1},
					{"role": "Other", "contact_id": d.taylor, "order": 2}}
				body["fields"] = []map[string]any{placed("s1", "signature", 1, 0.1, 0.7), placed("s2", "signature", 1, 0.1, 0.8)}
			case "executed":
				body["signers"] = []map[string]any{{"contact_id": d.avery, "deliver_by": []string{"email", "portal"}}}
			}
			first := d.postRequest(d.ctxFor(coretest.Staff), "", requestJSON(t, body))
			if first.status != http.StatusBadGateway {
				t.Fatalf("lost send reply: %d %s", first.status, first.body)
			}
			id, sub := first.str(t, "request_id"), d.docuseal().Last().ID
			at := d.clock.Now()
			if outcome == "declined" {
				d.hook(d.docuseal().Decline(sub, "Client", at))
			} else {
				d.hook(d.docuseal().Sign(sub, "Client", at))
			}
			if d.count(`SELECT count(*) FROM document_requests WHERE id = $1 AND docuseal_submission_id IS NULL`, id) != 1 {
				t.Fatal("the webhook arrived after the submission was linked")
			}
			allowLookup.Store(true)
			if outcome == "executed" {
				waitRequestCondition(t, "Core to publish the executed copy before losing the response", lostPublication.Load)
				d.sweep()
			}
			waitRequestCondition(t, "the recovered submission to reach "+outcome, func() bool {
				if outcome == "partially_signed" {
					return d.request(id)["status"] == outcome && d.mailsWith(d.taylor, "Sign here:") == 1
				}
				return d.text(`SELECT state FROM document_requests WHERE id = $1`, id) == outcome
			})
			if d.mailsWith(d.avery, "Sign here:") != 0 || len(d.docuseal().Submissions()) != 1 {
				t.Fatal("recovery sent an invitation to the finished signer or made another submission")
			}
			switch outcome {
			case "partially_signed":
				if got := signer(t, d.request(id), "Client")["signed_at"]; got != at.UTC().Format(time.RFC3339) {
					t.Fatalf("recovered signing time = %s, want %s", got, at)
				}
			case "declined":
				if got := signer(t, d.request(id), "Client")["status"]; got != "declined" || len(d.tr.of(http.MethodPost, "/api/v1/mail/messages")) != 0 {
					t.Fatalf("declined request invited a signer or lost their decline: %v", got)
				}
			case "executed":
				g := d.request(id)
				f := d.c.Admin.Must(http.StatusOK, http.MethodGet, "/api/v1/files/"+jsonStr(t, g, "executed_file_id"), nil)
				if g["sent_file_id"] != nil || f.JSON["shared_with_client"] != true {
					t.Fatalf("executed copy was not shared independently of the unsigned copy: %+v, %+v", g, f.JSON)
				}
				var publications []coreCall
				for _, call := range d.tr.of(http.MethodPost, "/api/v1/files") {
					if call.Path == "/api/v1/files" {
						publications = append(publications, call)
					}
				}
				if files, uploads := len(d.files(d.matter)), len(d.tr.of(http.MethodPost, "/api/v1/file-uploads")); files != 3 || uploads != 4 ||
					len(publications) != 3 || publications[0].Header.Get("Idempotency-Key") != publications[1].Header.Get("Idempotency-Key") {
					t.Fatalf("publication retry produced %d matter files, %d upload calls and %d publication calls", files, uploads, len(publications))
				}
			}
		})
	}
}

func TestCoreDocSigContractAdoptsLegacyCreateAndChecksReplayAccess(t *testing.T) {
	var deny atomic.Bool
	d := newDocEnv(t, docOpts{edition: "pro", consumer: true, afterCoreCall: func(r *http.Request, res *http.Response) error {
		if deny.Load() && r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/matters/") {
			_ = res.Body.Close()
			res.StatusCode = http.StatusNotFound
			res.Body = io.NopCloser(strings.NewReader(`{"code":"not_found","message":"Matter not found"}`))
		}
		return nil
	}})
	file := d.upload(d.c.Staff, d.matter, "Tagged.pdf", "application/pdf", []byte(taggedPDF))
	in := map[string]any{"matter_id": d.matter, "file_id": file, "title": "Original",
		"signers": []map[string]any{{"role": "client", "contact_id": d.avery}}}
	rid := "synthetic-legacy-" + randHex()
	first := d.contractCallID("create", rid, coretest.Staff, d.matter, in)
	if first["ok"] != true {
		t.Fatalf("original create: %+v", first)
	}
	id := d.text(`SELECT id FROM document_requests WHERE consumer_module = $1 AND consumer_request_id = $2`, consumerID, rid)
	if _, err := d.mdb.Exec(`UPDATE contract_requests SET document_request_id = NULL, response = 'null'::jsonb, created_at = $2 WHERE request_id = $1`,
		rid, d.clock.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	replay := d.contractCallID("create", rid, coretest.Staff, d.matter, in)
	if !reflect.DeepEqual(first, replay) || len(d.docuseal().Submissions()) != 1 ||
		d.text(`SELECT document_request_id FROM contract_requests WHERE request_id = $1`, rid) != id {
		t.Fatalf("replay did not adopt the legacy request: %+v", replay)
	}
	deny.Store(true)
	for _, key := range []string{rid, "synthetic-new-denied-" + randHex()} {
		got := d.contractCallID("create", key, coretest.Staff, d.matter, in)
		if want := (map[string]any{"ok": false, "error": map[string]any{"code": "not_allowed", "message": "That matter isn't open to this user."}}); !reflect.DeepEqual(got, want) {
			t.Fatalf("matter access lost: %+v, want %+v", got, want)
		}
	}
}

func TestCoreDocSigContractRollsBackFailedAdoption(t *testing.T) {
	ctx := requestTestContext(t)
	var blockAdoption atomic.Bool
	d := newDocEnv(t, docOpts{edition: "pro", consumer: true, wrapDB: func(db *sql.DB) *sql.DB {
		return withRequestDBFault(t, ctx, db, requestDBFault{beforeStatement: func(q string) error {
			if blockAdoption.Load() && strings.HasPrefix(q, "UPDATE contract_requests") && strings.Contains(q, "consumer_request_id") {
				return errors.New("synthetic legacy adoption failure")
			}
			return nil
		}})
	}})
	file := d.upload(d.c.Staff, d.matter, "Tagged.pdf", "application/pdf", []byte(taggedPDF))
	in := map[string]any{"matter_id": d.matter, "file_id": file,
		"signers": []map[string]any{{"role": "client", "contact_id": d.avery}}}
	key := "synthetic-legacy-" + randHex()
	first := d.contractCallID("create", key, coretest.Staff, d.matter, in)
	if first["ok"] != true {
		t.Fatalf("create: %+v", first)
	}
	if _, err := d.mdb.Exec(`DELETE FROM contract_requests WHERE request_id = $1`, key); err != nil {
		t.Fatal(err)
	}
	blockAdoption.Store(true)
	got := d.contractCallID("create", key, coretest.Staff, d.matter, in)
	failure, _ := got["error"].(map[string]any)
	if got["ok"] != false || failure["code"] != "unavailable" ||
		d.count(`SELECT count(*) FROM contract_requests WHERE request_id = $1`, key) != 0 {
		t.Fatalf("failed adoption returned %+v or left a claim", got)
	}
	blockAdoption.Store(false)
	if got := d.contractCallID("create", key, coretest.Staff, d.matter, in); !reflect.DeepEqual(got, first) {
		t.Fatalf("replay after failed adoption = %+v, want %+v", got, first)
	}
	if d.count(`SELECT count(*) FROM document_requests`) != 1 || len(d.docuseal().CallsTo(http.MethodPost, docuSealPDFCreate)) != 1 {
		t.Fatal("recovery created another signing request or submission")
	}
}

func TestCoreDocSigDispatchSurvivesRefusedVoid(t *testing.T) {
	ctx := requestTestContext(t)
	var blockSchedule, watch atomic.Bool
	var sweeps atomic.Int32
	d := newDocEnv(t, docOpts{edition: "pro", failArchive: true, wrapDB: func(db *sql.DB) *sql.DB {
		return withRequestDBFault(t, ctx, db, requestDBFault{beforeStatement: func(q string) error {
			if strings.Contains(q, "INSERT INTO reminder_schedule") && blockSchedule.Load() {
				return errors.New("synthetic unavailable invitation schedule")
			}
			if watch.Load() && strings.HasPrefix(q, "SELECT EXISTS (SELECT 1 FROM document_request_dispatches") {
				sweeps.Add(1)
			}
			return nil
		}})
	}})
	blockSchedule.Store(true)
	token := d.ctxFor(coretest.Staff)
	first := d.postRequest(token, "", requestJSON(t, d.requestBody()))
	if first.status != http.StatusServiceUnavailable {
		t.Fatalf("send with unavailable invitation schedule: %d %s", first.status, first.body)
	}
	id := first.str(t, "request_id")
	entered, hold, release := requestGate(ctx)
	defer release()
	d.setHold(func(r *http.Request) {
		if r.Method == http.MethodDelete {
			hold()
		}
	})
	done := make(chan resp, 1)
	go func() {
		done <- d.send(http.MethodPost, d.modURL()+"/api/requests/"+id+"/void",
			map[string]string{coretest.ContextHeader: token, "Content-Type": "application/json"}, []byte(`{"reason":"Cancelled"}`))
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	watch.Store(true)
	waitRequestCondition(t, "dispatch recovery to run while DocuSeal decides the void", func() bool { return sweeps.Load() >= 2 })
	if d.count(`SELECT count(*) FROM document_request_dispatches WHERE request_id = $1`, id) != 1 {
		t.Fatal("recovery lost the pending invitations while the request was voiding")
	}
	release()
	select {
	case r := <-done:
		if r.status != http.StatusBadGateway || d.text(`SELECT state FROM document_requests WHERE id = $1`, id) != "sent" {
			t.Fatalf("refused void: %d %s", r.status, r.body)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	blockSchedule.Store(false)
	waitRequestCondition(t, "the original invitations to resume", func() bool {
		d.request(id)
		return d.mailsWith(d.avery, "Sign here:") == 1 &&
			d.count(`SELECT count(*) FROM document_request_dispatches WHERE request_id = $1`, id) == 0
	})
	if len(d.docuseal().Submissions()) != 1 {
		t.Fatal("recovery made another submission after the archive refusal")
	}
}

func TestCoreDocSigRemindersDuringVoid(t *testing.T) {
	for _, refuse := range []bool{true, false} {
		name := "archived"
		if refuse {
			name = "refused"
		}
		t.Run(name, func(t *testing.T) {
			ctx := requestTestContext(t)
			d := newDocEnv(t, docOpts{edition: "pro", failArchive: refuse})
			body := d.requestBody()
			body["reminders"] = map[string]int{"every_days": 1, "max": 2}
			id := jsonStr(t, d.sendDoc(body), "id")
			signer := d.text(`SELECT id FROM signers WHERE request_id = $1`, id)
			entered, hold, release := requestGate(ctx)
			defer release()
			d.setHold(func(r *http.Request) {
				if r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/submissions/") {
					hold()
				}
			})
			token := d.ctxFor(coretest.Staff)
			done := make(chan resp, 1)
			go func() {
				done <- d.send(http.MethodPost, d.modURL()+"/api/requests/"+id+"/void",
					map[string]string{coretest.ContextHeader: token, "Content-Type": "application/json"}, []byte(`{"reason":"Cancelled"}`))
			}()
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			d.clock.Advance(24 * time.Hour)
			d.sweep()
			if d.count(`SELECT count(*) FROM reminder_schedule WHERE signer_id = $1 AND stopped_at IS NULL AND sent_count = 0 AND next_at <= $2`,
				signer, d.clock.Now()) != 1 || d.sent(signer, "email", "reminder") != 0 {
				t.Fatal("the due reminder changed while the void was pending")
			}
			release()
			want := http.StatusOK
			if refuse {
				want = http.StatusBadGateway
			}
			select {
			case r := <-done:
				if r.status != want {
					t.Fatalf("void: %d %s, want %d", r.status, r.body, want)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			d.sweep()
			if refuse {
				if d.text(`SELECT state FROM document_requests WHERE id = $1`, id) != "sent" || d.sent(signer, "email", "reminder") != 1 {
					t.Fatal("the refused void did not leave the request open and its reminder due")
				}
			} else if d.text(`SELECT state FROM document_requests WHERE id = $1`, id) != "voided" || d.sent(signer, "email", "reminder") != 0 ||
				d.count(`SELECT count(*) FROM reminder_schedule WHERE signer_id = $1 AND stopped_at IS NOT NULL AND stop_reason = 'voided'`, signer) != 1 {
				t.Fatal("the successful void did not stop the reminder")
			}
		})
	}
}

func TestCoreDocSigDispatchVoidsLateSubmission(t *testing.T) {
	for _, mode := range []string{"open", "completed"} {
		t.Run(mode, func(t *testing.T) {
			completed := mode == "completed"
			var visible atomic.Bool
			d := newDocEnv(t, docOpts{edition: "pro", afterDocuSealCall: func(r *http.Request, res *http.Response) error {
				if r.Method == http.MethodPost && r.URL.Path == docuSealPDFCreate {
					return errors.New("synthetic lost create response")
				}
				if r.URL.Path == "/api/submitters" && !visible.Load() {
					emptyDispatchLookup(res)
				}
				return nil
			}})
			first := d.postRequest(d.ctxFor(coretest.Staff), "", requestJSON(t, d.requestBody()))
			if first.status != http.StatusBadGateway {
				t.Fatalf("lost send reply: %d %s", first.status, first.body)
			}
			id := first.str(t, "request_id")
			waitRequestCondition(t, "an empty lookup after the lost reply", func() bool {
				return d.count(`SELECT count(*) FROM document_requests WHERE id = $1 AND state = 'error' AND dispatch_pending AND dispatch_unconfirmed`, id) == 1
			})
			waitRequestCondition(t, "staff to void the missing submission", func() bool {
				r := d.api(http.MethodPost, "/api/requests/"+id+"/void", coretest.Staff, map[string]string{"reason": "Cancelled"})
				return r.status == http.StatusOK && r.str(t, "state") == "voided"
			})
			submission := d.docuseal().Last().ID
			if completed {
				d.docuseal().Sign(submission, "Client", d.clock.Now())
			}
			visible.Store(true)
			if completed {
				waitRequestCondition(t, "recovery to file the completed submission", func() bool {
					return d.count(`SELECT count(*) FROM document_requests WHERE id = $1 AND state = 'executed' AND executed_file_id IS NOT NULL`, id) == 1
				})
				if d.docuseal().Last().Archived || d.mailsWith(d.avery, "Sign here:") != 0 ||
					d.count(`SELECT count(*) FROM signers WHERE request_id = $1 AND status = 'signed'`, id) != 1 {
					t.Fatal("recovery archived the completed submission or invited a finished signer")
				}
				return
			}
			waitRequestCondition(t, "recovery to archive the late submission", func() bool {
				return d.docuseal().Last().Archived && d.count(`SELECT count(*) FROM document_request_dispatches WHERE request_id = $1`, id) == 0
			})
			if len(d.docuseal().Submissions()) != 1 || d.mailsWith(d.avery, "Sign here:") != 0 ||
				d.text(`SELECT state FROM document_requests WHERE id = $1`, id) != "voided" {
				t.Fatal("late submission revived the voided request or sent an invitation")
			}
		})
	}
}

func TestCoreDocSigDispatchCreateMarkerAcknowledgment(t *testing.T) {
	for _, mode := range []string{"reread under lock", "recover after lock read fails"} {
		t.Run(mode, func(t *testing.T) {
			ctx := requestTestContext(t)
			var lost, reread atomic.Bool
			d := newDocEnv(t, docOpts{edition: "pro", lockConnector: func(db *sql.DB) driver.Connector {
				return requestFaults(t, ctx, db, requestDBFault{
					afterExec: func(q string) error {
						if strings.Contains(q, "SET create_attempted = true") && lost.CompareAndSwap(false, true) {
							return errors.New("synthetic lost committed create marker acknowledgment")
						}
						return nil
					},
					beforeStatement: func(q string) error {
						if strings.HasPrefix(q, "SELECT create_attempted FROM") && reread.CompareAndSwap(false, true) &&
							mode == "recover after lock read fails" {
							return errors.New("synthetic unavailable create marker read")
						}
						return nil
					},
				})
			}})
			token, key := d.ctxFor(coretest.Staff), "synthetic-marker-"+randHex()
			raw := requestJSON(t, d.requestBody())
			first := d.postRequest(token, key, raw)
			if !lost.Load() || !reread.Load() {
				t.Fatal("the committed marker did not lose its reply and get reread")
			}
			id := d.text(`SELECT request_id FROM api_request_keys`)
			if mode == "reread under lock" {
				if first.status != http.StatusCreated || first.str(t, "state") != "sent" {
					t.Fatalf("send after marker reply lost: %d %s", first.status, first.body)
				}
			} else {
				if first.status != http.StatusServiceUnavailable || len(d.docuseal().Submissions()) != 0 ||
					d.count(`SELECT count(*) FROM document_request_dispatches WHERE request_id = $1 AND create_attempted AND create_options IS NOT NULL`, id) != 1 {
					t.Fatalf("interrupted marker write did not leave a recoverable send: %d %s", first.status, first.body)
				}
				other := d.secondRequestServer(ctx)
				waitRequestCondition(t, "a second instance to send the request whose marker committed", func() bool {
					replay, err := postRequestAt(ctx, other.URL, token, key, raw)
					return err == nil && replay.status == http.StatusCreated && replay.str(t, "state") == "sent"
				})
			}
			sub := d.docuseal().Last()
			if len(d.docuseal().CallsTo(http.MethodPost, docuSealPDFCreate)) != 1 || sub.Submitters[0].ExternalID != modID+":"+id ||
				string(sub.File) != sigPDF || d.mailsWith(d.avery, "Sign here:") != 1 {
				t.Fatalf("recovery did not post and invite once for %s: %+v", id, sub)
			}
		})
	}
}

func blockDispatchCreate(t *testing.T, blocked *atomic.Bool) func(*sql.DB) driver.Connector {
	t.Helper()
	ctx := requestTestContext(t)
	return func(db *sql.DB) driver.Connector {
		return requestFaults(t, ctx, db, requestDBFault{beforeStatement: func(q string) error {
			if strings.Contains(q, "SET create_attempted = true") && blocked.Load() {
				return errors.New("synthetic interruption before create")
			}
			return nil
		}})
	}
}

func TestCoreDocSigDispatchTemplateReadsFreshCoreValues(t *testing.T) {
	var blocked atomic.Bool
	d := newDocEnv(t, docOpts{edition: "free", lockConnector: blockDispatchCreate(t, &blocked)})
	tplID, mapID := d.template()
	body := map[string]any{"matter_id": d.matter, "template_map_id": mapID, "signers": []map[string]any{
		{"role": "Client", "contact_id": d.avery}, {"role": "Firm", "user_id": d.riley},
	}}
	token, key := d.ctxFor(coretest.Staff), "synthetic-template-"+randHex()
	raw := requestJSON(t, body)
	blocked.Store(true)
	first := d.postRequest(token, key, raw)
	if first.status != http.StatusServiceUnavailable {
		t.Fatalf("interrupted template send: %d %s", first.status, first.body)
	}
	id := first.str(t, "request_id")
	rawOptions := d.text(`SELECT create_options FROM document_request_dispatches WHERE request_id = $1`, id)
	var options map[string]any
	if err := json.Unmarshal([]byte(rawOptions), &options); err != nil || len(options) != 3 ||
		options["template_map_id"] != mapID || options["template_updated_at"] == nil || options["template_map_updated_at"] == nil {
		t.Fatalf("saved template options: %s (%v)", rawOptions, err)
	}
	d.c.Admin.Must(http.StatusOK, http.MethodPatch, "/api/v1/contacts/"+d.avery, map[string]string{"given_name": "Updated"})
	blocked.Store(false)
	waitRequestCondition(t, "the sender to resume the template with fresh Core data", func() bool {
		r := d.postRequest(token, key, raw)
		return r.status == http.StatusCreated && r.str(t, "state") == "sent"
	})
	last := d.docuseal().Last()
	if len(d.docuseal().Submissions()) != 1 || last.TemplateID != tplID || last.Submitters[0].Name != "Updated Sample" ||
		last.Submitters[0].Values["Client name"] != "Updated Sample" || last.Submitters[0].ExternalID != modID+":"+id {
		t.Fatalf("resumed template did not use the pinned template and fresh signer values: %+v", last)
	}
}

func TestCoreDocSigDispatchRechecksSourceBeforeCreate(t *testing.T) {
	for _, mode := range []string{"file access revoked", "matter closed"} {
		t.Run(mode, func(t *testing.T) {
			var blockCreate, restrict atomic.Bool
			var restrictedPath atomic.Pointer[string]
			d := newDocEnv(t, docOpts{edition: "pro", lockConnector: blockDispatchCreate(t, &blockCreate),
				afterCoreCall: func(r *http.Request, res *http.Response) error {
					if r.Method != http.MethodGet || !restrict.Load() || r.URL.Path != *restrictedPath.Load() {
						return nil
					}
					defer res.Body.Close()
					if mode == "file access revoked" {
						res.StatusCode = http.StatusForbidden
						res.Body = io.NopCloser(strings.NewReader(`{"code":"forbidden","message":"File access revoked"}`))
						return nil
					}
					var matter map[string]any
					if err := json.NewDecoder(res.Body).Decode(&matter); err != nil {
						return err
					}
					matter["status"] = "closed"
					raw, err := json.Marshal(matter)
					res.Body = io.NopCloser(strings.NewReader(string(raw)))
					return err
				},
			})
			body := d.requestBody()
			path := "/api/v1/matters/" + d.matter
			if mode == "file access revoked" {
				path = "/api/v1/files/" + body["file_id"].(string)
			}
			restrictedPath.Store(&path)
			token, key := d.ctxFor(coretest.Staff), "synthetic-recheck-"+randHex()
			raw := requestJSON(t, body)
			blockCreate.Store(true)
			first := d.postRequest(token, key, raw)
			if first.status != http.StatusServiceUnavailable {
				t.Fatalf("interrupted send: %d %s", first.status, first.body)
			}
			id := first.str(t, "request_id")
			restrict.Store(true)
			blockCreate.Store(false)
			waitRequestCondition(t, "the dispatch to record the source denial", func() bool {
				replay := d.postRequest(token, key, raw)
				if replay.status != http.StatusCreated || replay.str(t, "id") != id || replay.str(t, "state") != "pending" {
					t.Fatalf("replay with an unavailable source: %d %s", replay.status, replay.body)
				}
				want := "not found"
				if mode == "matter closed" {
					want = "matter is closed"
				}
				return strings.Contains(strings.ToLower(replay.str(t, "last_error")), want)
			})
			if len(d.docuseal().CallsTo(http.MethodPost, docuSealPDFCreate)) != 0 || d.mailsWith(d.avery, "Sign here:") != 0 ||
				d.count(`SELECT count(*) FROM document_requests WHERE id = $1 AND state = 'error' AND dispatch_pending`, id) != 1 {
				t.Fatal("a request with an unavailable source made a submission, queued an invitation or failed to leave sending")
			}
		})
	}
}

func TestCoreDocSigContractReplaysSettledCreateRefusal(t *testing.T) {
	var blockCreate atomic.Bool
	d := newDocEnv(t, docOpts{edition: "pro", consumer: true, lockConnector: blockDispatchCreate(t, &blockCreate)})
	file := d.upload(d.c.Staff, d.matter, "Tagged.pdf", "application/pdf", []byte(taggedPDF))
	in := map[string]any{"matter_id": d.matter, "file_id": file,
		"signers": []map[string]any{{"role": "client", "contact_id": d.avery}}}
	key := "synthetic-refused-create-" + randHex()
	blockCreate.Store(true)
	first := d.contractCallID("create", key, coretest.Staff, d.matter, in)
	if first["ok"] != true {
		t.Fatalf("create did not return its pending result: %+v", first)
	}
	id := first["result"].(map[string]any)["signature_request_id"].(string)
	// Refuse the create itself while keeping the external ID lookup authorized.
	var postRefused atomic.Bool
	d.setHold(func(r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == docuSealPDFCreate {
			postRefused.Store(true)
			r.Header.Del("X-Auth-Token")
		}
	})
	blockCreate.Store(false)
	waitRequestCondition(t, "the dispatch to save the terminal refusal", func() bool {
		if got := d.contractCallID("create", key, coretest.Staff, d.matter, in); !reflect.DeepEqual(got, first) {
			t.Fatalf("create replay = %+v, want %+v", got, first)
		}
		return d.count(`SELECT count(*) FROM document_requests WHERE id = $1 AND state = 'error' AND NOT dispatch_pending`, id) == 1
	})
	want := d.text(`SELECT last_error FROM document_requests WHERE id = $1`, id)
	status := d.contractCallID("status", "synthetic-status-"+randHex(), coretest.Staff, d.matter, map[string]any{"signature_request_id": id})
	result, _ := status["result"].(map[string]any)
	if !postRefused.Load() || !strings.Contains(want, "DocuSeal refused the request") || status["ok"] != true ||
		result["status"] != "voided" || result["last_error"] != want {
		t.Fatalf("status = %+v, want the saved refusal %q", status, want)
	}
	if got := d.contractCallID("create", key, coretest.Staff, d.matter, in); !reflect.DeepEqual(got, first) {
		t.Fatalf("create replay after failure = %+v, want %+v", got, first)
	}
	if len(d.docuseal().Submissions()) != 0 || len(d.docuseal().CallsTo(http.MethodPost, docuSealPDFCreate)) != 1 {
		t.Fatal("contract replay did not preserve the single refused attempt")
	}
}

func TestCoreDocSigContractVoidCancelsPendingCreate(t *testing.T) {
	var blocked atomic.Bool
	d := newDocEnv(t, docOpts{edition: "pro", consumer: true, lockConnector: blockDispatchCreate(t, &blocked)})
	file := d.upload(d.c.Staff, d.matter, "Tagged.pdf", "application/pdf", []byte(taggedPDF))
	blocked.Store(true)
	first := d.contractCallID("create", "synthetic-create-"+randHex(), coretest.Staff, d.matter,
		map[string]any{"matter_id": d.matter, "file_id": file, "signers": []map[string]any{{"role": "client", "contact_id": d.avery}}})
	if first["ok"] != true {
		t.Fatalf("interrupted contract create: %+v", first)
	}
	id := first["result"].(map[string]any)["signature_request_id"].(string)
	blocked.Store(false)
	key := "synthetic-void-" + randHex()
	waitRequestCondition(t, "the contract to cancel the pending create", func() bool {
		answer := d.contractCallID("void", key, coretest.Staff, d.matter,
			map[string]any{"signature_request_id": id, "reason": "Cancelled before sending"})
		return answer["ok"] == true
	})
	if d.text(`SELECT state FROM document_requests WHERE id = $1`, id) != "voided" ||
		len(d.docuseal().CallsTo(http.MethodPost, docuSealPDFCreate)) != 0 || d.mailsWith(d.avery, "Sign here:") != 0 {
		t.Fatal("voiding a pending contract request made a submission or sent an invitation")
	}
}

func TestCoreDocSigDispatchVoidReconcilesSavedCompletedSubmission(t *testing.T) {
	ctx := requestTestContext(t)
	var blockSent atomic.Bool
	d := newDocEnv(t, docOpts{edition: "pro", wrapDB: func(db *sql.DB) *sql.DB {
		return withRequestDBFault(t, ctx, db, requestDBFault{beforeStatement: func(q string) error {
			if strings.HasPrefix(q, "SELECT request_id FROM document_request_dispatches") ||
				(blockSent.Load() && strings.HasPrefix(q, "UPDATE document_requests SET state = 'sent'")) {
				return errors.New("synthetic unavailable send finalization")
			}
			return nil
		}})
	}})
	blockSent.Store(true)
	first := d.postRequest(d.ctxFor(coretest.Staff), "synthetic-completed-"+randHex(), requestJSON(t, d.requestBody()))
	if first.status != http.StatusServiceUnavailable {
		t.Fatalf("send without finalization: %d %s", first.status, first.body)
	}
	id, sub := first.str(t, "request_id"), d.docuseal().Last().ID
	if saved := d.text(`SELECT submission_id FROM document_request_dispatches WHERE request_id = $1`, id); saved != sub {
		t.Fatalf("dispatch saved submission %q, want %q", saved, sub)
	}
	d.docuseal().Sign(sub, "Client", d.clock.Now())
	blockSent.Store(false)
	r := d.api(http.MethodPost, "/api/requests/"+id+"/void", coretest.Staff, map[string]string{"reason": "Withdrawn"})
	if r.status != http.StatusConflict || r.str(t, "code") != "already_completed" ||
		d.text(`SELECT state FROM document_requests WHERE id = $1`, id) != "executed" {
		t.Fatalf("void of completed submission: %d %s", r.status, r.body)
	}
	if len(d.docuseal().CallsTo(http.MethodDelete, "/api/submissions/"+sub)) != 0 || d.docuseal().Last().Archived {
		t.Fatal("void archived a completed submission")
	}
}

func TestCoreDocSigDispatchRecoversVoidAfterArchive(t *testing.T) {
	ctx := requestTestContext(t)
	var block, failed atomic.Bool
	d := newDocEnv(t, docOpts{edition: "pro",
		wrapDB: func(db *sql.DB) *sql.DB {
			return withRequestDBFault(t, ctx, db, requestDBFault{beforeStatement: func(q string) error {
				if strings.HasPrefix(q, "SELECT request_id FROM document_request_dispatches") {
					return errors.New("synthetic stopped original recovery worker")
				}
				return nil
			}})
		},
		lockConnector: func(db *sql.DB) driver.Connector {
			return requestFaults(t, ctx, db, requestDBFault{beforeStatement: func(q string) error {
				if strings.Contains(q, "UPDATE document_requests SET state = 'voided'") && block.Load() {
					failed.Store(true)
					return errors.New("synthetic unavailable final void write")
				}
				return nil
			}})
		},
	})
	g := d.sendDoc(d.requestBody())
	id, sub := jsonStr(t, g, "id"), d.docuseal().Last().ID
	if d.count(`SELECT count(*) FROM document_request_dispatches WHERE request_id = $1`, id) != 0 {
		t.Fatal("the send did not settle before void")
	}
	block.Store(true)
	r := d.api(http.MethodPost, "/api/requests/"+id+"/void", coretest.Staff, map[string]string{"reason": "Withdrawn"})
	if r.status < http.StatusInternalServerError || !failed.Load() || !d.docuseal().Last().Archived ||
		d.text(`SELECT void_submission_id FROM document_requests WHERE id = $1 AND state = 'voiding'`, id) != sub {
		t.Fatalf("void after archive lost its intent: %d %s", r.status, r.body)
	}
	block.Store(false)
	d.secondRequestServer(ctx)
	waitRequestCondition(t, "a second instance to finalize the archived void", func() bool {
		return d.text(`SELECT state FROM document_requests WHERE id = $1`, id) == "voided"
	})
	if len(d.docuseal().CallsTo(http.MethodDelete, "/api/submissions/"+sub)) != 1 ||
		d.count(`SELECT count(*) FROM signers WHERE request_id = $1 AND status = 'stopped'`, id) != 1 ||
		d.count(`SELECT count(*) FROM reminder_schedule WHERE request_id = $1 AND stopped_at IS NULL`, id) != 0 ||
		d.count(`SELECT count(*) FROM signer_invitations WHERE request_id = $1`, id) != 0 {
		t.Fatal("void recovery re-archived the submission or left unsigned signers active")
	}
}

package acceptance

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"
)

const docuSealPDFCreate = "/api/submissions/pdf"

func TestCoreDocSigRequestIdempotencyRecoveryBeforeDispatch(t *testing.T) {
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
					if blockRead.Load() && (strings.Contains(query, "FOR UPDATE") || strings.Contains(query, "document_request_dispatches")) {
						return errors.New("synthetic outage after request commit")
					}
					return nil
				},
			})
		},
	})
	raw := requestJSON(t, d.docxRequestBody())
	token, key := d.ctxFor(coretest.Staff), "synthetic-pre-dispatch-"+randHex()
	first := d.postRequest(token, key, raw)
	if !lost.Load() || first.status != http.StatusServiceUnavailable {
		t.Fatalf("send after lost commit: %d %s, faulted %t", first.status, first.body, lost.Load())
	}
	id := d.text(`SELECT request_id FROM api_request_keys`)
	if first.str(t, "request_id") != id || !strings.Contains(first.str(t, "message"), "same key and body") {
		t.Fatalf("committed keyed request did not return status and retry advice: %s", first.body)
	}
	if d.count(`SELECT count(*) FROM document_request_dispatches WHERE request_id = $1 AND NOT started`, id) != 1 {
		t.Fatal("request committed without its pre-dispatch marker")
	}
	blockRead.Store(false)
	replay := d.postRequest(token, key, raw)
	if replay.status != http.StatusCreated || replay.str(t, "id") != id || replay.str(t, "state") != "error" ||
		replay.str(t, "last_error") != "The request stopped before it could be sent." {
		t.Fatalf("replay after database recovery: %d %s", replay.status, replay.body)
	}
	if n := len(d.docuseal().CallsTo(http.MethodPost, docuSealPDFCreate)); n != 0 {
		t.Fatalf("recovery made %d DocuSeal creates before the dispatch started", n)
	}
	if n := len(d.files(d.matter)); n != 2 {
		t.Fatalf("recovery left %d files, want the original DOCX and its PDF", n)
	}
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
				waitRequestCondition(t, "the second instance to adopt the submission", func() bool {
					return d.text(`SELECT state FROM document_requests WHERE id = $1`, id) == "sent"
				})
				replay, err := postRequestAt(ctx, other.URL, token, key, raw)
				if err != nil || replay.status != http.StatusCreated || replay.str(t, "state") != "sent" || replay.str(t, "id") != id {
					t.Fatalf("replay on the second instance: %d %s (%v)", replay.status, replay.body, err)
				}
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
			if got := d.text(`SELECT state FROM document_requests WHERE id = $1`, id); got != "sending" {
				t.Fatalf("state while terminal writes fail = %q", got)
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
					return d.count(`SELECT count(*) FROM document_requests WHERE id = $1 AND state = 'sending' AND dispatch_unconfirmed`, id) == 1
				})
			}
			down.Store(false)
			waitRequestCondition(t, "the background worker to save the exact outcome", func() bool {
				return d.count(`SELECT count(*) FROM document_requests WHERE id = $1 AND state = 'error' AND NOT dispatch_unconfirmed`, id) == 1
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
						emptyDispatchLookup(res)
					}
					return nil
				},
			})
			file := d.upload(d.c.Staff, d.matter, "Tagged.pdf", "application/pdf", []byte(taggedPDF))
			key := "synthetic-" + randHex()
			var id string
			switch entry {
			case "contract":
				in := map[string]any{"matter_id": d.matter, "file_id": file, "title": "Original",
					"signers": []map[string]any{{"role": "client", "contact_id": d.avery}}}
				first := d.contractCallID("create", key, coretest.Staff, d.matter, in)
				if first["ok"] != true {
					t.Fatalf("first contract call: %+v", first)
				}
				id = d.text(`SELECT document_request_id FROM contract_requests WHERE request_id = $1`, key)
				in["title"] = "Changed by retry"
				for _, answer := range []map[string]any{first, d.contractCallID("create", key, coretest.Staff, d.matter, in)} {
					result, _ := answer["result"].(map[string]any)
					if result["signature_request_id"] != id || result["status"] != "sending" {
						t.Fatalf("pending contract replay: %+v, want %s", answer, id)
					}
				}
			case "form":
				form := url.Values{"matter_id": {d.matter}, "file_id": {file}, "mode": {"as_is"}, "title": {"Original"},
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
				return d.text(`SELECT state FROM document_requests WHERE id = $1`, id) == "sent"
			})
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
		return d.text(`SELECT sent_file_id FROM document_requests WHERE id = $1`, id) != ""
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

func TestCoreDocSigDispatchUsesOriginalSenderOnWall(t *testing.T) {
	var lost, allowLookup, denySender, denied atomic.Bool
	d := newDocEnv(t, docOpts{edition: "pro", afterDocuSealCall: func(r *http.Request, res *http.Response) error {
		if r.URL.Path == docuSealPDFCreate && r.Method == http.MethodPost && lost.CompareAndSwap(false, true) {
			return errors.New("synthetic lost create response")
		}
		if r.URL.Path == "/api/submitters" && !allowLookup.Load() {
			emptyDispatchLookup(res)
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
	wall := d.c.Walled
	d.c.Attorney.Must(http.StatusCreated, http.MethodPost, "/api/v1/matter-parties", map[string]any{
		"matter_id": wall, "contact_id": d.avery, "role": "client", "primary": true})
	file := d.upload(d.c.Attorney, wall, "Walled.pdf", "application/pdf", []byte(sigPDF))
	body := map[string]any{"matter_id": wall, "file_id": file, "title": "Walled send",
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
	waitRequestCondition(t, "recovery to meet a sender authorization denial", denied.Load)
	if d.text(`SELECT state FROM document_requests WHERE id = $1`, id) != "sending" || d.docuseal().Last().Archived {
		t.Fatal("missing authorization settled the valid submission")
	}
	if _, err := d.mdb.Exec(`UPDATE document_requests SET state = 'error', dispatch_unconfirmed = true WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	waitRequestCondition(t, "a legacy unconfirmed error to return to pending even while authorization is denied", func() bool {
		return d.text(`SELECT state FROM document_requests WHERE id = $1`, id) == "sending"
	})
	denySender.Store(false)
	waitRequestCondition(t, "background recovery to resume the walled dispatch", func() bool {
		return d.count(`SELECT count(*) FROM document_requests WHERE id = $1 AND state = 'sent' AND sent_file_id IS NOT NULL`, id) == 1
	})
	pubs := d.tr.of(http.MethodPost, "/api/v1/files")
	if len(pubs) != 1 || pubs[0].Header.Get(coretest.ContextHeader) != token || d.docuseal().Last().Archived {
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
	if state := d.text(`SELECT state FROM document_requests WHERE id = $1`, id); state != "sending" {
		t.Fatalf("empty lookup settled the request as %q", state)
	}
	allowLookup.Store(true)
	waitRequestCondition(t, "a later background lookup to find the submission", func() bool {
		return d.text(`SELECT state FROM document_requests WHERE id = $1`, id) == "sent"
	})
	if len(d.docuseal().CallsTo(http.MethodPost, docuSealPDFCreate)) != 1 {
		t.Fatal("recovery issued another create")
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
	if d.text(`SELECT state FROM document_requests WHERE id = $1`, id) != "sending" ||
		len(d.docuseal().CallsTo(http.MethodDelete, "/api/submissions/"+sub)) != 0 {
		t.Fatal("attempted to archive without durable intent")
	}
	allowIntent.Store(true)
	waitRequestCondition(t, "saved intent to be used to archive", func() bool {
		return d.text(`SELECT state FROM document_requests WHERE id = $1`, id) == "error"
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
	waitRequestCondition(t, "initial invitation to reach Core", lost.Load)
	if d.count(`SELECT count(*) FROM signer_invitations WHERE request_id = $1`, id) != 1 ||
		d.count(`SELECT count(*) FROM reminder_schedule WHERE request_id = $1 AND every_days = 2 AND max_count = 3`, id) != 1 ||
		d.count(`SELECT count(*) FROM signers WHERE request_id = $1 AND status = 'sent'`, id) != 1 {
		t.Fatal("the signer transition did not save its invitation and reminder")
	}
	allowReplay.Store(true)
	waitRequestCondition(t, "invitation receipt to settle", func() bool {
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
	var lost atomic.Bool
	d := newDocEnv(t, docOpts{edition: "pro", afterCoreCall: func(r *http.Request, res *http.Response) error {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/events" && res.StatusCode < 300 && lost.CompareAndSwap(false, true) {
			return errors.New("synthetic lost timeline response")
		}
		return nil
	}})
	token := d.ctxFor(coretest.Staff)
	first := d.postRequest(token, "synthetic-"+randHex(), requestJSON(t, d.requestBody()))
	if !lost.Load() || first.status != http.StatusServiceUnavailable {
		t.Fatalf("send after Core accepted timeline event: %d %s", first.status, first.body)
	}
	id := first.str(t, "request_id")
	waitRequestCondition(t, "dispatch to finish after event replay", func() bool {
		return d.count(`SELECT count(*) FROM document_request_dispatches WHERE request_id = $1`, id) == 0
	})
	calls := d.tr.of(http.MethodPost, "/api/v1/events")
	if len(calls) != 2 || calls[0].Header.Get("Idempotency-Key") == "" ||
		calls[0].Header.Get("Idempotency-Key") != calls[1].Header.Get("Idempotency-Key") ||
		calls[0].Header.Get(coretest.ContextHeader) != token || calls[1].Header.Get(coretest.ContextHeader) != token {
		t.Fatal("timeline replay did not preserve the sender and key")
	}
	n := 0
	for _, event := range d.timeline(d.matter) {
		if event["action"] == "signature.sent" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("signature.sent appeared %d times", n)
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

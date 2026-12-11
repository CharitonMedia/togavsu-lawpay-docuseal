package acceptance

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"net/http"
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
				d.tr.failNext(http.MethodPost, "/api/v1/files", 1)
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
					return d.count(`SELECT count(*) FROM document_requests WHERE id = $1 AND state = 'error' AND dispatch_unconfirmed`, id) == 1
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

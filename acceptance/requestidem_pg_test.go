package acceptance

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"
)

// apiWithHeader calls the module API as who with extra headers.
func (e *coreEnv) apiWithHeader(method, path, who string, header map[string]string, body any) resp {
	e.t.Helper()
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	h := map[string]string{coretest.ContextHeader: e.ctxFor(who), "Content-Type": "application/json"}
	for k, v := range header {
		h[k] = v
	}
	return e.send(method, e.modURL()+path, h, raw)
}

// A retried POST /api/requests with an Idempotency-Key sends the document once and
// answers with the first request; a different body under the same key is refused; a
// second user with the same key sends separately; no header still sends each time.
func TestCoreDocSigRequestIdempotency(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	pdf := d.upload(d.c.Staff, d.matter, "Letter.pdf", "application/pdf", []byte(sigPDF))
	body := map[string]any{"matter_id": d.matter, "file_id": pdf, "title": "Retried letter",
		"signers": []map[string]any{{"contact_id": d.avery}}, "fields": []map[string]any{placed("s1", "signature", 1, 0.1, 0.8)}}
	key := "synthetic-api-retry-" + randHex()

	first := d.apiWithHeader(http.MethodPost, "/api/requests", coretest.Staff, map[string]string{"Idempotency-Key": key}, body)
	if first.status != http.StatusCreated {
		t.Fatalf("first send: %d %s", first.status, first.body)
	}
	id := first.str(t, "id")
	sent := len(d.docuseal().Submissions())
	links := d.count(`SELECT count(*) FROM signer_deliveries sd JOIN signers sg ON sg.id = sd.signer_id
		WHERE sg.request_id = $1 AND sd.purpose = 'link' AND sd.status = 'sent'`, id)
	if links < 1 {
		t.Fatalf("first send delivered %d links", links)
	}
	again := d.apiWithHeader(http.MethodPost, "/api/requests", coretest.Staff, map[string]string{"Idempotency-Key": key}, body)
	if again.status != http.StatusCreated || again.str(t, "id") != id {
		t.Fatalf("repeat send: %d %s, want 201 for %s", again.status, again.body, id)
	}
	if got := len(d.docuseal().Submissions()); got != sent {
		t.Fatalf("repeat send made %d submissions, want %d", got, sent)
	}
	if got := d.count(`SELECT count(*) FROM signer_deliveries sd JOIN signers sg ON sg.id = sd.signer_id
		WHERE sg.request_id = $1 AND sd.purpose = 'link' AND sd.status = 'sent'`, id); got != links {
		t.Fatalf("repeat send delivered %d links, want %d", got, links)
	}
	if d.count(`SELECT count(*) FROM api_request_keys WHERE user_id = $1 AND idempotency_key = $2 AND request_id = $3 AND fingerprint IS NOT NULL`, d.c.Staff, key, id) != 1 {
		t.Fatal("the key is not linked to the request with its fingerprint")
	}

	// Different body under same key -> 422 idempotency_key_reused.
	changed := map[string]any{"matter_id": d.matter, "file_id": pdf, "title": "Different letter",
		"signers": []map[string]any{{"contact_id": d.avery}}, "fields": []map[string]any{placed("s1", "signature", 1, 0.1, 0.8)}}
	reused := d.apiWithHeader(http.MethodPost, "/api/requests", coretest.Staff, map[string]string{"Idempotency-Key": key}, changed)
	if reused.status != http.StatusUnprocessableEntity || reused.str(t, "code") != "idempotency_key_reused" {
		t.Fatalf("different body: %d %s", reused.status, reused.body)
	}
	if got := len(d.docuseal().Submissions()); got != sent {
		t.Fatalf("a different body sent the document: %d submissions, want %d", got, sent)
	}

	// Second user with same key sends separately (keys are per user).
	body2 := map[string]any{"matter_id": d.matter, "file_id": pdf, "title": "Other user letter",
		"signers": []map[string]any{{"contact_id": d.avery}}, "fields": []map[string]any{placed("s1", "signature", 1, 0.1, 0.8)}}
	otherKey := key
	other := d.apiWithHeader(http.MethodPost, "/api/requests", coretest.Attorney, map[string]string{"Idempotency-Key": otherKey}, body2)
	if other.status != http.StatusCreated {
		t.Fatalf("other user send: %d %s", other.status, other.body)
	}
	otherID := other.str(t, "id")
	if otherID == id {
		t.Fatalf("other user got same request id")
	}
	if got := len(d.docuseal().Submissions()); got != sent+1 {
		t.Fatalf("other user send didn't create submission: %d want %d", got, sent+1)
	}
	if d.count(`SELECT count(*) FROM api_request_keys WHERE user_id = $1 AND idempotency_key = $2 AND request_id = $3`, d.c.Attorney, otherKey, otherID) != 1 {
		t.Fatal("other user key not linked")
	}

	// Same key, different user (staff again but different key) - already covered above.
	// Now test same user, same key but different matter (fingerprint includes matter_id).
	// Create another matter for the same user.
	matter2 := d.clientMatter("Second matter")
	pdf2 := d.upload(d.c.Staff, matter2, "Letter2.pdf", "application/pdf", []byte(sigPDF))
	body3 := map[string]any{"matter_id": matter2, "file_id": pdf2, "title": "Different matter",
		"signers": []map[string]any{{"contact_id": d.avery}}, "fields": []map[string]any{placed("s1", "signature", 1, 0.1, 0.8)}}
	key3 := "synthetic-api-retry-" + randHex()
	third := d.apiWithHeader(http.MethodPost, "/api/requests", coretest.Staff, map[string]string{"Idempotency-Key": key3}, body3)
	if third.status != http.StatusCreated {
		t.Fatalf("third send: %d %s", third.status, third.body)
	}
	// Replay with same key but different matter_id in body (should fail with 422).
	replayDiffMatter := d.apiWithHeader(http.MethodPost, "/api/requests", coretest.Staff, map[string]string{"Idempotency-Key": key3}, body)
	if replayDiffMatter.status != http.StatusUnprocessableEntity || replayDiffMatter.str(t, "code") != "idempotency_key_reused" {
		t.Fatalf("different matter body: %d %s", replayDiffMatter.status, replayDiffMatter.body)
	}

	// No key still sends each time.
	before := len(d.docuseal().Submissions())
	one := d.api(http.MethodPost, "/api/requests", coretest.Staff, body)
	two := d.api(http.MethodPost, "/api/requests", coretest.Staff, body)
	if one.status != http.StatusCreated || two.status != http.StatusCreated || one.str(t, "id") == two.str(t, "id") {
		t.Fatalf("no key: %d %s and %d %s", one.status, one.body, two.status, two.body)
	}
	if got := len(d.docuseal().Submissions()); got != before+2 {
		t.Fatalf("no key sent %d submissions, want %d", got-before, 2)
	}
}

// Oversized body returns 413 before hashing or sending.
func TestCoreDocSigRequestIdempotencyOversizedBody(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	pdf := d.upload(d.c.Staff, d.matter, "Letter.pdf", "application/pdf", []byte(sigPDF))
	body := map[string]any{"matter_id": d.matter, "file_id": pdf, "title": "Big",
		"signers": []map[string]any{{"contact_id": d.avery}}, "fields": []map[string]any{placed("s1", "signature", 1, 0.1, 0.8)}}
	raw, _ := json.Marshal(body)
	// Pad to exceed maxBody (1MB).
	padding := make([]byte, 1<<20+100-len(raw))
	bigBody := append(raw, padding...)
	key := "synthetic-oversized-" + randHex()
	h := map[string]string{coretest.ContextHeader: d.ctxFor(coretest.Staff), "Content-Type": "application/json", "Idempotency-Key": key}
	r := d.send(http.MethodPost, d.modURL()+"/api/requests", h, bigBody)
	if r.status != http.StatusRequestEntityTooLarge || r.str(t, "code") != "body_too_large" {
		t.Fatalf("oversized: %d %s", r.status, r.body)
	}
	// No submission should have been created.
	if len(d.docuseal().Submissions()) != 0 {
		t.Fatalf("oversized body created submission")
	}
}

// Same key, request in progress returns 409.
func TestCoreDocSigRequestIdempotencyInProgress(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	pdf := d.upload(d.c.Staff, d.matter, "Letter.pdf", "application/pdf", []byte(sigPDF))
	body := map[string]any{"matter_id": d.matter, "file_id": pdf, "title": "In progress",
		"signers": []map[string]any{{"contact_id": d.avery}}, "fields": []map[string]any{placed("s1", "signature", 1, 0.1, 0.8)}}
	key := "synthetic-inprogress-" + randHex()

	// Insert a claim with no request_id and recent created_at.
	now := time.Now().UTC()
	_, err := d.mdb.Exec(`INSERT INTO api_request_keys (user_id, idempotency_key, fingerprint, created_at)
		VALUES ($1, $2, $3, $4)`, d.c.Staff, key, "dummy-fingerprint", now)
	if err != nil {
		t.Fatal(err)
	}

	// Now call the API with the same key and a matching body (we need to match fingerprint).
	// Since we can't easily compute the fingerprint here, we test the 409 path by
	// inserting a row that will be found but has no request_id.
	// The handler will return 409 request_in_progress.
	reused := d.apiWithHeader(http.MethodPost, "/api/requests", coretest.Staff, map[string]string{"Idempotency-Key": key}, body)
	if reused.status != http.StatusConflict || reused.str(t, "code") != "request_in_progress" {
		t.Fatalf("in progress: %d %s", reused.status, reused.body)
	}
}

// Stale claim (older than 15 minutes, no request_id) can be taken over.
func TestCoreDocSigRequestIdempotencyStaleClaim(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	pdf := d.upload(d.c.Staff, d.matter, "Letter.pdf", "application/pdf", []byte(sigPDF))
	body := map[string]any{"matter_id": d.matter, "file_id": pdf, "title": "Stale claim",
		"signers": []map[string]any{{"contact_id": d.avery}}, "fields": []map[string]any{placed("s1", "signature", 1, 0.1, 0.8)}}
	raw, _ := json.Marshal(body)
	fp := sha256.Sum256(append([]byte(d.matter), raw...))
	fingerprint := hex.EncodeToString(fp[:])
	key := "synthetic-stale-" + randHex()

	// Insert a stale claim (older than 15 minutes).
	stale := time.Now().UTC().Add(-20 * time.Minute)
	_, err := d.mdb.Exec(`INSERT INTO api_request_keys (user_id, idempotency_key, fingerprint, created_at)
		VALUES ($1, $2, $3, $4)`, d.c.Staff, key, fingerprint, stale)
	if err != nil {
		t.Fatal(err)
	}

	// Now call the API with the same key and body. Should take over and send.
	send := d.apiWithHeader(http.MethodPost, "/api/requests", coretest.Staff, map[string]string{"Idempotency-Key": key}, body)
	if send.status != http.StatusCreated {
		t.Fatalf("stale claim takeover: %d %s", send.status, send.body)
	}
	id := send.str(t, "id")
	if got := len(d.docuseal().Submissions()); got != 1 {
		t.Fatalf("stale claim didn't send: %d submissions", got)
	}
	if d.count(`SELECT count(*) FROM api_request_keys WHERE user_id = $1 AND idempotency_key = $2 AND request_id = $3`, d.c.Staff, key, id) != 1 {
		t.Fatal("stale claim not linked after takeover")
	}
}

// Role check: user without send role cannot replay.
func TestCoreDocSigRequestIdempotencyRoleCheck(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	pdf := d.upload(d.c.Staff, d.matter, "Letter.pdf", "application/pdf", []byte(sigPDF))
	body := map[string]any{"matter_id": d.matter, "file_id": pdf, "title": "Role check",
		"signers": []map[string]any{{"contact_id": d.avery}}, "fields": []map[string]any{placed("s1", "signature", 1, 0.1, 0.8)}}
	key := "synthetic-role-" + randHex()

	// First send as staff (has role).
	first := d.apiWithHeader(http.MethodPost, "/api/requests", coretest.Staff, map[string]string{"Idempotency-Key": key}, body)
	if first.status != http.StatusCreated {
		t.Fatalf("first send: %d %s", first.status, first.body)
	}
	_ = first.str(t, "id")

	// Now try replay as client (no send role). Should get 403 forbidden.
	replay := d.apiWithHeader(http.MethodPost, "/api/requests", coretest.ClientRole, map[string]string{"Idempotency-Key": key}, body)
	if replay.status != http.StatusForbidden {
		t.Fatalf("client replay: %d %s, want 403", replay.status, replay.body)
	}
	// No new submission.
	if got := len(d.docuseal().Submissions()); got != 1 {
		t.Fatalf("client replay created submission: %d", got)
	}
}

// Lookup race: if the claiming insert conflicts but the lookup finds no row, return 409.
func TestCoreDocSigRequestIdempotencyLookupRace(t *testing.T) {
	d := newDocEnv(t, docOpts{edition: "pro"})
	pdf := d.upload(d.c.Staff, d.matter, "Letter.pdf", "application/pdf", []byte(sigPDF))
	body := map[string]any{"matter_id": d.matter, "file_id": pdf, "title": "Lookup race",
		"signers": []map[string]any{{"contact_id": d.avery}}, "fields": []map[string]any{placed("s1", "signature", 1, 0.1, 0.8)}}
	key := "synthetic-race-" + randHex()

	// Insert and immediately delete to simulate a rolled-back claim.
	_, err := d.mdb.Exec(`INSERT INTO api_request_keys (user_id, idempotency_key, fingerprint, created_at)
		VALUES ($1, $2, $3, $4)`, d.c.Staff, key, "dummy", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	_, err = d.mdb.Exec(`DELETE FROM api_request_keys WHERE user_id = $1 AND idempotency_key = $2`, d.c.Staff, key)
	if err != nil {
		t.Fatal(err)
	}

	// Now call the API. The INSERT will conflict (row existed), but the lookup will find nothing -> 409.
	reused := d.apiWithHeader(http.MethodPost, "/api/requests", coretest.Staff, map[string]string{"Idempotency-Key": key}, body)
	if reused.status != http.StatusConflict || reused.str(t, "code") != "request_in_progress" {
		t.Fatalf("lookup race: %d %s", reused.status, reused.body)
	}
}

package acceptance

import (
	"encoding/json"
	"net/http"
	"testing"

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
// answers with the first request; a different body under the same key is refused, and a
// call with no key sends each time as before.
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
	again := d.apiWithHeader(http.MethodPost, "/api/requests", coretest.Staff, map[string]string{"Idempotency-Key": key}, body)
	if again.status != http.StatusCreated || again.str(t, "id") != id {
		t.Fatalf("repeat send: %d %s, want 201 for %s", again.status, again.body, id)
	}
	if got := len(d.docuseal().Submissions()); got != sent {
		t.Fatalf("repeat send made %d submissions, want %d", got, sent)
	}
	if d.count(`SELECT count(*) FROM form_sends WHERE idempotency_key = $1 AND request_id = $2 AND body_sha256 IS NOT NULL`, key, id) != 1 {
		t.Fatal("the key is not linked to the request with its body hash")
	}

	changed := map[string]any{"matter_id": d.matter, "file_id": pdf, "title": "Different letter",
		"signers": []map[string]any{{"contact_id": d.avery}}, "fields": []map[string]any{placed("s1", "signature", 1, 0.1, 0.8)}}
	reused := d.apiWithHeader(http.MethodPost, "/api/requests", coretest.Staff, map[string]string{"Idempotency-Key": key}, changed)
	if reused.status != http.StatusUnprocessableEntity || reused.str(t, "code") != "idempotency_key_reused" {
		t.Fatalf("different body: %d %s", reused.status, reused.body)
	}
	if got := len(d.docuseal().Submissions()); got != sent {
		t.Fatalf("a different body sent the document: %d submissions, want %d", got, sent)
	}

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

package fake

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/CharitonMedia/togavsu-lawpay-docuseal/adapters"
)

// Host is the DocuSeal address the HTTP fake answers as. The httptest certificate is
// valid for *.example.com, so the module's live adapter checks TLS as it does in a firm.
const Host = "docuseal.example.com"

// DocuSealServer is an HTTP DocuSeal built from DocuSeal's API reference
// (https://www.docuseal.com/docs/api): GET /api/templates and /api/templates/{id},
// POST /api/submissions, POST /api/submissions/pdf, GET /api/submissions/{id} and
// /api/submissions/{id}/documents, DELETE /api/submissions/{id}, and the document and
// audit log downloads. Every API call needs the X-Auth-Token header. The module reaches
// it through its live adapter (adapters.DocuSealHTTP) over TLS.
type DocuSealServer struct {
	srv   *httptest.Server
	token string

	mu        sync.Mutex
	seq       int
	templates map[int64]*adapters.Template
	subs      map[string]*serverSub
	// Pro enables POST /api/submissions/pdf; the free self-hosted edition answers 404.
	Pro bool
	// Calls records every request: method, path and JSON body (base64 files cut).
	Calls []Call
}

// Call is one request the fake received.
type Call struct {
	Method, Path string
	Body         map[string]any
	Token        bool
}

// ServerSubmitter is one submitter as the fake keeps it.
type ServerSubmitter struct {
	ID, Role, Name, Email, Phone, Status, Slug, ExternalID string
	Values                                                 map[string]string
	CompletedAt                                            time.Time
}

type serverSub struct {
	ID, Name, Status, Source, Order string
	TemplateID                      int64
	ExpireAt                        string
	Submitters                      []*ServerSubmitter
	Fields                          []map[string]any
	File                            []byte
	Archived                        bool
}

// ServerSubmission is a copy of one submission for assertions.
type ServerSubmission struct {
	ID, Name, Status, Source, Order string
	TemplateID                      int64
	ExpireAt                        string
	Submitters                      []ServerSubmitter
	// Fields are the placed fields of a PDF submission as DocuSeal received them.
	Fields   []map[string]any
	File     []byte
	Archived bool
}

// NewDocuSealServer starts the fake with an API token. Close it with Close.
func NewDocuSealServer(token string) *DocuSealServer {
	f := &DocuSealServer{token: token, templates: map[int64]*adapters.Template{}, subs: map[string]*serverSub{}}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(f.serve))
	return f
}

// Close stops the server.
func (f *DocuSealServer) Close() { f.srv.Close() }

// BaseURL is the docuseal_base_url a firm enters for this fake.
func (f *DocuSealServer) BaseURL() string { return "https://" + Host }

// Transport reaches the fake for Host only and refuses every other host, so a test
// built on it can't reach the network.
func (f *DocuSealServer) Transport() http.RoundTripper {
	return f.TransportFor(Host)
}

// TransportFor binds an alternate fixture hostname to this server.
func (f *DocuSealServer) TransportFor(hostname string) http.RoundTripper {
	base := f.srv.Client().Transport.(*http.Transport).Clone()
	addr := f.srv.Listener.Addr().String()
	base.DialContext = func(ctx context.Context, network, target string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(target)
		if err != nil || host != hostname {
			return nil, errors.New("fake docuseal: refused a connection to " + target)
		}
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}
	base.Proxy = nil
	return base
}

// AddTemplate adds a template with roles and fields (each field's role must be one of roles).
func (f *DocuSealServer) AddTemplate(name string, roles []string, fields []adapters.TemplateField) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	id := int64(tenThousand + f.seq)
	f.templates[id] = &adapters.Template{ID: id, Name: name, Roles: roles, Fields: fields}
	return id
}

func (f *DocuSealServer) next() string {
	f.seq++
	return strconv.Itoa(thousand + f.seq)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func errorBody(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func (f *DocuSealServer) serve(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if r.Body != nil {
		dec := json.NewDecoder(r.Body)
		dec.UseNumber()
		_ = dec.Decode(&body)
	}
	tokenOK := subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Auth-Token")), []byte(f.token)) == one
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = append(f.Calls, Call{Method: r.Method, Path: r.URL.Path, Body: recordBody(body), Token: tokenOK})
	host := "https://" + r.Host
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	// Document and audit log downloads carry no token, as DocuSeal's signed file links don't.
	if len(parts) == three && parts[zero] == "file" {
		s, ok := f.subs[parts[one]]
		if !ok {
			errorBody(w, http.StatusNotFound, "Not found")
			return
		}
		w.Header().Set("Content-Type", "application/pdf")
		_, _ = w.Write(PDFFor(parts[two], s.ID))
		return
	}
	if !tokenOK {
		errorBody(w, http.StatusUnauthorized, "Not authenticated")
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/templates":
		f.listTemplates(w, r)
	case r.Method == http.MethodGet && len(parts) == three && parts[one] == "templates":
		id, _ := strconv.ParseInt(parts[two], ten, sixtyFourBits)
		t, ok := f.templates[id]
		if !ok {
			errorBody(w, http.StatusNotFound, "Not found")
			return
		}
		writeJSON(w, http.StatusOK, templateJSON(t))
	case r.Method == http.MethodPost && r.URL.Path == "/api/submissions":
		f.createFromTemplate(w, body, host)
	case r.Method == http.MethodPost && r.URL.Path == "/api/submissions/pdf":
		f.createFromPDF(w, body, host)
	case r.Method == http.MethodGet && r.URL.Path == "/api/submitters":
		var data []map[string]any
		externalID := r.URL.Query().Get("external_id")
		for _, submission := range f.subs {
			for _, signer := range submission.Submitters {
				if !submission.Archived && signer.ExternalID == externalID {
					data = append(data, submission.submitterJSON(signer, host))
				}
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": data})
	case r.Method == http.MethodGet && len(parts) == three && parts[one] == "submissions":
		s, ok := f.subs[parts[two]]
		if !ok {
			errorBody(w, http.StatusNotFound, "Not found")
			return
		}
		writeJSON(w, http.StatusOK, s.json(host))
	case r.Method == http.MethodGet && len(parts) == four && parts[one] == "submissions" && parts[three] == "documents":
		s, ok := f.subs[parts[two]]
		if !ok {
			errorBody(w, http.StatusNotFound, "Not found")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": json.Number(s.ID), "documents": s.documents(host)})
	case r.Method == http.MethodDelete && len(parts) == three && parts[one] == "submissions":
		s, ok := f.subs[parts[two]]
		if !ok {
			errorBody(w, http.StatusNotFound, "Not found")
			return
		}
		s.Archived = true
		writeJSON(w, http.StatusOK, map[string]any{"id": json.Number(s.ID), "archived_at": time.Now().UTC().Format(time.RFC3339)})
	default:
		errorBody(w, http.StatusNotFound, "Not found")
	}
}

// recordBody keeps a request body for assertions with any base64 file cut to its length.
func recordBody(body map[string]any) map[string]any {
	if body == nil {
		return nil
	}
	raw, _ := json.Marshal(body)
	var out map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	_ = dec.Decode(&out)
	if docs, ok := out["documents"].([]any); ok {
		for _, d := range docs {
			if m, ok := d.(map[string]any); ok {
				if file, ok := m["file"].(string); ok {
					m["file"] = fmt.Sprintf("<%d base64 characters>", len(file))
				}
			}
		}
	}
	return out
}

func templateJSON(t *adapters.Template) map[string]any {
	var subs []map[string]any
	uuid := map[string]string{}
	for i, role := range t.Roles {
		u := fmt.Sprintf("role-%d-%d", t.ID, i)
		uuid[role] = u
		subs = append(subs, map[string]any{"name": role, "uuid": u})
	}
	var fields []map[string]any
	for _, fl := range t.Fields {
		fields = append(fields, map[string]any{"name": fl.Name, "type": fl.Type, "submitter_uuid": uuid[fl.Role], "required": true})
	}
	return map[string]any{"id": t.ID, "name": t.Name, "submitters": subs, "fields": fields, "documents": []any{}}
}

func (f *DocuSealServer) listTemplates(w http.ResponseWriter, r *http.Request) {
	var ids []int64
	for id := range f.templates {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] > ids[j] })
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= zero {
		limit = ten
	}
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), ten, sixtyFourBits)
	var data []map[string]any
	var last int64
	for _, id := range ids {
		if after > zero && id >= after {
			continue
		}
		if len(data) == limit {
			break
		}
		data = append(data, templateJSON(f.templates[id]))
		last = id
	}
	next := any(nil)
	if len(data) == limit && last > zero {
		next = last
	}
	if data == nil {
		data = []map[string]any{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data, "pagination": map[string]any{"count": len(data), "next": next}})
}

func str(m map[string]any, k string) string {
	switch v := m[k].(type) {
	case string:
		return v
	case json.Number:
		return v.String()
	}
	return ""
}

func (f *DocuSealServer) submitters(body map[string]any, roles []string) ([]*ServerSubmitter, string) {
	allowed := map[string]bool{}
	for _, r := range roles {
		allowed[r] = true
	}
	list, _ := body["submitters"].([]any)
	if len(list) == zero {
		return nil, "submitters are required"
	}
	var out []*ServerSubmitter
	seen := map[string]bool{}
	for _, it := range list {
		m, _ := it.(map[string]any)
		role := str(m, "role")
		if roles != nil && !allowed[role] {
			return nil, "Unknown submitter role: " + role
		}
		if seen[role] {
			return nil, "Duplicate submitter role: " + role
		}
		seen[role] = true
		if str(m, "email") == "" && str(m, "phone") == "" {
			return nil, "Email or phone is required"
		}
		if send, _ := m["send_email"].(bool); send {
			return nil, "This fake expects send_email false"
		}
		id := f.next()
		sub := &ServerSubmitter{ID: id, Role: role, Name: str(m, "name"), Email: str(m, "email"), Phone: str(m, "phone"), Status: "awaiting",
			Slug: "slug" + id, ExternalID: str(m, "external_id"), Values: map[string]string{}}
		fields, _ := m["fields"].([]any)
		for _, fv := range fields {
			fm, _ := fv.(map[string]any)
			sub.Values[str(fm, "name")] = str(fm, "default_value")
		}
		out = append(out, sub)
	}
	return out, ""
}

func (f *DocuSealServer) createFromTemplate(w http.ResponseWriter, body map[string]any, host string) {
	if send, _ := body["send_email"].(bool); send || body["send_email"] == nil {
		errorBody(w, http.StatusUnprocessableEntity, "This fake expects send_email false")
		return
	}
	id, _ := strconv.ParseInt(str(body, "template_id"), ten, sixtyFourBits)
	t, ok := f.templates[id]
	if !ok {
		errorBody(w, http.StatusUnprocessableEntity, "Template not found")
		return
	}
	subs, msg := f.submitters(body, t.Roles)
	if msg != "" {
		errorBody(w, http.StatusUnprocessableEntity, msg)
		return
	}
	s := &serverSub{ID: f.next(), Name: t.Name, Status: "pending", Source: "api", Order: orderOf(body), TemplateID: id,
		ExpireAt: str(body, "expire_at"), Submitters: subs}
	f.subs[s.ID] = s
	var out []map[string]any
	for _, sub := range subs {
		out = append(out, s.submitterJSON(sub, host))
	}
	writeJSON(w, http.StatusOK, out)
}

func orderOf(body map[string]any) string {
	if o := str(body, "order"); o != "" {
		return o
	}
	return "preserved"
}

func (f *DocuSealServer) createFromPDF(w http.ResponseWriter, body map[string]any, host string) {
	if !f.Pro {
		errorBody(w, http.StatusNotFound, "Not found")
		return
	}
	if send, _ := body["send_email"].(bool); send || body["send_email"] == nil {
		errorBody(w, http.StatusUnprocessableEntity, "This fake expects send_email false")
		return
	}
	docs, _ := body["documents"].([]any)
	if len(docs) != one {
		errorBody(w, http.StatusUnprocessableEntity, "Send one document")
		return
	}
	doc, _ := docs[zero].(map[string]any)
	file, err := base64.StdEncoding.DecodeString(str(doc, "file"))
	if err != nil || !bytes.HasPrefix(file, []byte("%PDF-")) {
		errorBody(w, http.StatusUnprocessableEntity, "The document isn't a PDF")
		return
	}
	subs, msg := f.submitters(body, nil)
	if msg != "" {
		errorBody(w, http.StatusUnprocessableEntity, msg)
		return
	}
	roles := map[string]bool{}
	for _, s := range subs {
		roles[s.Role] = true
	}
	var fields []map[string]any
	raw, _ := doc["fields"].([]any)
	for _, fv := range raw {
		fm, _ := fv.(map[string]any)
		if !roles[str(fm, "role")] {
			errorBody(w, http.StatusUnprocessableEntity, "Field role isn't a submitter: "+str(fm, "role"))
			return
		}
		areas, _ := fm["areas"].([]any)
		for _, av := range areas {
			am, _ := av.(map[string]any)
			page, _ := strconv.Atoi(str(am, "page"))
			if page < one {
				errorBody(w, http.StatusUnprocessableEntity, "Pages start at 1")
				return
			}
		}
		fields = append(fields, fm)
	}
	source := "pdf"
	if len(fields) == zero {
		// DocuSeal reads {{Field;role=Role}} text tags when no fields are given.
		if !bytes.Contains(file, []byte("{{")) {
			errorBody(w, http.StatusUnprocessableEntity, "The document has no fields and no text tags")
			return
		}
		source = "tags"
	}
	s := &serverSub{ID: f.next(), Name: str(body, "name"), Status: "pending", Source: source, Order: orderOf(body),
		ExpireAt: str(body, "expire_at"), Submitters: subs, Fields: fields, File: file}
	f.subs[s.ID] = s
	writeJSON(w, http.StatusOK, s.json(host))
}

func (s *serverSub) documents(host string) []map[string]any {
	return []map[string]any{{"name": s.Name, "url": host + "/file/" + s.ID + "/" + s.docKind() + ".pdf"}}
}

func (s *serverSub) docKind() string {
	if s.Status == "completed" {
		return "executed"
	}
	return "unsigned"
}

func (s *serverSub) submitterJSON(sub *ServerSubmitter, host string) map[string]any {
	out := map[string]any{"id": json.Number(sub.ID), "submission_id": json.Number(s.ID), "uuid": "uuid-" + sub.ID, "email": sub.Email,
		"slug": sub.Slug, "external_id": sub.ExternalID, "status": sub.Status, "role": sub.Role, "name": sub.Name, "embed_src": host + "/s/" + sub.Slug}
	if !sub.CompletedAt.IsZero() {
		out["completed_at"] = sub.CompletedAt.UTC().Format(time.RFC3339)
	}
	return out
}

func (s *serverSub) json(host string) map[string]any {
	var subs []map[string]any
	for _, sub := range s.Submitters {
		subs = append(subs, s.submitterJSON(sub, host))
	}
	out := map[string]any{"id": json.Number(s.ID), "name": s.Name, "status": s.Status, "source": s.Source, "submitters": subs,
		"documents": s.documents(host), "audit_log_url": nil, "combined_document_url": nil, "expire_at": s.ExpireAt}
	if s.Status == "completed" {
		out["audit_log_url"] = host + "/file/" + s.ID + "/audit.pdf"
		out["combined_document_url"] = host + "/file/" + s.ID + "/executed.pdf"
	}
	if s.Archived {
		out["archived_at"] = time.Now().UTC().Format(time.RFC3339)
	}
	return out
}

// PDFFor is the bytes the fake serves for one document kind of a submission.
func PDFFor(kind, id string) []byte {
	kind = strings.TrimSuffix(kind, ".pdf")
	return []byte("%PDF-1.4\n% synthetic " + kind + " document for DocuSeal submission " + id + "\n%%EOF\n")
}

func (s *serverSub) copy() ServerSubmission {
	out := ServerSubmission{ID: s.ID, Name: s.Name, Status: s.Status, Source: s.Source, Order: s.Order, TemplateID: s.TemplateID,
		ExpireAt: s.ExpireAt, Fields: s.Fields, File: append([]byte(nil), s.File...), Archived: s.Archived}
	for _, sub := range s.Submitters {
		c := *sub
		c.Values = map[string]string{}
		for k, v := range sub.Values {
			c.Values[k] = v
		}
		out.Submitters = append(out.Submitters, c)
	}
	return out
}

// Submissions returns every submission, oldest first.
func (f *DocuSealServer) Submissions() []ServerSubmission {
	f.mu.Lock()
	defer f.mu.Unlock()
	var ids []int
	for id := range f.subs {
		n, _ := strconv.Atoi(id)
		ids = append(ids, n)
	}
	sort.Ints(ids)
	var out []ServerSubmission
	for _, id := range ids {
		out = append(out, f.subs[strconv.Itoa(id)].copy())
	}
	return out
}

// Last returns the newest submission.
func (f *DocuSealServer) Last() ServerSubmission {
	all := f.Submissions()
	if len(all) == zero {
		return ServerSubmission{}
	}
	return all[len(all)-one]
}

// CallsTo returns the calls with method on path.
func (f *DocuSealServer) CallsTo(method, path string) []Call {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Call
	for _, c := range f.Calls {
		if c.Method == method && c.Path == path {
			out = append(out, c)
		}
	}
	return out
}

func (f *DocuSealServer) find(submission, role string) (*serverSub, *ServerSubmitter) {
	s := f.subs[submission]
	if s == nil {
		return nil, nil
	}
	for _, sub := range s.Submitters {
		if strings.EqualFold(sub.Role, role) {
			return s, sub
		}
	}
	return s, nil
}

func formEvent(event string, s *serverSub, sub *ServerSubmitter, at time.Time) []byte {
	b, _ := json.Marshal(map[string]any{"event_type": event, "timestamp": at.UTC().Format(time.RFC3339Nano),
		"data": map[string]any{"id": json.Number(sub.ID), "submission_id": json.Number(s.ID), "role": sub.Role, "email": sub.Email,
			"status": sub.Status, "submission": map[string]any{"id": json.Number(s.ID), "status": s.Status}}})
	return b
}

func submissionEvent(event string, s *serverSub, at time.Time) []byte {
	var subs []map[string]any
	for _, sub := range s.Submitters {
		subs = append(subs, map[string]any{"id": json.Number(sub.ID), "role": sub.Role, "status": sub.Status})
	}
	b, _ := json.Marshal(map[string]any{"event_type": event, "timestamp": at.UTC().Format(time.RFC3339Nano),
		"data": map[string]any{"id": json.Number(s.ID), "status": s.Status, "submitters": subs}})
	return b
}

// Sign marks role's submitter completed and returns the form.completed webhook body.
// When every submitter has signed the submission is completed too, as DocuSeal does.
func (f *DocuSealServer) Sign(submission, role string, at time.Time) []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, sub := f.find(submission, role)
	if sub == nil {
		return nil
	}
	sub.Status, sub.CompletedAt = "completed", at
	all := true
	for _, x := range s.Submitters {
		if x.Status != "completed" {
			all = false
		}
	}
	if all {
		s.Status = "completed"
	}
	return formEvent("form.completed", s, sub, at)
}

// Decline marks role's submitter declined and returns the form.declined body.
func (f *DocuSealServer) Decline(submission, role string, at time.Time) []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, sub := f.find(submission, role)
	if sub == nil {
		return nil
	}
	sub.Status, s.Status = "declined", "declined"
	return formEvent("form.declined", s, sub, at)
}

// Completed returns the submission.completed body (after every Sign).
func (f *DocuSealServer) Completed(submission string, at time.Time) []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return submissionEvent("submission.completed", f.subs[submission], at)
}

// Expire marks the submission expired and returns the submission.expired body.
func (f *DocuSealServer) Expire(submission string, at time.Time) []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.subs[submission]
	s.Status = "expired"
	return submissionEvent("submission.expired", s, at)
}

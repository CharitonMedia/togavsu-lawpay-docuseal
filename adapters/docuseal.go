package adapters

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// DocuSeal is the DocuSeal API as the module uses it (Unified's src/lib/docuseal-client.ts).
type DocuSeal interface {
	CreateSubmission(ctx context.Context, r SubmissionRequest) (Submission, error)
	Submission(ctx context.Context, id string) (Submission, error)
	FindSubmission(ctx context.Context, externalID string) (Submission, error)
	CurrentPDF(ctx context.Context, id string) ([]byte, error) // the agreement as sent, before signing
	CompletedPDF(ctx context.Context, id string) ([]byte, error)
	Archive(ctx context.Context, id string) error
	// Template reads the fee agreement template; Test connection uses it.
	Template(ctx context.Context, id int64) error
	// Templates lists the firm's DocuSeal templates (GET /api/templates).
	Templates(ctx context.Context) ([]Template, error)
	// TemplateDetail reads one template with its roles and fields.
	TemplateDetail(ctx context.Context, id int64) (Template, error)
	// CreateFromPDF sends an uploaded PDF with placed fields, or as-is when it carries
	// DocuSeal text tags (POST /api/submissions/pdf, DocuSeal Pro or cloud).
	CreateFromPDF(ctx context.Context, r PDFRequest) (Submission, error)
	// AuditPDF downloads the submission's audit trail.
	AuditPDF(ctx context.Context, id string) ([]byte, error)
}

// Template is a DocuSeal template: its roles (DocuSeal's submitters) and fields.
type Template struct {
	ID        int64           `json:"id"`
	Name      string          `json:"name"`
	Roles     []string        `json:"roles"`
	Fields    []TemplateField `json:"fields"`
	UpdatedAt string          `json:"-"`
}

// TemplateField is one field on a template and the role that fills it.
type TemplateField struct {
	Name string `json:"name"`
	Type string `json:"type"`
	Role string `json:"role"`
}

// PDFRequest sends one PDF. Fields empty means DocuSeal reads the file's text tags.
type PDFRequest struct {
	Name       string
	File       []byte
	Fields     []PlacedField
	Submitters []SubmitterRequest
	ExpireAt   time.Time
	// Order is "preserved" (in order) or "random" (all at once).
	Order string
}

// PlacedField is a field the sender placed: its type, its signer's role, and where it
// sits as fractions of the page, pages counted from 1.
type PlacedField struct {
	Name     string
	Type     string
	Role     string
	Required bool
	Areas    []Area
}

// Area is one placement of a field.
type Area struct {
	X, Y, W, H float64
	Page       int
}

// Submitter roles on the firm's fee agreement template.
const (
	RoleClient = "Client"
	RoleFirm   = "Firm"
)

// SubmissionRequest creates one submission from the template. ExpireAt zero means none.
type SubmissionRequest struct {
	TemplateID int64
	ExpireAt   time.Time
	Submitters []SubmitterRequest
	// Order is "preserved" (in order) or "random" (all at once); empty is DocuSeal's
	// own default, preserved, which the fee agreement keeps.
	Order string
}

// SubmitterRequest is one signer and the fields filled for them. Phone is optional.
type SubmitterRequest struct {
	Role, Name, Email, Phone string
	ExternalID               string
	SendEmail                bool
	Fields                   []Field
}

// Field is one prefilled template field.
type Field struct {
	Name, Value string
	ReadOnly    bool
}

// Submission is a DocuSeal submission.
type Submission struct {
	ID                  string
	Status              string
	Submitters          []Submitter
	AuditURL            string
	CombinedDocumentURL string
	ExpireAt            time.Time
	Archived            bool
}

// Submitter is one signer on a submission. SigningURL is DocuSeal's signing page for them.
type Submitter struct {
	ID, Role, Status, SigningURL string
	CompletedAt                  time.Time
}

// Completed reports whether DocuSeal shows the submission completed: its own status, or
// every submitter completed.
func (s Submission) Completed() bool {
	if strings.EqualFold(s.Status, "completed") {
		return true
	}
	if len(s.Submitters) == 0 {
		return false
	}
	for _, sub := range s.Submitters {
		if !strings.EqualFold(sub.Status, "completed") {
			return false
		}
	}
	return true
}

// Submitter returns the submitter with role.
func (s Submission) Submitter(role string) (Submitter, bool) {
	for _, sub := range s.Submitters {
		if strings.EqualFold(sub.Role, role) {
			return sub, true
		}
	}
	return Submitter{}, false
}

// DocuSealError is a non-2xx DocuSeal answer.
type DocuSealError struct {
	HTTPStatus int
	Message    string
}

func (e *DocuSealError) Error() string {
	return fmt.Sprintf("docuseal %d: %s", e.HTTPStatus, e.Message)
}

// DocuSealNotFound reports whether err is DocuSeal's 404.
func DocuSealNotFound(err error) bool {
	var de *DocuSealError
	return errors.As(err, &de) && de.HTTPStatus == http.StatusNotFound
}

// DocuSealHTTP is the live adapter: X-Auth-Token only on the docuseal_base_url host.
type DocuSealHTTP struct {
	Base, APIKey string
	HTTP         *http.Client
	// Logf logs download refusals without document URLs or credentials.
	Logf func(format string, args ...any)
}

// NewDocuSealHTTP builds the live adapter from settings.
func NewDocuSealHTTP(base, key string, c *http.Client) *DocuSealHTTP {
	if c == nil {
		c = http.DefaultClient
	}
	return &DocuSealHTTP{Base: strings.TrimRight(base, "/"), APIKey: key, HTTP: c}
}

func (d *DocuSealHTTP) raw(ctx context.Context, method, target string, body any) ([]byte, error) {
	return d.request(ctx, method, target, body, false)
}

func (d *DocuSealHTTP) download(ctx context.Context, target string) ([]byte, error) {
	return d.request(ctx, http.MethodGet, target, nil, true)
}

func (d *DocuSealHTTP) refuseDownload(reason string) error {
	err := errors.New("docuseal: document download refused: " + reason)
	logf := d.Logf
	if logf == nil {
		logf = log.Printf
	}
	logf("%s", err)
	return err
}

func (d *DocuSealHTTP) checkDownloadURL(target *url.URL) error {
	if target.Scheme != "https" {
		return d.refuseDownload("HTTPS is required")
	}
	if target.User != nil {
		return d.refuseDownload("URL credentials are not allowed")
	}
	base, err := url.Parse(d.Base)
	if err != nil || base.Hostname() == "" || target.Hostname() == "" {
		return d.refuseDownload("invalid DocuSeal base or document host")
	}
	host, baseHost := strings.ToLower(target.Hostname()), strings.ToLower(base.Hostname())
	if host == baseHost {
		return nil
	}
	if (baseHost == "api.docuseal.com" || baseHost == "api.docuseal.eu") &&
		(host == "docuseal.com" || host == "docuseal.eu") {
		return nil
	}
	return d.refuseDownload("host is outside the configured DocuSeal and allowed cloud file hosts")
}

func (d *DocuSealHTTP) request(ctx context.Context, method, target string, body any, downloading bool) ([]byte, error) {
	create := method == http.MethodPost && (target == "/api/submissions" || target == "/api/submissions/pdf")
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	if strings.HasPrefix(target, "/") {
		target = d.Base + target
	}
	req, err := http.NewRequestWithContext(ctx, method, target, rd)
	if err != nil {
		if downloading {
			return nil, d.refuseDownload("invalid document URL")
		}
		return nil, err
	}
	if create {
		// Never replay a submission body at a redirect or after a transport failure.
		req.GetBody = nil
	}
	if downloading {
		if err := d.checkDownloadURL(req.URL); err != nil {
			return nil, err
		}
	}
	// Reapply the base-host rule on every hop: net/http can otherwise copy this
	// custom header to other hosts, including a redirect from the API itself.
	setAuth := func(r *http.Request) {
		r.Header.Del("X-Auth-Token")
		if base, err := url.Parse(d.Base); err == nil && strings.EqualFold(base.Host, r.URL.Host) {
			r.Header.Set("X-Auth-Token", d.APIKey)
		}
	}
	setAuth(req)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	// Copy the client so its transport (including HTTPS_PROXY), existing time
	// limits and caller redirect policy are preserved without mutating it.
	client := *d.HTTP
	client.CheckRedirect = func(r *http.Request, via []*http.Request) error {
		if create {
			return http.ErrUseLastResponse
		}
		if downloading {
			if err := d.checkDownloadURL(r.URL); err != nil {
				return err
			}
		}
		setAuth(r)
		if d.HTTP.CheckRedirect != nil {
			return d.HTTP.CheckRedirect(r, via)
		}
		// Preserve net/http's default cap of ten redirects.
		if len(via) >= decimalBase {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		msg := resp.Status
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(out, &e) == nil && e.Error != "" {
			msg = e.Error
		}
		return nil, &DocuSealError{HTTPStatus: resp.StatusCode, Message: msg}
	}
	return out, nil
}

type dsSubmitter struct {
	ID           json.Number `json:"id"`
	SubmissionID json.Number `json:"submission_id"`
	Role         string      `json:"role"`
	Status       string      `json:"status"`
	EmbedSrc     string      `json:"embed_src"`
	Slug         string      `json:"slug"`
	ExternalID   string      `json:"external_id"`
	CompletedAt  string      `json:"completed_at"`
}

type dsSubmission struct {
	ID                  json.Number   `json:"id"`
	Status              string        `json:"status"`
	Submitters          []dsSubmitter `json:"submitters"`
	AuditLogURL         string        `json:"audit_log_url"`
	CombinedDocumentURL string        `json:"combined_document_url"`
	ExpireAt            string        `json:"expire_at"`
	ArchivedAt          string        `json:"archived_at"`
	Documents           []struct {
		URL string `json:"url"`
	} `json:"documents"`
}

func (s dsSubmission) submission() Submission {
	out := Submission{ID: s.ID.String(), Status: s.Status, AuditURL: s.AuditLogURL, CombinedDocumentURL: s.CombinedDocumentURL,
		Archived: s.ArchivedAt != ""}
	if t, err := time.Parse(time.RFC3339, s.ExpireAt); err == nil {
		out.ExpireAt = t
	}
	for _, sub := range s.Submitters {
		completed, _ := time.Parse(time.RFC3339Nano, sub.CompletedAt)
		out.Submitters = append(out.Submitters, Submitter{ID: sub.ID.String(), Role: sub.Role, Status: sub.Status,
			SigningURL: sub.EmbedSrc, CompletedAt: completed.UTC()})
	}
	return out
}

// CreateSubmission creates the submission. DocuSeal answers either an array of submitters
// or an object with submitters; both shapes are read.
func (d *DocuSealHTTP) CreateSubmission(ctx context.Context, r SubmissionRequest) (Submission, error) {
	type field struct {
		Name     string `json:"name"`
		Value    string `json:"default_value"`
		ReadOnly bool   `json:"readonly"`
	}
	type submitter struct {
		Role       string  `json:"role"`
		Name       string  `json:"name"`
		Email      string  `json:"email"`
		Phone      string  `json:"phone,omitempty"`
		ExternalID string  `json:"external_id,omitempty"`
		SendEmail  bool    `json:"send_email"`
		Fields     []field `json:"fields,omitempty"`
	}
	body := map[string]any{"template_id": r.TemplateID, "send_email": false}
	if !r.ExpireAt.IsZero() {
		body["expire_at"] = r.ExpireAt.UTC().Format(time.RFC3339)
	}
	if r.Order != "" {
		body["order"] = r.Order
	}
	var subs []submitter
	for _, s := range r.Submitters {
		sub := submitter{Role: s.Role, Name: s.Name, Email: s.Email, Phone: s.Phone, SendEmail: s.SendEmail, ExternalID: s.ExternalID}
		for _, f := range s.Fields {
			sub.Fields = append(sub.Fields, field{Name: f.Name, Value: f.Value, ReadOnly: f.ReadOnly})
		}
		subs = append(subs, sub)
	}
	body["submitters"] = subs
	raw, err := d.raw(ctx, http.MethodPost, "/api/submissions", body)
	if err != nil {
		return Submission{}, err
	}
	return parseCreated(raw)
}

func parseCreated(raw []byte) (Submission, error) {
	var list []dsSubmitter
	if err := json.Unmarshal(raw, &list); err == nil {
		if len(list) == 0 {
			return Submission{}, errors.New("docuseal: the submission came back with no submitters")
		}
		s := dsSubmission{ID: list[0].SubmissionID, Submitters: list}
		return s.submission(), nil
	}
	var obj dsSubmission
	if err := json.Unmarshal(raw, &obj); err != nil {
		return Submission{}, err
	}
	if obj.ID == "" && len(obj.Submitters) > 0 {
		obj.ID = obj.Submitters[0].SubmissionID
	}
	return obj.submission(), nil
}

// Submission reads one submission.
func (d *DocuSealHTTP) Submission(ctx context.Context, id string) (Submission, error) {
	raw, err := d.raw(ctx, http.MethodGet, "/api/submissions/"+url.PathEscape(id), nil)
	if err != nil {
		return Submission{}, err
	}
	var s dsSubmission
	if err := json.Unmarshal(raw, &s); err != nil {
		return Submission{}, err
	}
	return s.submission(), nil
}

// FindSubmission resolves the external ID carried by the first submitter at creation.
// A successful lookup with no matching submitter returns an empty submission.
func (d *DocuSealHTTP) FindSubmission(ctx context.Context, externalID string) (Submission, error) {
	q := url.Values{"external_id": {externalID}}
	raw, err := d.raw(ctx, http.MethodGet, "/api/submitters?"+q.Encode(), nil)
	if err != nil {
		return Submission{}, err
	}
	var page struct {
		Data []dsSubmitter `json:"data"`
	}
	if err := json.Unmarshal(raw, &page); err != nil {
		return Submission{}, err
	}
	if page.Data == nil {
		return Submission{}, errors.New("docuseal: invalid submitter list")
	}
	var id string
	for _, sub := range page.Data {
		if sub.ExternalID != externalID || sub.SubmissionID == "" || (id != "" && sub.SubmissionID.String() != id) {
			return Submission{}, errors.New("docuseal: inconsistent external ID lookup")
		}
		id = sub.SubmissionID.String()
	}
	if id == "" {
		return Submission{}, nil
	}
	sub, err := d.Submission(ctx, id)
	if err == nil && sub.ID != id {
		return Submission{}, errors.New("docuseal: lookup returned a different submission")
	}
	return sub, err
}

// CurrentPDF downloads the first document of the submission as it stands.
func (d *DocuSealHTTP) CurrentPDF(ctx context.Context, id string) ([]byte, error) {
	raw, err := d.raw(ctx, http.MethodGet, "/api/submissions/"+url.PathEscape(id)+"/documents", nil)
	if err != nil {
		return nil, err
	}
	var s dsSubmission
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, err
	}
	if len(s.Documents) == 0 || s.Documents[0].URL == "" {
		return nil, errors.New("docuseal: the submission has no document")
	}
	return d.download(ctx, s.Documents[0].URL)
}

// CompletedPDF downloads the combined document, else the first document.
func (d *DocuSealHTTP) CompletedPDF(ctx context.Context, id string) ([]byte, error) {
	raw, err := d.raw(ctx, http.MethodGet, "/api/submissions/"+url.PathEscape(id), nil)
	if err != nil {
		return nil, err
	}
	var s dsSubmission
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, err
	}
	target := s.CombinedDocumentURL
	if target == "" && len(s.Documents) > 0 {
		target = s.Documents[0].URL
	}
	if target == "" {
		return nil, errors.New("docuseal: the submission has no completed document")
	}
	return d.download(ctx, target)
}

// Archive archives the submission.
func (d *DocuSealHTTP) Archive(ctx context.Context, id string) error {
	_, err := d.raw(ctx, http.MethodDelete, "/api/submissions/"+url.PathEscape(id), nil)
	return err
}

// Template reads the template.
func (d *DocuSealHTTP) Template(ctx context.Context, id int64) error {
	_, err := d.raw(ctx, http.MethodGet, "/api/templates/"+strconv.FormatInt(id, decimalBase), nil)
	return err
}

type dsTemplate struct {
	ID         json.Number `json:"id"`
	Name       string      `json:"name"`
	UpdatedAt  string      `json:"updated_at"`
	Submitters []struct {
		Name string `json:"name"`
		UUID string `json:"uuid"`
	} `json:"submitters"`
	Fields []struct {
		Name          string `json:"name"`
		Type          string `json:"type"`
		SubmitterUUID string `json:"submitter_uuid"`
	} `json:"fields"`
}

func (t dsTemplate) template() Template {
	id, _ := strconv.ParseInt(t.ID.String(), decimalBase, sixtyFour)
	out := Template{ID: id, Name: t.Name, Roles: []string{}, Fields: []TemplateField{}, UpdatedAt: t.UpdatedAt}
	roles := map[string]string{}
	for _, s := range t.Submitters {
		out.Roles = append(out.Roles, s.Name)
		roles[s.UUID] = s.Name
	}
	for _, f := range t.Fields {
		out.Fields = append(out.Fields, TemplateField{Name: f.Name, Type: f.Type, Role: roles[f.SubmitterUUID]})
	}
	return out
}

// Templates lists every template, following DocuSeal's pagination (pagination.next is
// the id to pass as after).
func (d *DocuSealHTTP) Templates(ctx context.Context) ([]Template, error) {
	out := []Template{}
	after := ""
	for {
		q := url.Values{"limit": {strconv.Itoa(templatePage)}}
		if after != "" {
			q.Set("after", after)
		}
		raw, err := d.raw(ctx, http.MethodGet, "/api/templates?"+q.Encode(), nil)
		if err != nil {
			return nil, err
		}
		var page struct {
			Data       []dsTemplate `json:"data"`
			Pagination struct {
				Next json.Number `json:"next"`
			} `json:"pagination"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			return nil, err
		}
		for _, t := range page.Data {
			out = append(out, t.template())
		}
		next := page.Pagination.Next.String()
		if len(page.Data) == zero || next == "" || next == after {
			return out, nil
		}
		after = next
	}
}

// TemplateDetail reads one template.
func (d *DocuSealHTTP) TemplateDetail(ctx context.Context, id int64) (Template, error) {
	raw, err := d.raw(ctx, http.MethodGet, "/api/templates/"+strconv.FormatInt(id, decimalBase), nil)
	if err != nil {
		return Template{}, err
	}
	var t dsTemplate
	if err := json.Unmarshal(raw, &t); err != nil {
		return Template{}, err
	}
	return t.template(), nil
}

// CreateFromPDF posts /api/submissions/pdf with the file in base64. send_email is always
// false: the firm sends every link itself.
func (d *DocuSealHTTP) CreateFromPDF(ctx context.Context, r PDFRequest) (Submission, error) {
	type area struct {
		X    float64 `json:"x"`
		Y    float64 `json:"y"`
		W    float64 `json:"w"`
		H    float64 `json:"h"`
		Page int     `json:"page"`
	}
	type field struct {
		Name     string `json:"name"`
		Type     string `json:"type"`
		Role     string `json:"role"`
		Required bool   `json:"required"`
		Areas    []area `json:"areas"`
	}
	type document struct {
		Name   string  `json:"name"`
		File   string  `json:"file"`
		Fields []field `json:"fields,omitempty"`
	}
	type submitter struct {
		Role       string `json:"role"`
		Name       string `json:"name"`
		Email      string `json:"email"`
		Phone      string `json:"phone,omitempty"`
		ExternalID string `json:"external_id,omitempty"`
		SendEmail  bool   `json:"send_email"`
	}
	doc := document{Name: r.Name, File: base64.StdEncoding.EncodeToString(r.File)}
	for _, f := range r.Fields {
		pf := field{Name: f.Name, Type: f.Type, Role: f.Role, Required: f.Required}
		for _, a := range f.Areas {
			pf.Areas = append(pf.Areas, area{X: a.X, Y: a.Y, W: a.W, H: a.H, Page: a.Page})
		}
		doc.Fields = append(doc.Fields, pf)
	}
	var subs []submitter
	for _, s := range r.Submitters {
		subs = append(subs, submitter{Role: s.Role, Name: s.Name, Email: s.Email, Phone: s.Phone, ExternalID: s.ExternalID, SendEmail: false})
	}
	body := map[string]any{"name": r.Name, "documents": []document{doc}, "submitters": subs, "send_email": false}
	if r.Order != "" {
		body["order"] = r.Order
	}
	if !r.ExpireAt.IsZero() {
		body["expire_at"] = r.ExpireAt.UTC().Format(time.RFC3339)
	}
	raw, err := d.raw(ctx, http.MethodPost, "/api/submissions/pdf", body)
	if err != nil {
		return Submission{}, err
	}
	return parseCreated(raw)
}

// AuditPDF downloads the submission's audit log.
func (d *DocuSealHTTP) AuditPDF(ctx context.Context, id string) ([]byte, error) {
	s, err := d.Submission(ctx, id)
	if err != nil {
		return nil, err
	}
	if s.AuditURL == "" {
		return nil, errors.New("docuseal: the submission has no audit trail")
	}
	return d.download(ctx, s.AuditURL)
}

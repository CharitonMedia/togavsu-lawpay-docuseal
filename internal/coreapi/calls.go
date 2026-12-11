package coreapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
)

// ViewerInfo is the core's answer to context-token verification.
type ViewerInfo struct {
	UserID   string   `json:"viewer_user_id"`
	Roles    []string `json:"roles"`
	Module   string   `json:"module"`
	MatterID *string  `json:"matter_id"`
	// ContactID is a client viewer's linked contact. The core's verify answer doesn't
	// carry it, so the module reads it with MyContact (getMeContact).
	ContactID string `json:"contact_id"`
}

// Has reports whether the viewer holds any of roles.
func (v ViewerInfo) Has(roles ...string) bool {
	for _, have := range v.Roles {
		for _, want := range roles {
			if have == want {
				return true
			}
		}
	}
	return false
}

// Client reports whether the viewer is a client-only user.
func (v ViewerInfo) Client() bool {
	return v.Has("client") && !v.Has("admin", "attorney", "staff", "accountant")
}

// Matter returns the context's matter id, or "".
func (v ViewerInfo) Matter() string {
	if v.MatterID == nil {
		return ""
	}
	return *v.MatterID
}

// Verify checks a frame's context token.
func (c *Client) Verify(ctx context.Context, token string) (ViewerInfo, error) {
	var v ViewerInfo
	err := c.Do(ctx, http.MethodPost, Path("/api/v1/modules", c.Module, "context-tokens", "verify"), Viewer(token), nil, &v)
	return v, err
}

// MyContact reads a client viewer's linked contact (getMeContact, profile:read).
func (c *Client) MyContact(ctx context.Context, a Auth) (string, error) {
	var out struct {
		ContactID string `json:"contact_id"`
	}
	err := c.Do(ctx, http.MethodGet, "/api/v1/me/contact", a, nil, &out)
	return out.ContactID, err
}

// SettingValue is one module setting as the module's own token reads it (secrets included).
type SettingValue struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// Settings reads the module's settings.
func (c *Client) Settings(ctx context.Context) (map[string]string, error) {
	var rows []SettingValue
	if err := c.Do(ctx, http.MethodGet, Path("/api/v1/modules", c.Module, "settings"), Service, nil, &rows); err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, r := range rows {
		out[r.Key] = r.Value
	}
	return out, nil
}

// Matter is the core matter fields the module reads.
type Matter struct {
	ID                        string  `json:"id"`
	Number                    string  `json:"number"`
	Name                      string  `json:"name"`
	Status                    string  `json:"status"`
	CaseNumber                string  `json:"case_number"`
	BillingType               *string `json:"billing_type"`
	FlatFeeCents              *int64  `json:"flat_fee_cents"`
	ResponsibleAttorneyUserID *string `json:"responsible_attorney_user_id"`
	PracticeAreaID            *string `json:"practice_area_id"`
}

// GetMatter reads a matter.
func (c *Client) GetMatter(ctx context.Context, a Auth, id string) (Matter, error) {
	var m Matter
	err := c.Do(ctx, http.MethodGet, Path("/api/v1/matters", id), a, nil, &m)
	return m, err
}

// PatchMatter changes matter fields.
func (c *Client) PatchMatter(ctx context.Context, a Auth, id string, fields map[string]any) (Matter, error) {
	var m Matter
	err := c.Do(ctx, http.MethodPatch, Path("/api/v1/matters", id), a, fields, &m)
	return m, err
}

// Party is a matter party.
type Party struct {
	ID        string `json:"id"`
	MatterID  string `json:"matter_id"`
	ContactID string `json:"contact_id"`
	Role      string `json:"role"`
	Primary   bool   `json:"primary"`
}

type page[T any] struct {
	Data []T `json:"data"`
}

// Parties lists a matter's parties.
func (c *Client) Parties(ctx context.Context, a Auth, matter string) ([]Party, error) {
	var p page[Party]
	err := c.Do(ctx, http.MethodGet, "/api/v1/matter-parties?"+url.Values{"matter_id": {matter}}.Encode(), a, nil, &p)
	return p.Data, err
}

// ClientParty returns the matter's primary client party, or the first client party.
func (c *Client) ClientParty(ctx context.Context, a Auth, matter string) (string, error) {
	ps, err := c.Parties(ctx, a, matter)
	if err != nil {
		return "", err
	}
	first := ""
	for _, p := range ps {
		if p.Role != "client" {
			continue
		}
		if p.Primary {
			return p.ContactID, nil
		}
		if first == "" {
			first = p.ContactID
		}
	}
	return first, nil
}

// FeeAgreement is the core fee agreement.
type FeeAgreement struct {
	ID                  string  `json:"id"`
	MatterID            string  `json:"matter_id"`
	FeeType             string  `json:"fee_type"`
	AmountCents         *int64  `json:"amount_cents"`
	ServicesDescription string  `json:"services_description"`
	Status              string  `json:"status"`
	SignedOn            *string `json:"signed_on"`
	VoidReason          string  `json:"void_reason"`
	SignedFileID        *string `json:"signed_file_id"`
}

// FeeAgreements lists a matter's fee agreements.
func (c *Client) FeeAgreements(ctx context.Context, a Auth, matter string) ([]FeeAgreement, error) {
	var p page[FeeAgreement]
	err := c.Do(ctx, http.MethodGet, "/api/v1/fee-agreements?"+url.Values{"matter_id": {matter}}.Encode(), a, nil, &p)
	return p.Data, err
}

// GetFeeAgreement reads one.
func (c *Client) GetFeeAgreement(ctx context.Context, a Auth, id string) (FeeAgreement, error) {
	var f FeeAgreement
	err := c.Do(ctx, http.MethodGet, Path("/api/v1/fee-agreements", id), a, nil, &f)
	return f, err
}

// CreateFeeAgreement creates a draft.
func (c *Client) CreateFeeAgreement(ctx context.Context, a Auth, body map[string]any) (FeeAgreement, error) {
	var f FeeAgreement
	err := c.Do(ctx, http.MethodPost, "/api/v1/fee-agreements", a, body, &f)
	return f, err
}

// PatchFeeAgreement changes one.
func (c *Client) PatchFeeAgreement(ctx context.Context, a Auth, id string, body map[string]any) (FeeAgreement, error) {
	var f FeeAgreement
	err := c.Do(ctx, http.MethodPatch, Path("/api/v1/fee-agreements", id), a, body, &f)
	return f, err
}

// Contact is the core contact fields the module reads.
type Contact struct {
	ID               string `json:"id"`
	Kind             string `json:"kind"`
	GivenName        string `json:"given_name"`
	FamilyName       string `json:"family_name"`
	OrganizationName string `json:"organization_name"`
	FullName         string `json:"full_name"`
}

// Name is the contact's display name.
func (c Contact) Name() string {
	switch {
	case c.FullName != "":
		return c.FullName
	case c.Kind == "organization" && c.OrganizationName != "":
		return c.OrganizationName
	}
	n := c.GivenName
	if c.FamilyName != "" {
		if n != "" {
			n += " "
		}
		n += c.FamilyName
	}
	return n
}

// GetContact reads a contact.
func (c *Client) GetContact(ctx context.Context, a Auth, id string) (Contact, error) {
	var ct Contact
	err := c.Do(ctx, http.MethodGet, Path("/api/v1/contacts", id), a, nil, &ct)
	return ct, err
}

// ContactEmail, ContactPhone and ContactAddress are the contact detail rows.
type ContactEmail struct {
	Email       string  `json:"email"`
	Primary     bool    `json:"primary"`
	EffectiveTo *string `json:"effective_to"`
}

// ContactPhone is a phone row.
type ContactPhone struct {
	E164        string  `json:"e164"`
	Primary     bool    `json:"primary"`
	EffectiveTo *string `json:"effective_to"`
}

// ContactAddress is an address row.
type ContactAddress struct {
	Line1       string  `json:"line1"`
	Line2       string  `json:"line2"`
	City        string  `json:"city"`
	Region      string  `json:"region"`
	PostalCode  string  `json:"postal_code"`
	Primary     bool    `json:"primary"`
	EffectiveTo *string `json:"effective_to"`
}

// Details are a contact's current primary email, phone and address, read at send time.
// Phones are all of the contact's current phone numbers, the primary one included.
type Details struct {
	Email, Phone string
	Phones       []string
	Address      ContactAddress
}

// current is true for a detail row with no end: the core writes "" there, and null is
// read the same way.
func current(effectiveTo *string) bool {
	return effectiveTo == nil || *effectiveTo == ""
}

// ContactDetails reads a contact's current primary email, phone and address, and every
// current phone number.
func (c *Client) ContactDetails(ctx context.Context, a Auth, contact string) (Details, error) {
	q := "?" + url.Values{"contact_id": {contact}}.Encode()
	var d Details
	var emails page[ContactEmail]
	if err := c.Do(ctx, http.MethodGet, "/api/v1/contact-emails"+q, a, nil, &emails); err != nil {
		return d, err
	}
	for _, e := range emails.Data {
		if current(e.EffectiveTo) && (e.Primary || d.Email == "") {
			d.Email = e.Email
		}
	}
	var phones page[ContactPhone]
	if err := c.Do(ctx, http.MethodGet, "/api/v1/contact-phones"+q, a, nil, &phones); err != nil {
		return d, err
	}
	for _, p := range phones.Data {
		if !current(p.EffectiveTo) {
			continue
		}
		d.Phones = append(d.Phones, p.E164)
		if p.Primary || d.Phone == "" {
			d.Phone = p.E164
		}
	}
	var addrs page[ContactAddress]
	if err := c.Do(ctx, http.MethodGet, "/api/v1/contact-addresses"+q, a, nil, &addrs); err != nil {
		return d, err
	}
	found := false
	for _, ad := range addrs.Data {
		if current(ad.EffectiveTo) && (ad.Primary || !found) {
			d.Address, found = ad, true
		}
	}
	return d, nil
}

// ClientAccess is a client's portal access (CORE-14).
type ClientAccess struct {
	UserID string `json:"user_id"`
	Active bool   `json:"active"`
}

// GetClientAccess reads a contact's portal access; a contact with none is 404.
func (c *Client) GetClientAccess(ctx context.Context, a Auth, contact string) (ClientAccess, error) {
	var ca ClientAccess
	err := c.Do(ctx, http.MethodGet, "/api/v1/client-access?"+url.Values{"contact_id": {contact}}.Encode(), a, nil, &ca)
	return ca, err
}

// File is a core file record.
type File struct {
	ID               string  `json:"id"`
	MatterID         *string `json:"matter_id"`
	Name             string  `json:"name"`
	Status           *string `json:"status"`
	SharedWithClient bool    `json:"shared_with_client"`
}

// StoreFile uploads data and publishes it as a file on the matter: createFileUpload,
// putFileChunk, completeFileUpload, publishFile. a is the viewer (the unsigned copy at Send)
// or a file publication grant (the signed copy from the webhook).
func (c *Client) StoreFile(ctx context.Context, a Auth, matter, name, mediaType string, data []byte, shared bool) (File, error) {
	stageAuth := a
	stageAuth.Idempotency = ""
	up, err := c.StageFile(ctx, stageAuth, matter, name, mediaType, data)
	if err != nil {
		return File{}, err
	}
	return c.PublishFile(ctx, a, up, matter, name, shared, false)
}

// StageFile uploads and verifies bytes without creating a matter file.
func (c *Client) StageFile(ctx context.Context, a Auth, matter, name, mediaType string, data []byte) (string, error) {
	sum := sha256.Sum256(data)
	var up struct {
		ID string `json:"id"`
	}
	if err := c.Do(ctx, http.MethodPost, "/api/v1/file-uploads", a, map[string]any{"file_name": name, "matter_id": matter,
		"media_type": mediaType, "size_bytes": len(data), "sha256": hex.EncodeToString(sum[:])}, &up); err != nil {
		return "", err
	}
	rng := fmt.Sprintf("bytes 0-%d/%d", len(data)-1, len(data))
	if err := c.DoRaw(ctx, http.MethodPut, Path("/api/v1/file-uploads", up.ID), a, bytes.NewReader(data), "application/octet-stream",
		map[string]string{"Content-Range": rng}, nil); err != nil {
		return "", err
	}
	if err := c.Do(ctx, http.MethodPost, Path("/api/v1/file-uploads", up.ID, "complete"), a, nil, nil); err != nil {
		return "", err
	}
	return up.ID, nil
}

// PublishFile publishes a staged upload. Core replays the same file for a published upload.
func (c *Client) PublishFile(ctx context.Context, a Auth, upload, matter, name string, shared, attorneyOnly bool) (File, error) {
	return c.PublishFileFor(ctx, a, upload, matter, name, "", shared, attorneyOnly)
}

// PublishFileFor can credit the staff user who requested a service publication.
func (c *Client) PublishFileFor(ctx context.Context, a Auth, upload, matter, name, author string, shared, attorneyOnly bool) (File, error) {
	var f File
	publish := map[string]any{"upload_id": upload, "matter_id": matter, "name": name, "shared_with_client": shared}
	if attorneyOnly {
		publish["attorney_only"] = true
	}
	if author != "" {
		publish["on_behalf_of_user_id"] = author
	}
	err := c.Do(ctx, http.MethodPost, "/api/v1/files", a, publish, &f)
	return f, err
}

// UnshareFile removes a matter file from client access.
func (c *Client) UnshareFile(ctx context.Context, a Auth, id string) error {
	return c.Do(ctx, http.MethodPatch, Path("/api/v1/files", id), a, map[string]bool{"shared_with_client": false}, nil)
}

// FileGrant asks for a background publication grant on matter (delivered on
// file.background_authorized).
func (c *Client) FileGrant(ctx context.Context, matter string) error {
	return c.Do(ctx, http.MethodPost, "/api/v1/files/publication-grants", Service,
		map[string]any{"assignment": "matter", "matter_id": matter, "source": "importer"}, nil)
}

// FileStatus marks a file's status.
func (c *Client) FileStatus(ctx context.Context, a Auth, id, status string) (File, error) {
	var f File
	err := c.Do(ctx, http.MethodPost, Path("/api/v1/files", id, "status"), a, map[string]string{"status": status}, &f)
	return f, err
}

// GetFile reads a file.
func (c *Client) GetFile(ctx context.Context, a Auth, id string) (File, error) {
	var f File
	err := c.Do(ctx, http.MethodGet, Path("/api/v1/files", id), a, nil, &f)
	return f, err
}

// Event appends a timeline event.
func (c *Client) Event(ctx context.Context, a Auth, action, recordType, recordID, matter, summary string, clientVisible bool) error {
	return c.Do(ctx, http.MethodPost, "/api/v1/events", a, map[string]any{"action": action, "record_type": recordType,
		"record_id": recordID, "matter_id": matter, "summary": summary, "client_visible": clientVisible}, nil)
}

// Notify sends a notification to an audience on a matter (CORE-03). matter may be empty for
// the admins audience.
func (c *Client) Notify(ctx context.Context, a Auth, kind, title, link, audience, matter string) error {
	// The core takes the full kind: the module id, a dot and the manifest's kind (CORE-03).
	body := map[string]any{"kind": c.Module + "." + kind, "title": title, "link": link, "audience": audience}
	if matter != "" {
		body["matter_id"] = matter
	}
	return c.Do(ctx, http.MethodPost, "/api/v1/notifications", a, body, nil)
}

// MailResult is one recipient's result from module mail.
type MailResult struct {
	ContactID string `json:"contact_id"`
	UserID    string `json:"user_id"`
	Status    string `json:"status"`
	Error     string `json:"error"`
}

// Mail sends mail to parties on a matter through system mail (CORE-04). The core resolves
// the address and never returns it.
func (c *Client) Mail(ctx context.Context, a Auth, matter string, contacts []string, subject, text, link string) ([]MailResult, error) {
	body := map[string]any{"matter_id": matter, "to_contact_ids": contacts, "subject": subject, "text": text}
	if link != "" {
		body["link_path"] = link
	}
	var out struct {
		Results []MailResult `json:"results"`
	}
	err := c.Do(ctx, http.MethodPost, "/api/v1/mail/messages", a, body, &out)
	return out.Results, err
}

// BooksProfile is the firm's books profile (CORE-02).
type BooksProfile struct {
	FirmName string `json:"firm_name"`
	TimeZone string `json:"time_zone"`
}

// GetBooksProfile reads it.
func (c *Client) GetBooksProfile(ctx context.Context) (BooksProfile, error) {
	var p BooksProfile
	err := c.Do(ctx, http.MethodGet, "/api/v1/books/profile", Service, nil, &p)
	return p, err
}

// Itoa formats an int64 for a query.
func Itoa(v int64) string { return strconv.FormatInt(v, decimalBase) }

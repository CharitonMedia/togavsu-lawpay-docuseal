package fakecore

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

type request struct {
	c          *Core
	r          *http.Request
	body       []byte
	params     map[string]string
	caller     caller
	deliveries []delivery
}

func (q *request) decode(v any) error {
	if len(q.body) == 0 {
		return nil
	}
	if err := json.Unmarshal(q.body, v); err != nil {
		return perr(http.StatusBadRequest, "bad_request", err.Error())
	}
	return nil
}

func (q *request) query(k string) string { return q.r.URL.Query().Get(k) }

type handler func(q *request) (int, any, error)

type route struct {
	method, pattern, op string
	fn                  handler
}

var routes []route

func init() {
	routes = []route{
		{"GET", "/api/v1/modules/{module}/settings", "getModuleSettings", (*request).settings},
		{"POST", "/api/v1/modules/{module}/context-tokens/verify", "verifyContextToken", (*request).verify},
		{"GET", "/api/v1/modules/{module}/views/{view}", "readModuleView", (*request).view},
		{"GET", "/api/v1/matters/{id}", "getMatter", (*request).getMatter},
		{"PATCH", "/api/v1/matters/{id}", "updateMatter", (*request).patchMatter},
		{"GET", "/api/v1/matter-parties", "listMatterParty", (*request).parties},
		{"GET", "/api/v1/fee-agreements", "listFeeAgreement", (*request).listFees},
		{"POST", "/api/v1/fee-agreements", "createFeeAgreement", (*request).createFee},
		{"GET", "/api/v1/fee-agreements/{id}", "getFeeAgreement", (*request).getFee},
		{"PATCH", "/api/v1/fee-agreements/{id}", "updateFeeAgreement", (*request).patchFee},
		{"GET", "/api/v1/contacts/{id}", "getContact", (*request).getContact},
		{"GET", "/api/v1/contact-emails", "listContactEmail", (*request).contactRows},
		{"GET", "/api/v1/contact-phones", "listContactPhone", (*request).contactRows},
		{"GET", "/api/v1/contact-addresses", "listContactAddress", (*request).contactRows},
		{"GET", "/api/v1/client-access", "getClientAccess", (*request).clientAccess},
		{"GET", "/api/v1/me/contact", "getMeContact", (*request).meContact},
		{"POST", "/api/v1/file-uploads", "createFileUpload", (*request).createUpload},
		{"PUT", "/api/v1/file-uploads/{id}", "putFileChunk", (*request).putChunk},
		{"POST", "/api/v1/file-uploads/{id}/complete", "completeFileUpload", (*request).completeUpload},
		{"POST", "/api/v1/files", "publishFile", (*request).publish},
		{"POST", "/api/v1/files/publication-grants", "issueFilePublicationGrant", (*request).fileGrant},
		{"GET", "/api/v1/files/{id}", "getFile", (*request).getFile},
		{"POST", "/api/v1/files/{id}/status", "markFileStatus", (*request).fileStatus},
		{"POST", "/api/v1/events", "createEvent", (*request).createEvent},
		{"POST", "/api/v1/notifications", "createNotification", (*request).notify},
		{"POST", "/api/v1/mail/messages", "sendModuleMail", (*request).mail},
		{"GET", "/api/v1/books/profile", "getBooksProfile", (*request).booksProfile},
	}
}

func match(method, path string) (route, map[string]string) {
	segs := strings.Split(strings.Trim(path, "/"), "/")
	for _, rt := range routes {
		if rt.method != method {
			continue
		}
		ps := strings.Split(strings.Trim(rt.pattern, "/"), "/")
		if len(ps) != len(segs) {
			continue
		}
		params := map[string]string{}
		ok := true
		for i, p := range ps {
			if strings.HasPrefix(p, "{") {
				params[strings.Trim(p, "{}")] = segs[i]
			} else if p != segs[i] {
				ok = false
				break
			}
		}
		if ok {
			return rt, params
		}
	}
	return route{op: "unknown " + method + " " + path}, nil
}

// ---- access ----

func (q *request) staff() bool {
	return q.caller.kind == "viewer" && q.caller.user.has("admin", "attorney", "staff", "accountant")
}

// canMatter applies the viewer's (or the books reader's) access to a matter: a client
// reaches only their matters; firm users and service calls reach every matter.
func (q *request) canMatter(id string) bool {
	m, ok := q.c.matters[id]
	if !ok {
		return false
	}
	if q.caller.kind == "viewer" && q.caller.user.client() {
		u := q.caller.user
		return m.ClientContact == u.ContactID && u.ContactID != ""
	}
	return true
}

func (q *request) viewerOrService() error {
	if q.caller.kind == "task" {
		return errScope
	}
	return nil
}

// ---- module ----

func (q *request) settings() (int, any, error) {
	var out []map[string]any
	for k, v := range q.c.settings {
		val := v
		if q.caller.kind == "viewer" && q.c.secretKey[k] {
			val = "Redacted"
		}
		out = append(out, map[string]any{"key": k, "value": val, "secret": q.c.secretKey[k]})
	}
	return http.StatusOK, out, nil
}

func (q *request) verify() (int, any, error) {
	if q.caller.kind != "viewer" {
		return 0, nil, perr(http.StatusUnauthorized, "unauthenticated", "no context token")
	}
	u := q.caller.user
	out := map[string]any{"viewer_user_id": u.ID, "roles": u.Roles, "module": ModuleID, "matter_id": nil}
	if q.caller.matter != "" {
		out["matter_id"] = q.caller.matter
	}
	return http.StatusOK, out, nil
}

// meContact is getMeContact: a client viewer's linked contact. As in the core, the
// verify answer doesn't carry it.
func (q *request) meContact() (int, any, error) {
	if q.caller.kind != "viewer" || !q.caller.user.client() {
		return 0, nil, errScope
	}
	if q.caller.user.ContactID == "" {
		return 0, nil, errNotFound
	}
	return http.StatusOK, map[string]any{"contact_id": q.caller.user.ContactID, "email": nil, "phone": nil, "address": nil}, nil
}

// view reads a published view inside the viewer's access, as the core does.
func (q *request) view() (int, any, error) {
	view := q.params["view"]
	if !q.c.scopes["views:"+ModuleID+"."+view+":read"] {
		return 0, nil, errForbidden
	}
	keys := map[string]string{"signature_requests": "file_id"}
	key, ok := keys[view]
	if !ok {
		return 0, nil, errNotFound
	}
	id := q.query("record_id")
	allowed := false
	switch view {
	case "signature_requests":
		f, ok := q.c.files[id]
		allowed = ok && q.canMatter(f.MatterID) && (!q.caller.user.client() || f.Shared)
	}
	if !allowed {
		return http.StatusOK, map[string]any{"data": []any{}}, nil
	}
	rows, err := q.c.viewDB.Query(`SELECT row_to_json(v) FROM `+view+` v WHERE `+key+` = $1`, id)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()
	out := []json.RawMessage{}
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return 0, nil, err
		}
		out = append(out, raw)
	}
	return http.StatusOK, map[string]any{"data": out}, rows.Err()
}

// ---- matters and contacts ----

func (q *request) matterOut(m *Matter) map[string]any {
	return map[string]any{"id": m.ID, "number": m.Number, "name": m.Name, "status": m.Status, "case_number": m.CaseNumber,
		"billing_type": m.BillingType, "flat_fee_cents": m.FlatFeeCents, "responsible_attorney_user_id": m.ResponsibleAttorney}
}

func (q *request) getMatter() (int, any, error) {
	if q.caller.kind != "viewer" || !q.canMatter(q.params["id"]) {
		return 0, nil, errNotFound
	}
	return http.StatusOK, q.matterOut(q.c.matters[q.params["id"]]), nil
}

func (q *request) patchMatter() (int, any, error) {
	if q.caller.kind != "viewer" || !q.canMatter(q.params["id"]) || q.caller.user.client() {
		return 0, nil, errNotFound
	}
	var body map[string]json.RawMessage
	if err := q.decode(&body); err != nil {
		return 0, nil, err
	}
	m := q.c.matters[q.params["id"]]
	if raw, ok := body["billing_type"]; ok {
		var s string
		_ = json.Unmarshal(raw, &s)
		m.BillingType = &s
	}
	if raw, ok := body["flat_fee_cents"]; ok {
		var n int64
		_ = json.Unmarshal(raw, &n)
		m.FlatFeeCents = &n
	}
	return http.StatusOK, q.matterOut(m), nil
}

func (q *request) parties() (int, any, error) {
	id := q.query("matter_id")
	if q.caller.kind != "viewer" || !q.canMatter(id) {
		return http.StatusOK, map[string]any{"data": []any{}}, nil
	}
	m := q.c.matters[id]
	return http.StatusOK, map[string]any{"data": []any{map[string]any{"id": "par_" + m.ID, "matter_id": m.ID, "contact_id": m.ClientContact,
		"role": "client", "primary": true}}}, nil
}

func (q *request) contactVisible(id string) bool {
	if q.caller.kind != "viewer" || !q.staff() {
		return false
	}
	for mid, m := range q.c.matters {
		if m.ClientContact == id && q.canMatter(mid) {
			return true
		}
	}
	return false
}

func (q *request) getContact() (int, any, error) {
	ct, ok := q.c.contacts[q.params["id"]]
	if !ok || !q.contactVisible(ct.ID) {
		return 0, nil, errNotFound
	}
	return http.StatusOK, map[string]any{"id": ct.ID, "kind": "person", "given_name": ct.Given, "family_name": ct.Family,
		"full_name": strings.TrimSpace(ct.Given + " " + ct.Family)}, nil
}

func (q *request) contactRows() (int, any, error) {
	ct, ok := q.c.contacts[q.query("contact_id")]
	if !ok || !q.contactVisible(ct.ID) {
		return http.StatusOK, map[string]any{"data": []any{}}, nil
	}
	var row map[string]any
	switch {
	case strings.HasSuffix(q.r.URL.Path, "emails"):
		if ct.Email == "" {
			return http.StatusOK, map[string]any{"data": []any{}}, nil
		}
		row = map[string]any{"email": ct.Email, "primary": true, "effective_to": ""}
	case strings.HasSuffix(q.r.URL.Path, "phones"):
		if ct.Phone == "" {
			return http.StatusOK, map[string]any{"data": []any{}}, nil
		}
		row = map[string]any{"e164": ct.Phone, "primary": true, "effective_to": ""}
	default:
		row = map[string]any{"line1": ct.Line1, "line2": ct.Line2, "city": ct.City, "region": ct.Region, "postal_code": ct.Postal,
			"primary": true, "effective_to": ""}
	}
	return http.StatusOK, map[string]any{"data": []any{row}}, nil
}

func (q *request) clientAccess() (int, any, error) {
	if q.caller.kind != "viewer" || !q.caller.user.has("admin", "attorney", "staff") {
		return 0, nil, errScope
	}
	a, ok := q.c.access[q.query("contact_id")]
	if !ok {
		return 0, nil, errNotFound
	}
	return http.StatusOK, map[string]any{"user_id": a.UserID, "active": a.Active}, nil
}

// ---- fee agreements (CORE-25) ----

func feeOut(f *FeeAgreement) map[string]any {
	out := map[string]any{"id": f.ID, "matter_id": f.MatterID, "fee_type": f.FeeType, "amount_cents": f.AmountCents,
		"services_description": f.Description, "status": f.Status, "void_reason": f.VoidReason, "signed_on": nil, "signed_file_id": nil}
	if f.SignedOn != "" {
		out["signed_on"] = f.SignedOn
	}
	if f.SignedFileID != "" {
		out["signed_file_id"] = f.SignedFileID
	}
	return out
}

func (q *request) listFees() (int, any, error) {
	var out []any
	if q.caller.kind == "viewer" && q.staff() && q.canMatter(q.query("matter_id")) {
		for _, f := range q.c.fees {
			if f.MatterID == q.query("matter_id") {
				out = append(out, feeOut(f))
			}
		}
	}
	return http.StatusOK, map[string]any{"data": out}, nil
}

func (q *request) createFee() (int, any, error) {
	var b struct {
		MatterID    string `json:"matter_id"`
		FeeType     string `json:"fee_type"`
		AmountCents *int64 `json:"amount_cents"`
		Description string `json:"services_description"`
	}
	if err := q.decode(&b); err != nil {
		return 0, nil, err
	}
	if !q.staff() || !q.canMatter(b.MatterID) {
		return 0, nil, errNotFound
	}
	// The core allows one fee agreement per matter that isn't void.
	for _, o := range q.c.fees {
		if o.MatterID == b.MatterID && o.Status != "void" {
			return 0, nil, perr(http.StatusConflict, "conflict", "the matter already has an active fee agreement; void it first")
		}
	}
	f := &FeeAgreement{ID: q.c.newID("fee"), MatterID: b.MatterID, FeeType: b.FeeType, AmountCents: b.AmountCents, Description: b.Description, Status: "draft"}
	q.c.fees[f.ID] = f
	q.c.mirror("fee_agreements", f.ID)
	return http.StatusCreated, feeOut(f), nil
}

func (q *request) getFee() (int, any, error) {
	f, ok := q.c.fees[q.params["id"]]
	if !ok || !q.staff() || !q.canMatter(f.MatterID) {
		return 0, nil, errNotFound
	}
	return http.StatusOK, feeOut(f), nil
}

func (q *request) patchFee() (int, any, error) {
	f, ok := q.c.fees[q.params["id"]]
	if !ok {
		return 0, nil, errNotFound
	}
	var b map[string]json.RawMessage
	if err := q.decode(&b); err != nil {
		return 0, nil, err
	}
	str := func(k string) string {
		var s string
		_ = json.Unmarshal(b[k], &s)
		return s
	}
	if q.caller.kind == "service" {
		// CORE-25: the signature module may move sent to signed with signed_on and
		// signed_file_id, and nothing else.
		for k := range b {
			if k != "status" && k != "signed_on" && k != "signed_file_id" {
				return 0, nil, perr(http.StatusForbidden, "field_locked", k)
			}
		}
		if f.SignatureModule != ModuleID || f.Status != "sent" || str("status") != "signed" || str("signed_on") == "" || str("signed_file_id") == "" {
			return 0, nil, errScope
		}
		f.Status, f.SignedOn, f.SignedFileID = "signed", str("signed_on"), str("signed_file_id")
		return http.StatusOK, feeOut(f), nil
	}
	if !q.staff() || !q.canMatter(f.MatterID) {
		return 0, nil, errNotFound
	}
	if raw, ok := b["fee_type"]; ok {
		_ = json.Unmarshal(raw, &f.FeeType)
	}
	if raw, ok := b["amount_cents"]; ok {
		_ = json.Unmarshal(raw, &f.AmountCents)
	}
	if _, ok := b["services_description"]; ok {
		f.Description = str("services_description")
	}
	if st := str("status"); st != "" {
		f.Status = st
		if st == "sent" {
			f.SignatureModule = ModuleID
		}
		if st == "void" {
			f.VoidReason = str("void_reason")
		}
	}
	return http.StatusOK, feeOut(f), nil
}

// ---- files ----

func (q *request) fileAuth(matter string) error {
	switch q.caller.kind {
	case "viewer":
		if !q.staff() || !q.canMatter(matter) {
			return errNotFound
		}
	case "service":
		// As the core does: a module with no viewer publishes to a matter while it holds
		// an active background publication grant for it. The grant carries no secret.
		if !q.c.fileGrants[matter] {
			return errForbidden
		}
	default:
		return errScope
	}
	return nil
}

func (q *request) createUpload() (int, any, error) {
	var b struct {
		MatterID string `json:"matter_id"`
		Size     int    `json:"size_bytes"`
	}
	if err := q.decode(&b); err != nil {
		return 0, nil, err
	}
	if err := q.fileAuth(b.MatterID); err != nil {
		return 0, nil, err
	}
	id := q.c.newID("upl")
	q.c.uploads[id] = nil
	return http.StatusCreated, map[string]any{"id": id}, nil
}

func (q *request) putChunk() (int, any, error) {
	if _, ok := q.c.uploads[q.params["id"]]; !ok {
		return 0, nil, errNotFound
	}
	if !strings.HasPrefix(q.r.Header.Get("Content-Range"), "bytes 0-") {
		return 0, nil, perr(http.StatusBadRequest, "bad_request", "content range")
	}
	q.c.uploads[q.params["id"]] = append([]byte(nil), q.body...)
	return http.StatusNoContent, nil, nil
}

func (q *request) completeUpload() (int, any, error) {
	if _, ok := q.c.uploads[q.params["id"]]; !ok {
		return 0, nil, errNotFound
	}
	return http.StatusOK, map[string]any{"id": q.params["id"], "status": "staged"}, nil
}

func (q *request) publish() (int, any, error) {
	var b struct {
		UploadID string `json:"upload_id"`
		MatterID string `json:"matter_id"`
		Name     string `json:"name"`
		Shared   bool   `json:"shared_with_client"`
	}
	if err := q.decode(&b); err != nil {
		return 0, nil, err
	}
	if err := q.fileAuth(b.MatterID); err != nil {
		return 0, nil, err
	}
	data, ok := q.c.uploads[b.UploadID]
	if !ok {
		return 0, nil, errNotFound
	}
	if key := q.r.Header.Get("Idempotency-Key"); key != "" {
		if id, ok := q.c.idem["file:"+key]; ok {
			return http.StatusOK, fileOut(q.c.files[id]), nil
		}
	}
	f := &File{ID: q.c.newID("fil"), MatterID: b.MatterID, Name: b.Name, Shared: b.Shared, Data: data}
	q.c.files[f.ID] = f
	q.c.mirror("files", f.ID)
	if key := q.r.Header.Get("Idempotency-Key"); key != "" {
		q.c.idem["file:"+key] = f.ID
	}
	return http.StatusCreated, fileOut(f), nil
}

func fileOut(f *File) map[string]any {
	var st any
	if f.Status != "" {
		st = f.Status
	}
	return map[string]any{"id": f.ID, "matter_id": f.MatterID, "name": f.Name, "status": st, "shared_with_client": f.Shared}
}

func (q *request) fileGrant() (int, any, error) {
	if q.caller.kind != "service" {
		return 0, nil, errScope
	}
	var b struct {
		Assignment string `json:"assignment"`
		MatterID   string `json:"matter_id"`
		Source     string `json:"source"`
	}
	if err := q.decode(&b); err != nil {
		return 0, nil, err
	}
	if b.Assignment != "matter" || q.c.matters[b.MatterID] == nil {
		return 0, nil, perr(http.StatusUnprocessableEntity, "validation_failed", "bad grant request")
	}
	q.c.fileGrants[b.MatterID] = true
	view := map[string]any{"module_id": ModuleID, "assignment": "matter", "matter_id": b.MatterID, "source": b.Source,
		"allowed_operations": []string{"createFileUpload", "putFileChunk", "completeFileUpload", "publishFile", "bulkFile"}}
	q.deliveries = append(q.deliveries, q.c.event("file.background_authorized", "file_publication_grant", q.c.newID("fgr"), b.MatterID,
		map[string]any{"background_file_authorization": view}, ""))
	return http.StatusCreated, view, nil
}

func (q *request) getFile() (int, any, error) {
	f, ok := q.c.files[q.params["id"]]
	if !ok || !q.canMatter(f.MatterID) || (q.caller.kind == "viewer" && q.caller.user.client() && !f.Shared) {
		return 0, nil, errNotFound
	}
	return http.StatusOK, fileOut(f), nil
}

func (q *request) fileStatus() (int, any, error) {
	f, ok := q.c.files[q.params["id"]]
	if !ok {
		return 0, nil, errNotFound
	}
	if q.caller.kind == "service" {
		// CORE-25: only the signed file of an agreement this module signed.
		allowed := false
		for _, fa := range q.c.fees {
			if fa.SignatureModule == ModuleID && fa.MatterID == f.MatterID {
				allowed = true
			}
		}
		if !allowed {
			return 0, nil, errScope
		}
	} else if err := q.fileAuth(f.MatterID); err != nil {
		return 0, nil, err
	}
	var b struct {
		Status string `json:"status"`
	}
	if err := q.decode(&b); err != nil {
		return 0, nil, err
	}
	f.Status = b.Status
	return http.StatusOK, fileOut(f), nil
}

// ---- events, notifications, mail ----

func (q *request) createEvent() (int, any, error) {
	var b struct {
		Action, RecordType, RecordID, MatterID, Summary string
		ClientVisible                                   bool
	}
	var raw struct {
		Action        string `json:"action"`
		RecordType    string `json:"record_type"`
		RecordID      string `json:"record_id"`
		MatterID      string `json:"matter_id"`
		Summary       string `json:"summary"`
		ClientVisible bool   `json:"client_visible"`
	}
	if err := q.decode(&raw); err != nil {
		return 0, nil, err
	}
	b.Action, b.RecordType, b.RecordID, b.MatterID, b.Summary, b.ClientVisible = raw.Action, raw.RecordType, raw.RecordID, raw.MatterID, raw.Summary, raw.ClientVisible
	q.c.Events = append(q.c.Events, Event{Action: b.Action, RecordType: b.RecordType, RecordID: b.RecordID, MatterID: b.MatterID, Summary: b.Summary,
		ClientVisible: b.ClientVisible})
	return http.StatusCreated, map[string]any{"id": q.c.newID("tev")}, nil
}

func (q *request) notify() (int, any, error) {
	var b struct {
		Kind     string `json:"kind"`
		Title    string `json:"title"`
		Link     string `json:"link"`
		Audience string `json:"audience"`
		MatterID string `json:"matter_id"`
	}
	if err := q.decode(&b); err != nil {
		return 0, nil, err
	}
	// As the core does: the kind is the full kind, the module id and a declared kind.
	short, ok := strings.CutPrefix(b.Kind, ModuleID+".")
	if !ok || (short != "exception" && short != "refund_proposed") {
		return 0, nil, perr(http.StatusUnprocessableEntity, "validation_failed", "undeclared kind "+b.Kind)
	}
	if !strings.HasPrefix(b.Link, "/modules/"+ModuleID+"/") && !strings.HasPrefix(b.Link, "/portal/"+ModuleID+"/") {
		return 0, nil, perr(http.StatusUnprocessableEntity, "validation_failed", "link")
	}
	if b.Audience != "admins" && b.MatterID == "" {
		return 0, nil, perr(http.StatusUnprocessableEntity, "validation_failed", "matter_id")
	}
	q.c.Notifications = append(q.c.Notifications, Notification{Kind: b.Kind, Title: b.Title, Link: b.Link, Audience: b.Audience, MatterID: b.MatterID})
	return http.StatusCreated, map[string]any{"created": createdOne}, nil
}

func (q *request) mail() (int, any, error) {
	if q.caller.kind != "viewer" || !q.staff() {
		return 0, nil, errScope
	}
	var b struct {
		MatterID string   `json:"matter_id"`
		To       []string `json:"to_contact_ids"`
		Subject  string   `json:"subject"`
		Text     string   `json:"text"`
		LinkPath string   `json:"link_path"`
	}
	if err := q.decode(&b); err != nil {
		return 0, nil, err
	}
	if !q.canMatter(b.MatterID) {
		return 0, nil, errNotFound
	}
	if q.c.failNext["mail_result"] > zero {
		q.c.failNext["mail_result"]--
		return http.StatusOK, map[string]any{"results": []any{map[string]any{"contact_id": b.To[0], "status": "failed", "error": "mailbox unavailable"}}}, nil
	}
	q.c.Mails = append(q.c.Mails, Mail{MatterID: b.MatterID, To: b.To, Subject: b.Subject, Text: b.Text, LinkPath: b.LinkPath})
	var res []any
	for _, to := range b.To {
		res = append(res, map[string]any{"contact_id": to, "status": "sent"})
	}
	return http.StatusOK, map[string]any{"results": res}, nil
}

func (q *request) booksProfile() (int, any, error) {
	if q.caller.kind != "service" {
		return 0, nil, errScope
	}
	return http.StatusOK, map[string]any{"firm_name": "Synthetic Law LLC", "time_zone": "America/Chicago", "currency": "USD"}, nil
}

var _ = fmt.Sprint

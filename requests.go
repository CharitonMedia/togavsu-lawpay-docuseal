package lawpaydocuseal

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/CharitonMedia/togavsu-lawpay-docuseal/adapters"
	"github.com/CharitonMedia/togavsu-lawpay-docuseal/internal/coreapi"
	"github.com/jackc/pgx/v5"
)

// Signing any document (PRD section 11): a request sends one matter file, or one mapped
// DocuSeal template, to one or several signers. It is a signings row of kind document
// with a signers row per signer. The fee agreement flow in agreements.go is unchanged.

// actor is who sends or changes a request: a staff viewer, or a viewer whose context a
// consumer forwarded through signature.request.v1 (consumer set).
type actor struct {
	auth      coreapi.Auth
	userID    string
	roles     []string
	consumer  string
	requestID string
	formKey   string
}

func (v viewer) actor() actor {
	return actor{auth: v.auth(), userID: v.UserID, roles: v.Roles}
}

func (a actor) canEdit() bool {
	for _, r := range a.roles {
		if r == "admin" || r == "attorney" || r == "staff" {
			return true
		}
	}
	return false
}

// Limits of a request's text: a title and a subject are at most 200 characters.
const (
	maxTitleRunes   = two * hundred
	maxSubjectRunes = two * hundred
)

// e164Re is a mobile number in E.164 form.
var e164Re = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)

// Delivery ways a signer's link can go (PRD 11.5).
const (
	byEmail  = "email"
	byText   = "text"
	byPortal = "portal"
)

// Signing orders.
const (
	orderAllAtOnce = "all_at_once"
	orderInOrder   = "in_order"
)

// Signer kinds.
const (
	kindClient = "client"
	kindOther  = "other"
	kindFirm   = "firm"
)

// SignerInput is one signer as the API takes it.
type SignerInput struct {
	// Key names the signer for placed fields (default s1, s2, ... by position).
	Key string `json:"key"`
	// Role is the role label; for a template, the DocuSeal role it fills.
	Role      string   `json:"role"`
	ContactID string   `json:"contact_id"`
	UserID    string   `json:"user_id"`
	DeliverBy []string `json:"deliver_by"`
	// PhoneE164 is the mobile number for a text when the contact's primary one isn't the
	// one. It must be one of the contact's saved phone numbers; it is kept on the signer
	// and every text to them goes there (sms.send.v1 to_e164).
	PhoneE164 string `json:"phone_e164"`
	// Order is the signing order (1 first; equal numbers sign together).
	Order int `json:"order"`
}

// FieldInput is one placed field: its signer's key, its type, and where it sits as
// fractions of the page, pages counted from 1.
type FieldInput struct {
	Signer   string  `json:"signer"`
	Type     string  `json:"type"`
	Name     string  `json:"name"`
	Required *bool   `json:"required"`
	Page     int     `json:"page"`
	X        float64 `json:"x"`
	Y        float64 `json:"y"`
	W        float64 `json:"w"`
	H        float64 `json:"h"`
}

// ReminderInput overrides the reminder settings for one request.
type ReminderInput struct {
	EveryDays int `json:"every_days"`
	Max       int `json:"max"`
}

// SendInput is a request to sign: a file (FileID) or a mapped template (TemplateMapID
// or DocuSealTemplateID), its signers, and how it goes.
type SendInput struct {
	MatterID           string        `json:"matter_id"`
	Title              string        `json:"title"`
	FileID             string        `json:"file_id"`
	TemplateMapID      string        `json:"template_map_id"`
	DocuSealTemplateID int64         `json:"docuseal_template_id"`
	Signers            []SignerInput `json:"signers"`
	Fields             []FieldInput  `json:"fields"`
	// UseLayout sends the file with its saved layout; AsIs sends it with its own text tags.
	UseLayout  bool           `json:"use_layout"`
	AsIs       bool           `json:"as_is"`
	Order      string         `json:"order"`
	Subject    string         `json:"subject"`
	Message    string         `json:"message"`
	ExpireDays *int           `json:"expire_days"`
	Reminders  *ReminderInput `json:"reminders"`
}

// Field types the placement screen offers, and the DocuSeal type each is sent as.
var fieldTypes = map[string]string{"signature": "signature", "initials": "initials", "date_signed": "date", "text": "text",
	"checkbox": "checkbox", "name": "text"}

func invalidInput(code, msg string, fields ...string) *appError {
	return &appError{Status: http.StatusUnprocessableEntity, Code: code, Message: msg, Fields: fields}
}

var (
	errNeedsPro = invalidInput("needs_pro", "Sending any file needs DocuSeal Pro. You can send a DocuSeal template instead.", "file_id")
	errNoEditor = invalidInput("file_not_signable", "A DOCX can be sent only when the module may convert it to PDF (editor:run). Send a PDF instead.", "file_id")
)

// resolvedSigner is a signer with what the core says about them at send time. Name,
// email and phone are only held for the send and never stored; textTo, the saved number
// the sender picked for texts, is kept on the signer.
type resolvedSigner struct {
	SignerInput
	kind, name, email, phone, textTo string
	// textNote says why a text a signature.request.v1 consumer asked for was dropped at
	// send time (the signer has no client portal access on this matter); it is kept on
	// the signer as a delivery note.
	textNote string
}

// SendRequest sends a document or template for signature.
func (s *Server) SendRequest(ctx context.Context, a actor, in SendInput) (Request, error) {
	return s.sendRequest(ctx, a, in, nil)
}

func (s *Server) sendRequest(ctx context.Context, a actor, in SendInput, claim *requestClaim) (Request, error) {
	st, err := s.settings(ctx)
	if err != nil {
		return Request{}, err
	}
	if !st.DocumentsReady() {
		return Request{}, errNoDocuSeal
	}
	if !a.canEdit() {
		return Request{}, errForbidden
	}
	m, err := s.core.GetMatter(ctx, a.auth, in.MatterID)
	if err != nil {
		return Request{}, notFoundAs(err)
	}
	if m.Status == "closed" {
		return Request{}, invalidInput("matter_closed", "This matter is closed, so nothing on it can be sent for signature.")
	}
	order := in.Order
	if order == "" {
		order = st.Order
	}
	if order != orderAllAtOnce && order != orderInOrder {
		return Request{}, invalidInput("validation_failed", "Order is all_at_once or in_order.", "order")
	}
	if len(in.Signers) == zero {
		return Request{}, invalidInput("validation_failed", "Add at least one signer.", "signers")
	}
	expireDays := st.DocExpireDays
	if in.ExpireDays != nil {
		expireDays = *in.ExpireDays
	}
	every, most := st.ReminderEvery, st.ReminderMax
	if in.Reminders != nil {
		every, most = in.Reminders.EveryDays, in.Reminders.Max
	}
	if expireDays < zero || every < zero || most < zero {
		return Request{}, invalidInput("validation_failed", "Days and counts can't be negative.", "expire_days", "reminders")
	}

	// What is sent: a mapped template, or a file.
	var tm TemplateMap
	var tpl adapters.Template
	var file coreapi.FileInfo
	var pdf []byte
	var version string
	var fileLock *sql.Conn
	source := "template"
	switch {
	case in.FileID != "" && (in.TemplateMapID != "" || in.DocuSealTemplateID != zero):
		return Request{}, invalidInput("validation_failed", "Send a file or a template, not both.", "file_id")
	case in.TemplateMapID != "" || in.DocuSealTemplateID != zero:
		tm, err = s.templateMapFor(ctx, in.TemplateMapID, in.DocuSealTemplateID)
		if err != nil {
			return Request{}, err
		}
		tpl, err = s.docuseal(st).TemplateDetail(ctx, tm.DocuSealTemplateID)
		if err != nil {
			return Request{}, fail(http.StatusBadGateway, "docuseal_failed", "DocuSeal couldn't read the template: "+docusealMessage(err))
		}
	case in.FileID != "":
		if !st.Pro() {
			return Request{}, errNeedsPro
		}
		fileLock, err = s.lockRequestFile(ctx, in.FileID, true)
		if err != nil {
			return Request{}, err
		}
		defer discardRequestConnection(fileLock)
		file, err = s.signableFile(ctx, a, in.MatterID, in.FileID)
		if err != nil {
			return Request{}, err
		}
		if file.Kind() == "pdf" {
			pdf, version, err = s.readSignablePDF(ctx, a, file)
			if err != nil {
				return Request{}, err
			}
		}
		source = "pdf"
	default:
		return Request{}, invalidInput("validation_failed", "Pick a file or a template to send.", "file_id")
	}

	signers, err := s.resolveSigners(ctx, a, m, in.Signers, order)
	if err != nil {
		return Request{}, err
	}
	var placed []adapters.PlacedField
	if source == "pdf" {
		fields := in.Fields
		if len(fields) == zero && in.UseLayout {
			l, found, err := s.layout(ctx, file.ID)
			if err != nil {
				return Request{}, err
			}
			if !found {
				return Request{}, invalidInput("validation_failed", "This file has no saved layout. Place the fields first.", "use_layout")
			}
			fields = l.Fields
		}
		if len(fields) == zero && !in.AsIs {
			return Request{}, invalidInput("validation_failed", "Place the fields, or send a file that carries DocuSeal text tags as it is.", "fields")
		}
		if len(fields) > zero {
			placed, err = placeFields(fields, signers)
			if err != nil {
				return Request{}, err
			}
		} else {
			source = "tags"
		}
	} else if err := matchTemplate(tm, tpl, signers); err != nil {
		return Request{}, err
	}
	title := strings.TrimSpace(in.Title)
	if title == "" {
		title = tm.Name
		if source != "template" {
			title = strings.TrimSuffix(file.Name, ".pdf")
			title = strings.TrimSuffix(title, ".docx")
		}
	}
	if len([]rune(title)) > maxTitleRunes {
		return Request{}, invalidInput("validation_failed", fmt.Sprintf("A title is at most %d characters.", maxTitleRunes), "title")
	}
	firm := ""
	if p, err := s.core.GetBooksProfile(ctx); err == nil {
		firm = p.FirmName
	}
	subject := fill(firstNonEmpty(in.Subject, st.EmailSubject), title, firm)
	body := fill(firstNonEmpty(in.Message, st.EmailBody), title, firm)
	if len([]rune(subject)) > maxSubjectRunes || strings.ContainsAny(subject, "\r\n") {
		return Request{}, invalidInput("validation_failed", fmt.Sprintf("A subject is one line of at most %d characters.", maxSubjectRunes), "subject")
	}

	// Prefill a template's mapped fields with matter values.
	values := map[string]string{}
	if source == "template" && len(tm.FieldMap) > zero {
		values, err = s.tokenValues(ctx, a, m, signers)
		if err != nil {
			return Request{}, err
		}
	}

	var id string
	if claim == nil {
		id = s.id()
	} else {
		id = claim.id
	}
	var tplID any
	if source == "template" {
		tplID = tm.DocuSealTemplateID
	}
	bg := context.WithoutCancel(ctx)
	var keepPDF bool
	if file.Kind() == "docx" {
		// Finish reading the conversion result so a cancelled caller cannot lose the file ID.
		converted, convertErr := s.core.Convert(bg, a.auth, file.ID)
		if converted.ID != "" {
			if claim == nil {
				defer func() {
					if !keepPDF {
						if snapshot := convertedRequestPDF(converted); !s.tryCleanRequestPDF(bg, a, snapshot) {
							s.queueRequestPDFCleanup(bg, id, snapshot)
						}
					}
				}()
			} else {
				claim.pdf = convertedRequestPDF(converted)
				if err := s.recordRequestPDF(bg, claim); err != nil {
					return Request{}, err
				}
			}
		}
		if convertErr != nil {
			return Request{}, fail(http.StatusBadGateway, "conversion_failed", "The DOCX couldn't be converted to PDF: "+asAppError(convertErr).Message)
		}
		pdf, version, err = s.readSignablePDF(ctx, a, converted)
		if err != nil {
			return Request{}, err
		}
	}
	now := s.now()
	dispatch := requestDispatch{id: id, base: strings.TrimRight(st.DocuSealBase, "/"), sentAt: now, every: every, most: most}
	if expireDays > zero {
		dispatch.expires = sql.NullTime{Time: now.AddDate(zero, zero, expireDays), Valid: true}
	}
	// DocuSeal enforces preserved order when each signer has a distinct turn.
	dsOrder := "random"
	if order == orderInOrder && distinctOrders(signers) {
		dsOrder = "preserved"
	}
	sorted := append([]resolvedSigner(nil), signers...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Order < sorted[j].Order })
	var subs []adapters.SubmitterRequest
	var shareExecuted bool
	for _, sg := range sorted {
		sr := adapters.SubmitterRequest{Role: sg.Role, Name: sg.name, Email: sg.email, Phone: sg.phone}
		for _, fm := range tm.FieldMap {
			if v, ok := values[fm.Token]; ok && v != "" && fieldRole(tpl, fm.Field, sorted) == sg.Role {
				sr.Fields = append(sr.Fields, adapters.Field{Name: fm.Field, Value: v})
			}
		}
		subs = append(subs, sr)
		shareExecuted = shareExecuted || sharesWithSigner(sg.ContactID, sg.kind, sg.DeliverBy)
	}
	subs[zero].ExternalID = dispatch.externalID()
	if source == "template" {
		dispatch.payload.Template = &adapters.SubmissionRequest{TemplateID: tm.DocuSealTemplateID,
			ExpireAt: dispatch.expires.Time, Submitters: subs, Order: dsOrder}
		dispatch.payload.TemplateUpdatedAt = tpl.UpdatedAt
	} else {
		dispatch.payload.PDF = &adapters.PDFRequest{Name: title, File: pdf, Fields: placed,
			Submitters: subs, ExpireAt: dispatch.expires.Time, Order: dsOrder}
	}
	dispatch.lock, err = s.tryLockDispatch(ctx, id)
	if err != nil {
		return Request{}, err
	}
	if dispatch.lock == nil {
		return Request{}, errRequestClaimUncertain
	}
	defer dispatch.close()

	conn, err := s.c.DB.Conn(ctx)
	if err != nil {
		return Request{}, err
	}
	defer func() { _ = conn.Close() }()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return Request{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if claim == nil {
		if err := lockUnkeyedRequestCommit(ctx, tx, id); err != nil {
			return Request{}, err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO document_requests (id, matter_id, state, title, file_id, file_version_id, source, docuseal_template_id,
		order_mode, message_subject, message_body, sent_by, consumer_module, consumer_request_id, last_action_by, created_at, updated_at, share_executed_with_client)
		VALUES ($1, $2, 'sending', $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $11, $14, $14, $15)`,
		id, in.MatterID, title, nullable(file.ID), version, source, tplID, order, subject, body, a.userID, a.consumer, a.requestID, now, shareExecuted); err != nil {
		return Request{}, err
	}
	requestSigners := make([]RequestSigner, len(signers))
	for i, sg := range signers {
		requestSigners[i] = RequestSigner{ID: s.id(), Role: sg.Role, Kind: sg.kind, ContactID: sg.ContactID, DeliverBy: sg.DeliverBy}
		signerID := requestSigners[i].ID
		if _, err := tx.ExecContext(ctx, `INSERT INTO signers (id, request_id, position, role_label, role_kind, contact_id, user_id, deliver_by,
			sign_order, status, docuseal_role, text_to_e164, delivery_note) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'waiting', $4, $10, $11)`,
			signerID, id, i+one, sg.Role, sg.kind, nullable(sg.ContactID), nullable(sg.UserID), sg.DeliverBy, sg.Order, sg.textTo,
			sg.textNote); err != nil {
			return Request{}, err
		}
		// A dropped text is recorded once, so every later delivery keeps saying so.
		if sg.textNote != "" {
			if _, err := tx.ExecContext(ctx, `INSERT INTO signer_deliveries (id, signer_id, request_id, channel, purpose, status, code, detail, at)
				VALUES ($1, $2, $3, 'text', 'link', 'refused', $4, $5, $6)`, s.id(), signerID, id, codeTextDropped, sg.textNote, now); err != nil {
				return Request{}, err
			}
		}
	}
	if claim != nil {
		if err := s.markRequestReady(ctx, tx, claim); err != nil {
			return Request{}, err
		}
	} else if err := a.linkRequest(ctx, tx, id); err != nil {
		return Request{}, err
	}
	if err := dispatch.insert(ctx, tx); err != nil {
		return Request{}, err
	}
	commitErr := tx.Commit()
	if commitErr != nil && claim == nil && !errors.Is(commitErr, pgx.ErrTxCommitRollback) {
		discardRequestConnection(conn)
		saved, err := s.unkeyedRequestCommitted(bg, id)
		keepPDF = saved || err != nil
		if saved {
			return Request{}, pendingRequest(id, false)
		}
		if err != nil {
			return Request{}, fail(http.StatusServiceUnavailable, "request_claim_uncertain", "The request could not be confirmed. Check your signature requests before starting another send.")
		}
	}
	_ = conn.Close()
	if commitErr != nil {
		if claim == nil {
			return Request{}, commitErr
		}
		if err := s.resolveRequestCommit(bg, claim, commitErr); err != nil {
			return Request{}, err
		}
	}
	keepPDF = true
	if claim != nil {
		claim.ready = true
	}

	if fileLock != nil {
		discardRequestConnection(fileLock)
	}
	allowed, err := dispatch.start(bg, s.c.DB)
	if err != nil || !allowed {
		_ = s.markDispatchPending(bg, id)
		return Request{}, pendingRequest(id, claim != nil)
	}
	g := Request{ID: id, MatterID: in.MatterID, Title: title, SentBy: a.userID, Signers: requestSigners}
	result, err := s.createDispatch(bg, a.auth, st, &dispatch, g, claim != nil || a.formKey != "" || a.consumer != "", claim != nil)
	if err != nil {
		_ = s.markDispatchPending(bg, id)
		var ae *appError
		if !errors.As(err, &ae) {
			s.c.Logf("lawpay-docuseal: finishing request %s: %v", id, err)
			return Request{}, pendingRequest(id, claim != nil)
		}
	}
	return result, err
}

func (s *Server) createDispatch(ctx context.Context, auth coreapi.Auth, st Settings, dispatch *requestDispatch,
	g Request, keepArchived, keyed bool) (Request, error) {
	if err := dispatch.markCreateAttempted(ctx); err != nil {
		return Request{}, err
	}
	sub, err := dispatch.create(ctx, s.docuseal(st))

	if err != nil || sub.ID == "" {
		if err == nil {
			err = errors.New("DocuSeal returned no submission ID")
		}
		message := docusealMessage(err)
		var refusal *adapters.DocuSealError
		if errors.As(err, &refusal) && refusal.HTTPStatus >= http.StatusBadRequest && refusal.HTTPStatus < http.StatusInternalServerError &&
			refusal.HTTPStatus != http.StatusRequestTimeout && refusal.HTTPStatus != http.StatusTooManyRequests {
			s.finishDispatchFailure(ctx, dispatch, "DocuSeal refused the request: "+message, false)
		} else {
			s.rememberDispatchLookupFailure(ctx, dispatch, "DocuSeal did not confirm the request: "+message)
			pending := pendingRequest(dispatch.id, keyed)
			pending.Status, pending.Code, pending.RetryAfter = http.StatusBadGateway, "docuseal_failed", ""
			return Request{}, pending
		}
		return Request{}, fail(http.StatusBadGateway, "docuseal_failed", "DocuSeal couldn't create the signing: "+message)
	}
	return s.finishDispatch(ctx, auth, st, dispatch, g, sub, keepArchived)
}

func (a actor) linkRequest(ctx context.Context, tx *sql.Tx, id string) error {
	var res sql.Result
	var err error
	switch {
	case a.formKey != "":
		res, err = tx.ExecContext(ctx, `UPDATE form_sends SET request_id = $3
			WHERE idempotency_key = $1 AND user_id = $2 AND request_id IS NULL`, a.formKey, a.userID, id)
	case a.consumer != "":
		res, err = tx.ExecContext(ctx, `UPDATE contract_requests SET document_request_id = $3
			WHERE consumer = $1 AND operation = 'create' AND request_id = $2 AND document_request_id IS NULL`,
			a.consumer, a.requestID, id)
	default:
		return nil
	}
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == oneRow {
		return err
	}
	return errRequestKeyTaken
}

func lockUnkeyedRequestCommit(ctx context.Context, tx *sql.Tx, id string) error {
	_, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, requestLockID("lawpay-docuseal request commit", id))
	return err
}

func (s *Server) unkeyedRequestCommitted(ctx context.Context, id string) (bool, error) {
	err := func() error {
		tx, err := s.c.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		// Wait for the original transaction to finish before checking for its row.
		if err := lockUnkeyedRequestCommit(ctx, tx, id); err != nil {
			return err
		}
		var found string
		return tx.QueryRowContext(ctx, `SELECT id FROM document_requests WHERE id = $1`, id).Scan(&found)
	}()
	if err != nil && !errors.Is(err, errNoRows) {
		s.c.Logf("lawpay-docuseal: checking request %s after commit error: %v", id, err)
	}
	if errors.Is(err, errNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (s *Server) deleteArchivedRequest(ctx context.Context, id string) error {
	tx, err := s.c.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM signer_deliveries WHERE request_id = $1`, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM signer_invitations WHERE request_id = $1`, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM signers WHERE request_id = $1`, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM document_request_dispatches WHERE request_id = $1`, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM document_requests WHERE id = $1`, id); err != nil {
		return err
	}
	return tx.Commit()
}

func distinctOrders(signers []resolvedSigner) bool {
	seen := map[int]bool{}
	for _, sg := range signers {
		if seen[sg.Order] {
			return false
		}
		seen[sg.Order] = true
	}
	return true
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// fill puts the document title and firm name into a subject or body.
func fill(text, document, firm string) string {
	if firm == "" {
		firm = "Your lawyer"
	}
	return strings.NewReplacer("{document}", document, "{firm_name}", firm).Replace(text)
}

// portalSigner reports whether a request's signer signs in the client portal: a client
// party on the matter with the portal or a text ticked, on a request whose unsigned
// copy was shared for the portal. A request sent before texts opened in the portal may
// have a text signer with no shared copy; that signer has no portal page.
func portalSigner(g Request, sg RequestSigner) bool {
	return g.SentFileID != "" && sharesWithSigner(sg.ContactID, sg.Kind, sg.DeliverBy)
}

func sharesWithSigner(contact, kind string, ways []string) bool {
	return contact != "" && kind == kindClient && signsInPortal(ways)
}

// signsInPortal reports whether a contact signer with these ways signs in the client
// portal: the link goes to the portal's Sign tab, or by text, which carries the portal's
// signing page (CORE-42 kind signature). Either way the signer is a row in the
// signature_requests view and opens the Sign tab once signed in to the portal.
func signsInPortal(ways []string) bool {
	return has(ways, byPortal) || has(ways, byText)
}

func has(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// signableFile checks that a file is a PDF on the matter or a DOCX the module can convert.
func (s *Server) signableFile(ctx context.Context, a actor, matter, id string) (coreapi.FileInfo, error) {
	f, err := s.core.GetFileInfo(ctx, a.auth, id)
	if err != nil {
		return coreapi.FileInfo{}, notFoundAs(err)
	}
	if f.Matter() != matter {
		return coreapi.FileInfo{}, invalidInput("file_not_signable", "That file isn't on this matter.", "file_id")
	}
	switch f.Kind() {
	case "pdf":
	case "docx":
		ok, err := s.core.EditorRun(ctx, a.auth)
		if err != nil {
			return coreapi.FileInfo{}, err
		}
		if !ok {
			return coreapi.FileInfo{}, errNoEditor
		}
	default:
		return coreapi.FileInfo{}, invalidInput("file_not_signable", "Only a PDF or DOCX can be sent for signature.", "file_id")
	}
	return f, nil
}

func (s *Server) readSignablePDF(ctx context.Context, a actor, f coreapi.FileInfo) ([]byte, string, error) {
	if f.CurrentVersionID == "" {
		info, err := s.core.GetFileInfo(ctx, a.auth, f.ID)
		if err != nil {
			return nil, "", err
		}
		f = info
	}
	pdf, err := s.core.DownloadVersion(ctx, a.auth, f.ID, f.CurrentVersionID)
	if err != nil {
		return nil, "", asAppError(err)
	}
	if !strings.HasPrefix(string(pdf), "%PDF-") {
		return nil, "", invalidInput("file_not_signable", "The file isn't a readable PDF.", "file_id")
	}
	return pdf, f.CurrentVersionID, nil
}

// resolveSigners checks every signer against the core: a contact on the matter with an
// email (or a mobile number for a text), or an active firm user with a work email.
func (s *Server) resolveSigners(ctx context.Context, a actor, m coreapi.Matter, in []SignerInput, order string) ([]resolvedSigner, error) {
	partyRole, err := s.partyRoles(ctx, a.auth, m.ID)
	if err != nil {
		return nil, err
	}
	var users map[string]coreapi.DirectoryUser
	labels := map[string]bool{}
	keys := map[string]bool{}
	people := map[string]bool{}
	var out []resolvedSigner
	for i, sg := range in {
		field := fmt.Sprintf("signers[%d]", i)
		r := resolvedSigner{SignerInput: sg}
		r.Role = strings.TrimSpace(r.Role)
		if r.Key == "" {
			r.Key = fmt.Sprintf("s%d", i+one)
		}
		if keys[r.Key] {
			return nil, invalidInput("validation_failed", "Each signer needs its own key.", field+".key")
		}
		keys[r.Key] = true
		if len(r.DeliverBy) == zero {
			r.DeliverBy = []string{byEmail}
		}
		seen := map[string]bool{}
		var ways []string
		for _, w := range r.DeliverBy {
			if w != byEmail && w != byText && w != byPortal {
				return nil, invalidInput("validation_failed", "A link goes by email, text or portal.", field+".deliver_by")
			}
			if !seen[w] {
				ways = append(ways, w)
				seen[w] = true
			}
		}
		r.DeliverBy = ways
		switch {
		case (r.ContactID == "") == (r.UserID == ""):
			return nil, invalidInput("validation_failed", "A signer is a contact on the matter or a firm user.", field)
		case r.UserID != "":
			if users == nil {
				list, err := s.core.Directory(ctx, a.auth)
				if err != nil {
					if coreapi.Is(err, http.StatusForbidden) {
						return nil, invalidInput("validation_failed", "Firm users can sign only when the module may read the user directory (users:directory).", field+".user_id")
					}
					return nil, err
				}
				users = map[string]coreapi.DirectoryUser{}
				for _, u := range list {
					users[u.ID] = u
				}
			}
			u, ok := users[r.UserID]
			if !ok || !u.Active || !u.Staff() {
				return nil, invalidInput("validation_failed", "That isn't an active firm user.", field+".user_id")
			}
			if has(r.DeliverBy, byText) || has(r.DeliverBy, byPortal) {
				return nil, invalidInput("validation_failed", "A firm user gets the link by email.", field+".deliver_by")
			}
			if !emailRe.MatchString(u.WorkEmail) {
				return nil, invalidInput("signer_missing_email", u.Name+" has no work email.", field+".user_id")
			}
			r.kind, r.name, r.email = kindFirm, u.Name, u.WorkEmail
		default:
			role, ok := partyRole[r.ContactID]
			if !ok {
				return nil, invalidInput("validation_failed", "That contact isn't on the matter.", field+".contact_id")
			}
			r.kind = kindOther
			if role == kindClient {
				r.kind = kindClient
			}
			c, err := s.core.GetContact(ctx, a.auth, r.ContactID)
			if err != nil {
				return nil, notFoundAs(err)
			}
			d, err := s.core.ContactDetails(ctx, a.auth, r.ContactID)
			if err != nil {
				return nil, err
			}
			r.name = c.Name()
			if emailRe.MatchString(strings.TrimSpace(d.Email)) {
				r.email = strings.TrimSpace(d.Email)
			}
			r.textTo = strings.TrimSpace(r.PhoneE164)
			r.phone = r.textTo
			if r.phone == "" {
				r.phone = strings.TrimSpace(d.Phone)
			}
			if r.phone != "" && !e164Re.MatchString(r.phone) {
				return nil, invalidInput("validation_failed", "A mobile number is in +15555550100 form.", field+".phone_e164")
			}
			// A picked number is one of the contact's saved numbers: texting sends only to those.
			if r.textTo != "" && !has(d.Phones, r.textTo) {
				return nil, invalidInput("validation_failed", "That mobile number isn't one of "+r.name+"'s saved phone numbers. Add it to the contact first.",
					field+".phone_e164")
			}
			if has(r.DeliverBy, byEmail) && r.email == "" {
				return nil, invalidInput("signer_missing_email", r.name+" has no email.", field+".contact_id")
			}
			if has(r.DeliverBy, byText) && r.phone == "" {
				return nil, invalidInput("signer_missing_phone", r.name+" has no mobile number for a text.", field+".contact_id")
			}
			if r.email == "" && r.phone == "" {
				return nil, invalidInput("signer_missing_email", r.name+" has no email.", field+".contact_id")
			}
			// A texted link is the client portal's signing page (CORE-42), so a text, like
			// the portal, needs portal access. The core lets a client into the portal only
			// for a matter where they are a client party, so the signer must be one here
			// and have active access; access from another matter doesn't count.
			if signsInPortal(r.DeliverBy) {
				ok, err := s.portalAccess(ctx, a.auth, r)
				if err != nil {
					return nil, err
				}
				if !ok && a.consumer != "" && has(r.DeliverBy, byText) {
					// signature.request.v1: a text that can't go never stops the request or
					// the email. The text is dropped and the signer keeps a note.
					r.DeliverBy = without(r.DeliverBy, byText)
					r.textNote = noteNoPortalText
					if len(r.DeliverBy) == zero {
						r.DeliverBy = []string{byEmail}
						r.textNote += " The link goes by email instead."
					} else if has(r.DeliverBy, byEmail) {
						r.textNote += " The email still goes."
					}
					if has(r.DeliverBy, byEmail) && r.email == "" {
						return nil, invalidInput("signer_missing_email", r.name+" has no email, and a text can't go: "+r.name+
							" has no client portal access on this matter.", field+".contact_id")
					}
				}
				if !ok && signsInPortal(r.DeliverBy) {
					msg := r.name + " has no client portal access, so the link can't go to the portal."
					if !has(r.DeliverBy, byPortal) {
						msg = r.name + " has no client portal access. A texted signing link opens in the client portal, so give " +
							r.name + " portal access first or send the link by email."
					}
					return nil, invalidInput("no_portal_access", msg, field+".deliver_by")
				}
			}
		}
		person := "c:" + r.ContactID + "u:" + r.UserID
		if people[person] {
			return nil, invalidInput("validation_failed", r.name+" is already a signer.", field)
		}
		people[person] = true
		if r.Role == "" {
			r.Role = map[string]string{kindClient: "Client", kindOther: "Signer", kindFirm: "Firm"}[r.kind]
		}
		if labels[strings.ToLower(r.Role)] {
			r.Role = fmt.Sprintf("%s %d", r.Role, i+one)
		}
		if len([]rune(r.Role)) > hundred || labels[strings.ToLower(r.Role)] {
			return nil, invalidInput("validation_failed", "Each signer needs a role label of at most 100 characters of its own.", field+".role")
		}
		labels[strings.ToLower(r.Role)] = true
		switch {
		case order == orderAllAtOnce:
			r.Order = one
		case r.Order <= zero:
			r.Order = i + one
		}
		out = append(out, r)
	}
	return out, nil
}

// partyRoles maps each contact on the matter to its party role, client when the contact
// is a client party in any of its roles.
func (s *Server) partyRoles(ctx context.Context, a coreapi.Auth, matter string) (map[string]string, error) {
	parties, err := s.core.Parties(ctx, a, matter)
	if err != nil {
		return nil, err
	}
	partyRole := map[string]string{}
	for _, p := range parties {
		if _, ok := partyRole[p.ContactID]; !ok || p.Role == kindClient {
			partyRole[p.ContactID] = p.Role
		}
	}
	return partyRole, nil
}

// portalAccess reports whether a contact signer can sign in the client portal on this
// matter: a client party on it with active client portal access.
func (s *Server) portalAccess(ctx context.Context, a coreapi.Auth, r resolvedSigner) (bool, error) {
	if r.kind != kindClient {
		return false, nil
	}
	access, err := s.core.GetClientAccess(ctx, a, r.ContactID)
	if err != nil && coreapi.Is(err, http.StatusNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return access.Active, nil
}

func without(list []string, v string) []string {
	var out []string
	for _, x := range list {
		if x != v {
			out = append(out, x)
		}
	}
	return out
}

// placeFields checks the placements and makes DocuSeal's fields.
func placeFields(in []FieldInput, signers []resolvedSigner) ([]adapters.PlacedField, error) {
	role := map[string]string{}
	for _, sg := range signers {
		role[sg.Key] = sg.Role
	}
	placed := map[string]bool{}
	counts := map[string]int{}
	var out []adapters.PlacedField
	for i, f := range in {
		field := fmt.Sprintf("fields[%d]", i)
		r, ok := role[f.Signer]
		if !ok {
			return nil, invalidInput("validation_failed", "Each field belongs to one of the signers.", field+".signer")
		}
		dsType, ok := fieldTypes[f.Type]
		if !ok {
			return nil, invalidInput("validation_failed", "A field is a signature, initials, date_signed, text, checkbox or name.", field+".type")
		}
		if f.Page < one || f.X < zero || f.Y < zero || f.W <= zero || f.H <= zero || f.X+f.W > one || f.Y+f.H > one {
			return nil, invalidInput("validation_failed", "A field sits inside its page: page from 1, and x, y, w and h as fractions of the page.", field)
		}
		required := true
		if f.Required != nil {
			required = *f.Required
		}
		name := strings.TrimSpace(f.Name)
		if name == "" {
			counts[f.Signer+f.Type]++
			label := map[string]string{"signature": "Signature", "initials": "Initials", "date_signed": "Date signed", "text": "Text",
				"checkbox": "Checkbox", "name": "Name"}[f.Type]
			name = fmt.Sprintf("%s %s %d", r, label, counts[f.Signer+f.Type])
		}
		out = append(out, adapters.PlacedField{Name: name, Type: dsType, Role: r, Required: required,
			Areas: []adapters.Area{{X: f.X, Y: f.Y, W: f.W, H: f.H, Page: f.Page}}})
		placed[f.Signer] = true
	}
	for _, sg := range signers {
		if !placed[sg.Key] {
			return nil, invalidInput("validation_failed", "Place at least one field for "+sg.Role+".", "fields")
		}
	}
	return out, nil
}

// matchTemplate checks the signers fill the template's roles as the map says.
func matchTemplate(tm TemplateMap, tpl adapters.Template, signers []resolvedSigner) error {
	want := map[string]string{}
	for _, rm := range tm.RoleMap {
		want[rm.Role] = rm.SignerType
	}
	got := map[string]bool{}
	for i, sg := range signers {
		field := fmt.Sprintf("signers[%d]", i)
		kind, ok := want[sg.Role]
		if !ok {
			return invalidInput("validation_failed", "The template has no role "+sg.Role+".", field+".role")
		}
		switch {
		case kind == kindFirm && sg.kind != kindFirm:
			return invalidInput("validation_failed", "The "+sg.Role+" role is for a firm user.", field)
		case kind == kindClient && sg.kind != kindClient:
			return invalidInput("validation_failed", "The "+sg.Role+" role is for the matter's client.", field)
		case kind == kindOther && sg.kind == kindFirm:
			return invalidInput("validation_failed", "The "+sg.Role+" role is for a contact on the matter.", field)
		}
		got[sg.Role] = true
	}
	for _, r := range tpl.Roles {
		if !got[r] {
			return invalidInput("signer_missing", "Add a signer for the template's "+r+" role.", "signers")
		}
	}
	return nil
}

// fieldRole is the signer role a template field belongs to: its DocuSeal role, or the
// first signer's when the template names none.
func fieldRole(tpl adapters.Template, field string, signers []resolvedSigner) string {
	for _, f := range tpl.Fields {
		if f.Name == field && f.Role != "" {
			return f.Role
		}
	}
	if len(signers) == zero {
		return ""
	}
	return signers[zero].Role
}

// ---- sending links ----

// deliver sends one signer the link by every way ticked, records each try, and keeps a
// note the sender sees when one didn't go. A text that can't go never stops the email.
//
// A text-only signer on a request sent before texted links opened in the portal (the
// signer migration 0010 marked, or a request with no shared copy) gets the DocuSeal link
// by email instead, as a contract request does for a text it drops; with no email on the
// contact, the sender is told in app, once for each signer.
func (s *Server) deliver(ctx context.Context, a coreapi.Auth, st Settings, g Request, sg RequestSigner, purpose string) []string {
	notes, _ := s.deliverWithReceipts(ctx, a, st, g, sg, purpose, false)
	return notes
}

func (s *Server) deliverWithReceipts(ctx context.Context, a coreapi.Auth, st Settings, g Request, sg RequestSigner, purpose string, durable bool) ([]string, error) {
	var notes []string
	var retry error
	delivered := false
	recorded := map[string]bool{}
	if durable {
		rows, err := s.c.DB.QueryContext(ctx, `SELECT channel, status, detail FROM signer_deliveries
			WHERE signer_id = $1 AND purpose = 'link' AND code <> $2 ORDER BY at`, sg.ID, codeTextDropped)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var channel, status, detail string
			if err := rows.Scan(&channel, &status, &detail); err != nil {
				rows.Close()
				return nil, err
			}
			recorded[channel] = true
			delivered = delivered || status == "sent"
			if detail != "" {
				notes = append(notes, detail)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		a.Idempotency = "lpds-invite-" + sg.ID
	}
	// A text carries the portal's signing page, so it goes only when that page can open
	// for this signer; a request sent before texts opened in the portal may have no page.
	textOK, textNote := true, ""
	if has(sg.DeliverBy, byText) {
		textOK, textNote = s.textReady(ctx, a, g, sg)
	}
	// A contact who signs in the portal gets the portal's sign link by email; the DocuSeal
	// link is read only when an email carries it: to a firm user, or to a signer who
	// doesn't sign in the portal. A text never carries it: it carries the portal's
	// signing page, which texting gets from the core (CORE-42).
	// The portal's Sign tab shows the request only to a client party on the matter, on a
	// request whose copy was shared for the portal (portalSigner); any other signer with
	// the portal ticked gets the DocuSeal link by email and the portal isn't counted sent.
	portalOK := has(sg.DeliverBy, byPortal) && portalSigner(g, sg)
	viaPortal := sg.UserID == "" && (portalOK || (has(sg.DeliverBy, byText) && textOK))
	// emailInstead: the text can't go and nothing else ticked reaches the signer.
	emailInstead := sg.UserID == "" && has(sg.DeliverBy, byText) && !textOK && textNote == noteTextBeforePortal &&
		!has(sg.DeliverBy, byEmail) && !portalOK
	var url string
	var linkErr error
	needsLink := (has(sg.DeliverBy, byEmail) && !viaPortal) || emailInstead
	if needsLink && !recorded[byEmail] {
		url, linkErr = s.signingLink(ctx, st, g, sg)
		if linkErr != nil {
			s.c.Logf("lawpay-docuseal: signing link for signer %s of request %s unavailable: %v", sg.ID, g.ID, docusealMessage(linkErr))
		}
	}
	firm := ""
	if p, err := s.core.GetBooksProfile(ctx); err == nil {
		firm = p.FirmName
	}
	if firm == "" {
		firm = "Your lawyer"
	}
	subject, body := g.subject, g.body
	switch purpose {
	case "reminder":
		subject = "Reminder: " + subject
		body = g.Title + " is still waiting for your signature.\n\n" + body
	case "resend":
		subject = "Reminder: " + subject
	}
	if len([]rune(subject)) > maxSubjectRunes {
		subject = string([]rune(subject)[:maxSubjectRunes])
	}
	// told: the sender already heard that this signer's link didn't go by email instead.
	// Such a signer has email unticked, so only an email-instead try records an email.
	told := false
	if emailInstead {
		_ = s.c.DB.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM signer_deliveries
			WHERE signer_id = $1 AND channel = $2 AND status = 'failed')`, sg.ID, byEmail).Scan(&told)
	}
	record := func(channel, status, code, detail string) {
		_, err := s.c.DB.ExecContext(ctx, `INSERT INTO signer_deliveries (id, signer_id, request_id, channel, purpose, status, code, detail, at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`, s.id(), sg.ID, g.ID, channel, purpose, status, code, detail, s.now())
		if durable && err != nil {
			retry = errors.Join(retry, err)
		}
		if status == "sent" {
			delivered = true
		} else {
			notes = append(notes, detail)
		}
	}
	// email sends the link by email and records it; lead goes before a failure's note.
	email := func(lead string) {
		if recorded[byEmail] {
			return
		}
		var res []coreapi.MailResult
		var err error
		if needsLink && url == "" {
			if durable && linkErr != nil && !errors.Is(linkErr, errNoLink) {
				retry = errors.Join(retry, linkErr)
				return
			}
			record(byEmail, "failed", "no_link", lead+"The email didn't go out: DocuSeal didn't give the signing link. Use Resend.")
			return
		}
		if sg.UserID != "" {
			res, err = s.core.MailUsers(ctx, a, g.MatterID, []string{sg.UserID}, subject, body+"\n\nSign here: "+url, "")
		} else if viaPortal {
			res, err = s.core.Mail(ctx, a, g.MatterID, []string{sg.ContactID}, subject,
				body+"\n\nSign in to the client portal to review and sign it.", signLink(g.ID))
		} else {
			res, err = s.core.Mail(ctx, a, g.MatterID, []string{sg.ContactID}, subject, body+"\n\nSign here: "+url, "")
		}
		switch {
		case durable && retryInvitation(err):
			retry = errors.Join(retry, err)
		case err != nil:
			record(byEmail, "failed", asAppError(err).Code, lead+"The email didn't go out. Use Resend.")
		case len(res) > zero && res[zero].Status == mailSkipped && strings.Contains(res[zero].Error, "no current primary email"):
			record(byEmail, "failed", "no_email", lead+"The email didn't go out: this signer has no email.")
		case len(res) == zero || res[zero].Status != "sent":
			why := ""
			if len(res) > zero && res[zero].Error != "" {
				why = " (" + res[zero].Error + ")"
			}
			record(byEmail, "failed", "not_sent", lead+"The email didn't go out"+why+". Use Resend.")
		default:
			record(byEmail, "sent", "", "")
		}
	}
	for _, way := range sg.DeliverBy {
		if recorded[way] {
			if way == byText && emailInstead {
				email("")
			}
			continue
		}
		switch way {
		case byPortal:
			if !portalOK {
				record(byPortal, "refused", "not_client_party", notePortalNotClient+emailStill(sg))
				continue
			}
			record(byPortal, "sent", "", "")
		case byEmail:
			email("")
		case byText:
			if !textOK && emailInstead {
				record(byText, "refused", "no_portal_access", textNote+noteEmailInstead)
				email("")
				continue
			}
			if !textOK {
				record(byText, "refused", "no_portal_access", textNote+emailStill(sg))
				continue
			}
			// The text carries the core's portal address for this request in place of
			// {link} (sms.send.v1 link_kind signature): it needs the portal sign-in, and
			// the module never builds it or puts the DocuSeal link in a text.
			kind := "link_notice"
			text := noLinkTag(firm) + ": " + noLinkTag(g.Title) + " is ready for you to sign: " + smsLinkTag
			if purpose != "link" {
				kind = "reminder"
				text = noLinkTag(firm) + ": reminder, " + noLinkTag(g.Title) + " is still waiting for your signature: " + smsLinkTag
			}
			var out struct {
				MessageID string `json:"message_id"`
				Status    string `json:"status"`
			}
			in := map[string]any{"contact_id": sg.ContactID, "matter_id": g.MatterID, "body": text, "kind": kind,
				"link_kind": smsLinkKind, "link_id": g.ID}
			// The number the sender picked goes with every text: the first link, a resend
			// and each reminder.
			var to string
			if err := s.c.DB.QueryRowContext(ctx, `SELECT text_to_e164 FROM signers WHERE id = $1`, sg.ID).Scan(&to); err != nil && !errors.Is(err, errNoRows) {
				if durable {
					retry = errors.Join(retry, err)
					continue
				}
				record(byText, "failed", "unavailable", "The text wasn't sent: the signer's mobile number couldn't be read."+emailStill(sg))
				continue
			}
			if to != "" {
				in["to_e164"] = to
			}
			// The module texts as itself, as its reminders do: a viewer context forwarded
			// by a signature.request.v1 consumer can't be forwarded again.
			callID := sg.ID
			smsAuth := coreapi.Service
			if !durable {
				callID = s.id()
			} else {
				smsAuth.Idempotency = a.Idempotency
			}
			err := s.core.CallContract(ctx, smsAuth, smsContract, "send", callID, in, &out)
			var ce *coreapi.ContractError
			switch {
			case err == nil:
				record(byText, "sent", "", "")
			case errors.As(err, &ce):
				record(byText, "refused", ce.Code, "The text wasn't sent: "+textRefusal(ce)+emailStill(sg))
			case coreapi.HasCode(err, "contract_unlinked") || coreapi.Is(err, http.StatusNotFound):
				record(byText, "refused", "texting_off", "The text wasn't sent because the texting module isn't installed or linked."+emailStill(sg))
			case coreapi.HasCode(err, "scope_denied") || coreapi.Is(err, http.StatusForbidden):
				record(byText, "refused", "texting_off", "The text wasn't sent because the module may not call the texting module (contracts:call)."+emailStill(sg))
			case durable && retryInvitation(err):
				retry = errors.Join(retry, err)
			default:
				record(byText, "failed", "unavailable", "The text wasn't sent: the texting module didn't answer."+emailStill(sg))
			}
		}
	}
	// A text dropped at send time stays on the note.
	var dropped string
	if err := s.c.DB.QueryRowContext(ctx, `SELECT detail FROM signer_deliveries WHERE signer_id = $1 AND code = $2 ORDER BY at LIMIT 1`,
		sg.ID, codeTextDropped).Scan(&dropped); err == nil && dropped != "" {
		notes = append([]string{dropped}, notes...)
	}
	_, err := s.c.DB.ExecContext(ctx, `UPDATE signers SET delivery_note = $2 WHERE id = $1`, sg.ID, strings.Join(notes, " "))
	if durable && err != nil {
		retry = errors.Join(retry, err)
	}
	if emailInstead && !delivered && !told && g.SentBy != "" {
		// Nothing reached the signer: tell the sender once, as for a declined or expired request.
		title := sg.Role + " didn't get the signing link for " + g.Title
		if len([]rune(title)) > maxSubjectRunes {
			title = string([]rune(title)[:maxSubjectRunes])
		}
		if err := s.core.NotifyUser(ctx, coreapi.Service, "signing", title, requestLink(g.ID), g.SentBy, g.MatterID); err != nil {
			s.c.Logf("lawpay-docuseal: notice for signer %s of request %s failed: %v", sg.ID, g.ID, err)
		}
	}
	return notes, retry
}

func retryInvitation(err error) bool {
	if err == nil {
		return false
	}
	var ce *coreapi.Error
	return !errors.As(err, &ce) || ce.Status >= http.StatusInternalServerError ||
		ce.Status == http.StatusRequestTimeout || ce.Status == http.StatusTooManyRequests ||
		ce.Status == http.StatusUnauthorized || ce.Status == http.StatusForbidden
}

// Delivery notes for a text that can't open the portal's signing page.
const (
	// codeTextDropped marks a text a signature.request.v1 consumer asked for that was
	// dropped at send time.
	codeTextDropped  = "text_dropped"
	noteNoPortalText = "The text wasn't sent: this signer has no client portal access on this matter, and a texted signing link opens in the client portal."
	noteTextNoAccess = "The text wasn't sent: this signer has no client portal access on this matter, and a texted signing link opens in the client portal. " +
		"Send it by email, or give this person client portal access and send it again."
	notePortalNotClient = "The link wasn't put in the client portal: only a client party on this matter signs there, " +
		"on a request whose copy was shared for the portal."
	noteTextBeforePortal = "The text wasn't sent: this request was sent before signing links by text opened in the client portal. " +
		"Send it by email, or give this person client portal access and send it again."
	// noteEmailInstead follows the note when a text-only signer's link goes by email.
	noteEmailInstead = " The DocuSeal link goes by email instead."
	// mailSkipped is the core mail's status for a recipient it didn't send to.
	mailSkipped = "skipped"
)

// textReady reports whether a signing text can go to sg: the request has the shared
// copy the portal's signing page reads, the signer is a client party on the matter, and
// they still have client portal access. Otherwise it gives the note to keep.
//
// A staff send or resend reads client access and decides on it; when access is good it
// also clears the mark migration 0010 left (signers.text_before_portal). A reminder runs
// as the module, which may not read client access. Then a signer the upgrade marked, one
// with a text ticked before texted links opened in the portal and perhaps never checked
// for portal access, gets no text, and their email carries the DocuSeal link as before.
// Any other signer was checked at the send, and the core's signing page checks access
// again.
func (s *Server) textReady(ctx context.Context, a coreapi.Auth, g Request, sg RequestSigner) (bool, string) {
	if !portalSigner(g, sg) {
		return false, noteTextBeforePortal
	}
	access, err := s.core.GetClientAccess(ctx, a, sg.ContactID)
	switch {
	case err == nil && access.Active:
		_, _ = s.c.DB.ExecContext(ctx, `UPDATE signers SET text_before_portal = false WHERE id = $1 AND text_before_portal`, sg.ID)
		return true, ""
	case err == nil || coreapi.Is(err, http.StatusNotFound):
		return false, noteTextNoAccess
	}
	var marked bool
	if err := s.c.DB.QueryRowContext(ctx, `SELECT text_before_portal FROM signers WHERE id = $1`, sg.ID).Scan(&marked); err != nil || marked {
		// Unread, the mark counts: the DocuSeal link by email reaches every signer.
		return false, noteTextBeforePortal
	}
	return true, ""
}

// smsContract is the texting module's contract (PRD 8.3).
const smsContract = "sms.send.v1"

// A signing text's link: texting puts the CORE-42 address for link_kind signature and
// link_id (the request id) where the body has {link}.
const (
	smsLinkKind = "signature"
	smsLinkTag  = "{link}"
)

// noLinkTag keeps a name or title from carrying a second {link} into a text's body.
func noLinkTag(v string) string {
	return strings.ReplaceAll(v, smsLinkTag, "link")
}

func emailStill(sg RequestSigner) string {
	if has(sg.DeliverBy, byEmail) {
		return " The email still went."
	}
	return ""
}

// textRefusal is the texting module's reason in plain words.
func textRefusal(ce *coreapi.ContractError) string {
	switch ce.Code {
	case "opted_out":
		return "the signer opted out of texts."
	case "no_consent":
		return "the signer hasn't agreed to texts."
	case "no_number":
		return "the signer has no mobile number."
	case "not_contact_number":
		return "the number picked for texts isn't one of the signer's saved phone numbers any more."
	case "quiet_hours":
		return "it's quiet hours. " + strings.TrimSpace(ce.Message)
	case "texting_off":
		return "texting is turned off."
	}
	if ce.Message != "" {
		return strings.TrimSpace(ce.Message)
	}
	return ce.Code + "."
}

// setRequest updates a document request.
func (s *Server) setRequest(ctx context.Context, id, set string, args ...any) error {
	_, err := s.c.DB.ExecContext(ctx, `UPDATE document_requests SET `+set+`, updated_at = $2 WHERE id = $1`, append([]any{id, s.now()}, args...)...)
	return err
}

// ---- reading requests ----

// Request is a signature request as the API shows it. The DocuSeal signing links never
// appear here.
type Request struct {
	ID                 string          `json:"id"`
	Kind               string          `json:"kind"`
	Title              string          `json:"title"`
	MatterID           string          `json:"matter_id"`
	FileID             string          `json:"file_id,omitempty"`
	FeeAgreementID     string          `json:"fee_agreement_id,omitempty"`
	Source             string          `json:"source"`
	DocuSealTemplateID *int64          `json:"docuseal_template_id,omitempty"`
	Order              string          `json:"order"`
	State              string          `json:"state"`
	Status             string          `json:"status"`
	Label              string          `json:"label"`
	SentAt             *time.Time      `json:"sent_at,omitempty"`
	ExpiresAt          *time.Time      `json:"expires_at,omitempty"`
	CompletedAt        *time.Time      `json:"completed_at,omitempty"`
	ExecutedFileID     string          `json:"executed_file_id,omitempty"`
	AuditFileID        string          `json:"audit_file_id,omitempty"`
	SentFileID         string          `json:"sent_file_id,omitempty"`
	VoidReason         string          `json:"void_reason,omitempty"`
	LastError          string          `json:"last_error,omitempty"`
	SentBy             string          `json:"sent_by,omitempty"`
	Reminders          ReminderInput   `json:"reminders"`
	Signers            []RequestSigner `json:"signers"`

	submissionID, subject, body, consumer string
	reminderEvery, reminderMax            int
	dispatchUnconfirmed                   bool
}

// RequestSigner is one signer of a request.
type RequestSigner struct {
	ID            string     `json:"id"`
	Position      int        `json:"position"`
	Role          string     `json:"role"`
	Kind          string     `json:"kind"`
	ContactID     string     `json:"contact_id,omitempty"`
	UserID        string     `json:"user_id,omitempty"`
	DeliverBy     []string   `json:"deliver_by"`
	Order         int        `json:"order"`
	Status        string     `json:"status"`
	SentAt        *time.Time `json:"sent_at,omitempty"`
	SignedAt      *time.Time `json:"signed_at,omitempty"`
	DeclinedAt    *time.Time `json:"declined_at,omitempty"`
	DeliveryNote  string     `json:"delivery_note,omitempty"`
	RemindersSent int        `json:"reminders_sent"`
	NextReminder  *time.Time `json:"next_reminder_at,omitempty"`

	submitterID       string
	invitationPending bool
}

const requestCols = `g.id, g.kind, g.title, g.matter_id, COALESCE(g.file_id, ''), COALESCE(g.fee_agreement_id, ''), g.source, g.docuseal_template_id,
	g.order_mode, CASE WHEN f.request_id IS NOT NULL THEN 'error'
		WHEN g.state = 'error' AND (d.dispatch_pending OR d.dispatch_unconfirmed) THEN 'pending' ELSE g.state END,
	g.sent_at, g.expires_at, g.executed_at, COALESCE(g.executed_file_id, ''), COALESCE(g.audit_file_id, ''),
	COALESCE(g.sent_file_id, ''), g.void_reason, COALESCE(f.reason, g.last_error), g.sent_by, COALESCE(d.dispatch_unconfirmed, false),
	CASE WHEN f.clear_submission THEN '' ELSE COALESCE(g.docuseal_submission_id, '') END, g.message_subject,
	g.message_body, g.consumer_module, g.reminder_every, g.reminder_max`

const requestFrom = ` FROM all_requests g LEFT JOIN document_requests d ON d.id = g.id AND g.kind = 'document'
	LEFT JOIN document_request_failures f
	ON f.request_id = g.id AND g.kind = 'document'
	AND (g.state IN ('sending', 'sent') OR (g.state = 'error' AND (d.dispatch_pending OR d.dispatch_unconfirmed)))`

func tp(n sql.NullTime) *time.Time {
	if !n.Valid {
		return nil
	}
	v := n.Time.UTC()
	return &v
}

func scanRequest(r scanner) (Request, error) {
	var g Request
	var tpl sql.NullInt64
	var sent, exp, done sql.NullTime
	err := r.Scan(&g.ID, &g.Kind, &g.Title, &g.MatterID, &g.FileID, &g.FeeAgreementID, &g.Source, &tpl, &g.Order, &g.State, &sent, &exp,
		&done, &g.ExecutedFileID, &g.AuditFileID, &g.SentFileID, &g.VoidReason, &g.LastError, &g.SentBy, &g.dispatchUnconfirmed, &g.submissionID, &g.subject,
		&g.body, &g.consumer, &g.reminderEvery, &g.reminderMax)
	if tpl.Valid {
		g.DocuSealTemplateID = &tpl.Int64
	}
	g.SentAt, g.ExpiresAt, g.CompletedAt = tp(sent), tp(exp), tp(done)
	g.Reminders = ReminderInput{EveryDays: g.reminderEvery, Max: g.reminderMax}
	if g.Kind == "fee_agreement" {
		g.Title, g.Source, g.Order = "Fee agreement", "template", orderInOrder
	}
	return g, err
}

// requestByID reads one request with its signers.
func (s *Server) requestByID(ctx context.Context, id string) (Request, bool, error) {
	g, err := scanRequest(s.c.DB.QueryRowContext(ctx, `SELECT `+requestCols+requestFrom+` WHERE g.id = $1`, id))
	if errors.Is(err, errNoRows) {
		return g, false, nil
	}
	if err != nil {
		return g, false, err
	}
	if err := s.loadSigners(ctx, []*Request{&g}); err != nil {
		return g, false, err
	}
	return g, true, nil
}

func (s *Server) loadSigners(ctx context.Context, gs []*Request) error {
	if len(gs) == zero {
		return nil
	}
	ids := make([]string, len(gs))
	by := map[string]*Request{}
	for i, g := range gs {
		ids[i] = g.ID
		by[g.ID] = g
		g.Signers = []RequestSigner{}
	}
	rows, err := s.c.DB.QueryContext(ctx, `SELECT r.request_id, r.signer_id, r.position, r.role_label, r.role_kind, COALESCE(r.contact_id, ''),
		COALESCE(r.user_id, ''), array_to_string(r.deliver_by, ','), r.sign_order, r.status, r.docuseal_submitter_id, r.sent_at, r.signed_at, r.declined_at,
		r.delivery_note, COALESCE(m.sent_count, 0), m.next_at, m.stopped_at,
		EXISTS (SELECT 1 FROM signer_invitations WHERE signer_id = r.signer_id)
		FROM request_signers r LEFT JOIN reminder_schedule m ON m.signer_id = r.signer_id
		WHERE r.request_id = ANY($1) ORDER BY r.request_id, r.position`, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var sg RequestSigner
		var gid string
		var ways string
		var sent, signed, declined, next, stopped sql.NullTime
		if err := rows.Scan(&gid, &sg.ID, &sg.Position, &sg.Role, &sg.Kind, &sg.ContactID, &sg.UserID, &ways, &sg.Order, &sg.Status,
			&sg.submitterID, &sent, &signed, &declined, &sg.DeliveryNote, &sg.RemindersSent, &next, &stopped, &sg.invitationPending); err != nil {
			return err
		}
		sg.DeliverBy = strings.Split(ways, ",")
		sg.SentAt, sg.SignedAt, sg.DeclinedAt = tp(sent), tp(signed), tp(declined)
		if !stopped.Valid {
			sg.NextReminder = tp(next)
		}
		g := by[gid]
		g.Signers = append(g.Signers, sg)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, g := range gs {
		g.Status, g.Label = requestStatus(*g)
	}
	return nil
}

// requestStatus is signature.request.v1's status and a plain label.
func requestStatus(g Request) (string, string) {
	signed := zero
	for _, sg := range g.Signers {
		if sg.Status == "signed" {
			signed++
		}
	}
	switch g.State {
	case "processing_post_execution", "executed":
		return "completed", "Completed"
	case "declined":
		for _, sg := range g.Signers {
			if sg.Status == "declined" {
				return "declined", "Declined by " + sg.Role
			}
		}
		return "declined", "Declined"
	case "expired":
		return "expired", "Expired"
	case "voiding", "voided":
		return "voided", "Voided"
	case "sending":
		return "sending", "Sending"
	case "pending":
		return "pending", "Send pending"
	case "error":
		return "error", "Error"
	case "client_signed":
		return "partially_signed", "Awaiting countersignature"
	}
	if signed > zero {
		return "partially_signed", fmt.Sprintf("Signed by %d of %d", signed, len(g.Signers))
	}
	return "sent", "Awaiting signatures"
}

func (s *Server) requestView(ctx context.Context, id string) (Request, error) {
	g, found, err := s.requestByID(ctx, id)
	if err == nil && !found {
		err = errNotFound
	}
	return g, err
}

// Requests lists the requests on matter (any kind) the viewer can see, newest first.
func (s *Server) Requests(ctx context.Context, v viewer, matter, status string) ([]Request, error) {
	if !v.staff() {
		return nil, errNotFound
	}
	where, args := `true`, []any{}
	if matter != "" {
		where, args = `g.matter_id = $1`, append(args, matter)
	}
	rows, err := s.c.DB.QueryContext(ctx, `SELECT `+requestCols+requestFrom+` WHERE `+where+` ORDER BY g.created_at DESC`, args...)
	if err != nil {
		return nil, err
	}
	var all []*Request
	for rows.Next() {
		g, err := scanRequest(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		all = append(all, &g)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	vis := s.visible(v)
	var seen []*Request
	for _, g := range all {
		if vis.ok(ctx, g.MatterID) {
			seen = append(seen, g)
		}
	}
	if err := s.loadSigners(ctx, seen); err != nil {
		return nil, err
	}
	out := []Request{}
	for _, g := range seen {
		if status == "" || g.Status == status {
			out = append(out, *g)
		}
	}
	return out, nil
}

// GetRequest reads one request the viewer can see.
func (s *Server) GetRequest(ctx context.Context, a actor, id string) (Request, error) {
	g, found, err := s.requestByID(ctx, id)
	if err != nil {
		return Request{}, err
	}
	if !found {
		return Request{}, errNotFound
	}
	if _, err := s.core.GetMatter(ctx, a.auth, g.MatterID); err != nil {
		return Request{}, notFoundAs(err)
	}
	if g.Kind == "document" && (g.State == "sending" || g.State == "pending" || g.State == "error" || g.State == "sent") {
		if err := s.reconcileRequestDispatch(ctx, id, a); err != nil {
			s.c.Logf("lawpay-docuseal: recovering request %s: %v", id, err)
		}
		if current, err := s.requestView(ctx, id); err == nil {
			g = current
		}
	}
	return g, nil
}

// ---- void and resend ----

// VoidRequest archives an open document request in DocuSeal, so its links stop working.
func (s *Server) VoidRequest(ctx context.Context, a actor, id, reason string) (Request, error) {
	st, err := s.settings(ctx)
	if err != nil {
		return Request{}, err
	}
	if !st.DocumentsReady() {
		return Request{}, errNoDocuSeal
	}
	if !a.canEdit() {
		return Request{}, errForbidden
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return Request{}, invalidInput("validation_failed", "Give a reason.", "reason")
	}
	g, err := s.requestView(ctx, id)
	if err != nil {
		return Request{}, err
	}
	if _, err := s.core.GetMatter(ctx, a.auth, g.MatterID); err != nil {
		return Request{}, notFoundAs(err)
	}
	if g.Kind != "document" {
		return Request{}, fail(http.StatusConflict, "fee_agreement", "Void a fee agreement from its panel.")
	}
	busy := fail(http.StatusConflict, "not_voidable", "The request is being updated. Try voiding it again.")
	// A pending dispatch can still create a submission. Hold its lock while
	// checking for the submission and cancelling the create.
	if g.State == "pending" {
		lock, err := s.tryLockDispatch(ctx, id)
		if err != nil {
			return Request{}, err
		}
		if lock == nil {
			return Request{}, busy
		}
		defer discardRequestConnection(lock)
		g, err = s.requestView(ctx, id)
		if err != nil {
			return Request{}, err
		}
	}
	if g.Status == "completed" {
		return Request{}, fail(http.StatusConflict, "already_completed", "Everyone has signed, so it can't be voided.")
	}
	// An open request can be voided as soon as the sent update commits.
	// Serialize with invitation delivery, including unfinished first links.
	invitations, err := s.tryRequestLock(ctx, invitationLock, id)
	if err != nil {
		return Request{}, err
	}
	if invitations == nil {
		return Request{}, busy
	}
	defer discardRequestConnection(invitations)
	submission := g.submissionID
	if g.State == "pending" {
		var base string
		err := s.c.DB.QueryRowContext(ctx, `SELECT submission_id, docuseal_base_url FROM document_request_dispatches WHERE request_id = $1`, id).
			Scan(&submission, &base)
		if err != nil {
			return Request{}, err
		}
		if base != strings.TrimRight(st.DocuSealBase, "/") {
			return Request{}, errNoDocuSeal
		}
		if submission == "" && g.dispatchUnconfirmed {
			sub, err := s.docuseal(st).FindSubmission(ctx, ID+":"+id)
			if err != nil {
				return Request{}, err
			}
			if sub.Completed() {
				return Request{}, fail(http.StatusConflict, "already_completed", "Everyone has signed, so it can't be voided.")
			}
			submission = sub.ID
		}
	}
	res, err := s.c.DB.ExecContext(ctx, `UPDATE document_requests SET state = 'voiding', prior_state = state, void_reason = $2, last_action_by = $3, updated_at = $4
		WHERE id = $1 AND (state = 'sent' OR ((`+dispatchIsPending+`) AND ($5 <> '' OR dispatch_unconfirmed)))
		AND NOT EXISTS (SELECT 1 FROM document_request_failures WHERE request_id = $1)`,
		id, reason, a.userID, s.now(), submission)
	if err != nil {
		return Request{}, err
	}
	if n, _ := res.RowsAffected(); n == noRows {
		return Request{}, fail(http.StatusConflict, "not_voidable", "Only an open request or a confirmed pending send can be voided.")
	}
	bg := context.WithoutCancel(ctx)
	if submission != "" {
		if err := s.docuseal(st).Archive(bg, submission); err != nil && !adapters.DocuSealNotFound(err) {
			_ = s.setRequest(bg, id, `state = prior_state, last_error = $3`, "DocuSeal couldn't archive the submission: "+docusealMessage(err))
			return Request{}, fail(http.StatusBadGateway, "docuseal_failed", "DocuSeal couldn't void the request. Try again.")
		}
	}
	if err := s.setRequest(bg, id, `state = 'voided', voided_at = $3, last_error = '', dispatch_pending = false, dispatch_unconfirmed = false,
		docuseal_submission_id = COALESCE(NULLIF($4, ''), docuseal_submission_id)`, s.now(), submission); err != nil {
		return Request{}, err
	}
	s.deleteDispatch(bg, id, false)

	s.stopSigners(bg, id, "voided")
	s.event(bg, a.auth, "signature.voided", "signature_request", id, g.MatterID, g.Title+" voided: "+reason, false)
	s.contractEvent(bg, g, "signature.voided", "", map[string]any{"reason": reason})
	return s.requestView(bg, id)
}

// stopSigners stops every unsigned signer and their reminders.
func (s *Server) stopSigners(ctx context.Context, id, reason string) {
	_, _ = s.c.DB.ExecContext(ctx, `UPDATE signers SET status = 'stopped' WHERE request_id = $1 AND status IN ('waiting', 'sent')`, id)
	_, _ = s.c.DB.ExecContext(ctx, `UPDATE reminder_schedule SET stopped_at = $2, stop_reason = $3 WHERE request_id = $1 AND stopped_at IS NULL`,
		id, s.now(), reason)
}

// ResendSigner sends one signer a fresh email or text with the same link.
func (s *Server) ResendSigner(ctx context.Context, a actor, id, signer string) (Request, error) {
	st, err := s.settings(ctx)
	if err != nil {
		return Request{}, err
	}
	if !a.canEdit() {
		return Request{}, errForbidden
	}
	g, err := s.GetRequest(ctx, a, id)
	if err != nil {
		return Request{}, err
	}
	if g.Kind != "document" {
		return Request{}, fail(http.StatusConflict, "fee_agreement", "Resend a fee agreement from its panel.")
	}
	if g.State != "sent" {
		return Request{}, fail(http.StatusConflict, "not_sent", "Only an open request can be resent.")
	}
	lock, err := s.tryRequestLock(ctx, invitationLock, id)
	if err != nil {
		return Request{}, err
	}
	if lock == nil {
		return Request{}, invitationPending()
	}
	defer discardRequestConnection(lock)
	var pending bool
	if err := s.c.DB.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM signer_invitations i JOIN signers sg ON sg.id = i.signer_id
		WHERE i.request_id = $1 AND ($2 = '' OR sg.id = $2) AND sg.status = 'sent')`, id, signer).Scan(&pending); err != nil {
		return Request{}, err
	}
	if pending {
		return Request{}, invitationPending()
	}
	sent := false
	for _, sg := range g.Signers {
		if (signer == "" || sg.ID == signer) && sg.Status == "sent" {
			s.deliver(ctx, a.auth, st, g, sg, "resend")
			sent = true
		}
	}
	if !sent {
		if signer == "" {
			return Request{}, fail(http.StatusConflict, "not_sent", "No signer is waiting for the link.")
		}
		for _, sg := range g.Signers {
			if sg.ID == signer {
				return Request{}, fail(http.StatusConflict, "not_sent", sg.Role+" isn't waiting for the link.")
			}
		}
		return Request{}, errNotFound
	}
	return s.requestView(ctx, id)
}

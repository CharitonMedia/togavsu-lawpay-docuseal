package lawpaydocuseal

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/CharitonMedia/togavsu-lawpay-docuseal/adapters"
	"github.com/CharitonMedia/togavsu-lawpay-docuseal/internal/coreapi"
)

const dispatchLock = "lawpay-docuseal request dispatch"

type requestDispatch struct {
	id, base, lookupReason, archiveReason string
	submissionID, uploadID                string
	sentAt                                time.Time
	expires                               sql.NullTime
	every, most                           int
	started, attempted                    bool
	options                               dispatchOptions
	lock                                  *sql.Conn
}

// Only the source references and signing options survive a process restart.
type dispatchOptions struct {
	PDFFileID            string                 `json:"pdf_file_id,omitempty"`
	PDFVersionID         string                 `json:"pdf_version_id,omitempty"`
	PDFName              string                 `json:"pdf_name,omitempty"`
	Fields               []adapters.PlacedField `json:"fields,omitempty"`
	TemplateMapID        string                 `json:"template_map_id,omitempty"`
	TemplateUpdatedAt    string                 `json:"template_updated_at,omitempty"`
	TemplateMapUpdatedAt time.Time              `json:"template_map_updated_at,omitzero"`
}

type dispatchPayload struct {
	template *adapters.SubmissionRequest
	pdf      *adapters.PDFRequest
}

type sentRequestOutcome struct {
	SubmissionID, AuditURL, SentFileID string
	Signers                            []sentRequestSigner
	ShareExecuted                      bool
}

type sentRequestSigner struct {
	ID, SubmitterID, SealedLink string
}

func (d *requestDispatch) externalID() string { return ID + ":" + d.id }

func (d *requestDispatch) insert(ctx context.Context, tx *sql.Tx) error {
	raw, err := json.Marshal(d.options)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO document_request_dispatches
		(request_id, docuseal_base_url, sent_at, expires_at, reminder_every, reminder_max, create_options, create_attempted)
		VALUES ($1, $2, $3, $4, $5, $6, $7, false)`, d.id, d.base, d.sentAt, d.expires, d.every, d.most, raw)
	return err
}

func (d *requestDispatch) start(ctx context.Context, db *sql.DB) (bool, error) {
	if err := d.lock.PingContext(ctx); err != nil {
		return false, err
	}
	res, err := db.ExecContext(ctx, `UPDATE document_request_dispatches SET started = true
		WHERE request_id = $1 AND NOT started AND EXISTS (
			SELECT 1 FROM document_requests WHERE id = $1 AND state = 'sending')`, d.id)
	if err == nil {
		var n int64
		n, err = res.RowsAffected()
		if err == nil {
			return n == oneRow, nil
		}
	}
	// Read on the advisory lock's connection. A committed marker lets the
	// original worker continue even if the UPDATE's reply was lost.
	var allowed bool
	readErr := d.lock.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM document_request_dispatches d
		JOIN document_requests r ON r.id = d.request_id
		WHERE d.request_id = $1 AND d.started AND NOT d.create_attempted AND r.state = 'sending')`, d.id).Scan(&allowed)
	return allowed, readErr
}

func (d *requestDispatch) markCreateAttempted(ctx context.Context) error {
	const eligible = `request_id = $1 AND started AND create_options IS NOT NULL
		AND EXISTS (SELECT 1 FROM document_requests WHERE id = $1 AND ` + dispatchCanSettle + `)
		AND NOT EXISTS (SELECT 1 FROM document_request_failures WHERE request_id = $1)`
	res, err := d.lock.ExecContext(ctx, `UPDATE document_request_dispatches
		SET create_attempted = true WHERE `+eligible, d.id)
	if err == nil {
		if n, countErr := res.RowsAffected(); countErr == nil && n == oneRow {
			return nil
		}
		err = errNoRows
	}
	// Only the session holding the advisory lock can confirm an ambiguous
	// update and continue. A disconnected session leaves recovery to a follower.
	var attempted bool
	if readErr := d.lock.QueryRowContext(ctx, `SELECT create_attempted FROM document_request_dispatches
		WHERE `+eligible, d.id).Scan(&attempted); readErr == nil && attempted {
		return nil
	}
	return err
}

func (d *requestDispatch) prepare(order string, signers []resolvedSigner, tm TemplateMap, tpl adapters.Template,
	values map[string]string, pdf []byte) dispatchPayload {
	dsOrder := "random"
	if order == orderInOrder && distinctOrders(signers) {
		dsOrder = "preserved"
	}
	sorted := append([]resolvedSigner(nil), signers...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Order < sorted[j].Order })
	subs := make([]adapters.SubmitterRequest, 0, len(sorted))
	for _, sg := range sorted {
		sr := adapters.SubmitterRequest{Role: sg.Role, Name: sg.name, Email: sg.email, Phone: sg.phone}
		for _, fm := range tm.FieldMap {
			if v := values[fm.Token]; v != "" && fieldRole(tpl, fm.Field, sorted) == sg.Role {
				sr.Fields = append(sr.Fields, adapters.Field{Name: fm.Field, Value: v})
			}
		}
		subs = append(subs, sr)
	}
	subs[zero].ExternalID = d.externalID()
	if d.options.TemplateMapID != "" {
		return dispatchPayload{template: &adapters.SubmissionRequest{TemplateID: tm.DocuSealTemplateID,
			ExpireAt: d.expires.Time, Submitters: subs, Order: dsOrder}}
	}
	return dispatchPayload{pdf: &adapters.PDFRequest{Name: d.options.PDFName, File: pdf, Fields: d.options.Fields,
		Submitters: subs, ExpireAt: d.expires.Time, Order: dsOrder}}
}

func (p dispatchPayload) create(ctx context.Context, ds adapters.DocuSeal) (adapters.Submission, error) {
	if p.template != nil {
		return ds.CreateSubmission(ctx, *p.template)
	}
	return ds.CreateFromPDF(ctx, *p.pdf)
}

func (s *Server) checkDispatchSource(ctx context.Context, auth coreapi.Auth, g Request, opts dispatchOptions) error {
	_, err := s.openSigningMatter(ctx, auth, g.MatterID)
	if err != nil || g.FileID == "" {
		return err
	}
	checkFile := func(id string) error {
		f, err := s.core.GetFileInfo(ctx, auth, id)
		if err != nil {
			return notFoundAs(err)
		}
		if f.Matter() != g.MatterID || f.TrashedAt != nil {
			return invalidInput("file_not_signable", "The saved file is no longer available on this matter.", "file_id")
		}
		return nil
	}
	if err := checkFile(g.FileID); err != nil {
		return err
	}
	if opts.PDFFileID != g.FileID {
		return checkFile(opts.PDFFileID)
	}
	return nil
}

func (s *Server) prepareDispatchRetry(ctx context.Context, auth coreapi.Auth, ds adapters.DocuSeal, d *requestDispatch,
	g Request) (dispatchPayload, error) {
	m, err := s.openSigningMatter(ctx, auth, g.MatterID)
	if err != nil {
		return dispatchPayload{}, err
	}
	a := actor{auth: auth}
	input := make([]SignerInput, len(g.Signers))
	for i, sg := range g.Signers {
		input[i] = SignerInput{Role: sg.Role, ContactID: sg.ContactID, UserID: sg.UserID,
			DeliverBy: sg.DeliverBy, PhoneE164: sg.textTo, Order: sg.Order}
	}
	signers, err := s.resolveSigners(ctx, a, m, input, g.Order)
	if err != nil {
		return dispatchPayload{}, err
	}
	var tm TemplateMap
	var tpl adapters.Template
	var values map[string]string
	var pdf []byte
	if g.Source == "template" {
		tm, err = s.templateMapFor(ctx, d.options.TemplateMapID, zero)
		if err != nil {
			return dispatchPayload{}, err
		}
		versionChanged := invalidInput("template_changed", "The saved DocuSeal template version could not be confirmed. You can void this request and send it again.")
		if g.DocuSealTemplateID == nil || tm.DocuSealTemplateID != *g.DocuSealTemplateID ||
			!tm.UpdatedAt.Equal(d.options.TemplateMapUpdatedAt) || d.options.TemplateUpdatedAt == "" {
			return dispatchPayload{}, versionChanged
		}
		tpl, err = ds.TemplateDetail(ctx, tm.DocuSealTemplateID)
		if err != nil {
			return dispatchPayload{}, err
		}
		if tpl.UpdatedAt != d.options.TemplateUpdatedAt {
			return dispatchPayload{}, versionChanged
		}
		if err := matchTemplate(tm, tpl, signers); err != nil {
			return dispatchPayload{}, err
		}
		if len(tm.FieldMap) != zero {
			values, err = s.tokenValues(ctx, a, m, signers, d.sentAt)
			if err != nil {
				return dispatchPayload{}, err
			}
		}
	} else {
		if d.options.PDFFileID == "" || d.options.PDFVersionID == "" {
			return dispatchPayload{}, invalidInput("file_not_signable", "The saved PDF version is unavailable.", "file_id")
		}
		f := coreapi.FileInfo{ID: d.options.PDFFileID, CurrentVersionID: d.options.PDFVersionID}
		pdf, _, err = s.readSignablePDF(ctx, a, f)
		if err != nil {
			return dispatchPayload{}, err
		}
	}
	return d.prepare(g.Order, signers, tm, tpl, values, pdf), nil
}

func dispatchPreparationFailure(err error) string {
	switch asAppError(err).Code {
	case "matter_closed":
		return "This matter is closed, so nothing on it can be sent for signature."
	case "not_found", "forbidden":
		return "The saved file or matter was not found for the sender."
	case "template_changed":
		return "The saved DocuSeal template version could not be confirmed. You can void this request and send it again."
	default:
		return "The saved document or signer information is unavailable. Check the request and try again."
	}
}

func (s *Server) markDispatchPending(ctx context.Context, id string) error {
	_, err := s.c.DB.ExecContext(ctx, `UPDATE document_requests SET dispatch_pending = true, state = 'error', updated_at = $2
		WHERE id = $1 AND (state = 'sending' OR (state = 'error' AND dispatch_unconfirmed AND NOT dispatch_pending))`, id, s.now())
	return err
}

func (s *Server) tryLockDispatch(ctx context.Context, id string) (*sql.Conn, error) {
	return s.tryRequestLock(ctx, dispatchLock, id)
}

func (s *Server) tryRequestLock(ctx context.Context, namespace, id string) (*sql.Conn, error) {
	conn, err := s.requestLockConnection(ctx)
	if err != nil {
		return nil, err
	}
	var locked bool
	err = conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1)`, requestLockID(namespace, id)).Scan(&locked)
	if err != nil || !locked {
		discardRequestConnection(conn)
		return nil, err
	}
	return conn, nil
}

func (d *requestDispatch) close() {
	if d.lock != nil {
		discardRequestConnection(d.lock)
		d.lock = nil
	}
}

// keepDispatchWrite transfers the lock to a writer holding the answer in memory.
// Shutdown drains these writers. Once saved, any instance can finish the request.
func (s *Server) keepDispatchWrite(d *requestDispatch, write func(context.Context) error) {
	lock := d.lock
	d.lock = nil
	s.requestWrites.Go(func() {
		defer discardRequestConnection(lock)
		s.retryPendingRequestWrite(write)
	})
}

func (s *Server) rememberDispatchLookupFailure(ctx context.Context, d *requestDispatch, reason string) {
	id := d.id
	write := func(ctx context.Context) error {
		_, err := s.c.DB.ExecContext(ctx, `UPDATE document_request_dispatches SET lookup_reason = $2 WHERE request_id = $1`, id, reason)
		return err
	}
	if err := write(ctx); err != nil {
		s.keepDispatchWrite(d, write)
	}
}

func (s *Server) finishDispatch(ctx context.Context, auth coreapi.Auth, st Settings, d *requestDispatch,
	g Request, sub adapters.Submission, keepArchived bool) (Request, error) {
	undo := func(reason string) (Request, error) {
		if err := s.archiveDispatch(ctx, st, d, g, sub, reason, keepArchived); err != nil {
			return Request{}, err
		}
		return Request{}, fail(http.StatusBadGateway, "send_failed", "The document wasn't sent. "+reason)
	}
	if d.submissionID == "" {
		save := func(ctx context.Context) error {
			_, err := s.c.DB.ExecContext(ctx, `UPDATE document_request_dispatches SET submission_id = $2, create_options = NULL
				WHERE request_id = $1`, d.id, sub.ID)
			return err
		}
		if err := save(ctx); err != nil {
			s.keepDispatchWrite(d, save)
			return Request{}, err
		}
		d.submissionID = sub.ID
	}
	if err := d.lock.PingContext(ctx); err != nil {
		return Request{}, err
	}
	if strings.EqualFold(sub.Status, "expired") {
		return s.requestViewAfterExpiry(ctx, d, g, sub)
	}
	out := sentRequestOutcome{SubmissionID: sub.ID, AuditURL: sub.AuditURL, SentFileID: g.SentFileID}
	ended := sub.Completed() || submissionDeclined(sub)
	for _, signer := range g.Signers {
		out.ShareExecuted = out.ShareExecuted || sharesWithSigner(signer.ContactID, signer.Kind, signer.DeliverBy)
		submitter, ok := sub.Submitter(signer.Role)
		if !ok || submitter.ID == "" {
			if ended {
				continue
			}
			return undo("DocuSeal didn't return the " + signer.Role + " signer.")
		}
		if submitter.SigningURL == "" && !ended && !strings.EqualFold(submitter.Status, "completed") {
			return undo("DocuSeal didn't return a signing link for the " + signer.Role + " signer.")
		}
		var sealed string
		if submitter.SigningURL != "" {
			var err error
			sealed, err = s.sealLink(signer.ID, submitter.SigningURL)
			if err != nil {
				return undo("The signing link couldn't be stored safely.")
			}
		}
		out.Signers = append(out.Signers, sentRequestSigner{signer.ID, submitter.ID, sealed})
	}
	if out.ShareExecuted && out.SentFileID == "" && !ended {
		if auth.Context == "" {
			return Request{}, errDispatchNeedsSender
		}
		file, err := s.publishDispatchPDF(ctx, auth, st, d, g, sub)
		if err != nil {
			if coreapi.Is(err, http.StatusBadRequest) || coreapi.Is(err, http.StatusUnprocessableEntity) {
				return undo("The copy for the client portal couldn't be filed on the matter.")
			}
			return Request{}, err
		}
		out.SentFileID = file.ID
	}

	id := d.id
	var saved []byte
	save := func(ctx context.Context) error {
		raw, err := json.Marshal(out)
		if err != nil {
			return err
		}
		return s.c.DB.QueryRowContext(ctx, `UPDATE document_request_dispatches SET sent_outcome = COALESCE(sent_outcome, $2)
			WHERE request_id = $1 AND archive_reason = '' RETURNING sent_outcome`, id, raw).Scan(&saved)
	}
	if err := s.retryRequestWrite(ctx, "saving DocuSeal send outcome", id, save); err != nil {
		if !errors.Is(err, errNoRows) {
			s.keepDispatchWrite(d, func(ctx context.Context) error {
				err := save(ctx)
				if errors.Is(err, errNoRows) {
					return nil
				}
				return err
			})
		}
		return Request{}, err
	}
	if err := json.Unmarshal(saved, &out); err != nil {
		return Request{}, err
	}
	if err := s.applySentOutcome(ctx, auth, st, d, out, sub); err != nil {
		return Request{}, err
	}
	return s.requestView(ctx, id)
}

func (s *Server) publishDispatchPDF(ctx context.Context, auth coreapi.Auth, st Settings, d *requestDispatch,
	g Request, sub adapters.Submission) (coreapi.File, error) {
	name := g.Title + " (sent for signature).pdf"
	if d.uploadID == "" {
		pdf, err := s.docuseal(st).CurrentPDF(ctx, sub.ID)
		if err != nil {
			return coreapi.File{}, err
		}
		upload, err := s.core.StageFile(ctx, auth, g.MatterID, name, "application/pdf", pdf)
		if err != nil {
			return coreapi.File{}, err
		}
		if upload == "" {
			return coreapi.File{}, errors.New("Core returned no upload ID")
		}
		// A worker whose advisory session disconnected may still have an upload.
		// Every publisher must use the first upload ID saved for the request.
		save := func(ctx context.Context, saved *string) error {
			return s.c.DB.QueryRowContext(ctx, `UPDATE document_request_dispatches
				SET portal_upload_id = COALESCE(NULLIF(portal_upload_id, ''), $2)
				WHERE request_id = $1 AND EXISTS (SELECT 1 FROM document_requests WHERE id = $1 AND `+dispatchCanSettle+`)
				RETURNING portal_upload_id`, d.id, upload).Scan(saved)
		}
		if err := save(ctx, &d.uploadID); err != nil {
			if !errors.Is(err, errNoRows) {
				s.keepDispatchWrite(d, func(ctx context.Context) error {
					var saved string
					err := save(ctx, &saved)
					if errors.Is(err, errNoRows) {
						return nil
					}
					return err
				})
			}
			return coreapi.File{}, err
		}
	}
	auth.Idempotency = "lpds-sent-" + g.ID
	file, err := s.core.PublishFile(ctx, auth, d.uploadID, g.MatterID, name, true)
	if err == nil && file.ID == "" {
		err = errors.New("Core returned no published file ID")
	}
	return file, err
}

func (s *Server) requestViewAfterExpiry(ctx context.Context, d *requestDispatch, g Request, sub adapters.Submission) (Request, error) {
	if _, err := s.expireDocumentRequest(ctx, g, sub.ID, true); err != nil {
		return Request{}, err
	}
	s.deleteDispatch(ctx, d.id, false)
	return s.requestView(ctx, d.id)
}

func (s *Server) archiveDispatch(ctx context.Context, st Settings, d *requestDispatch, g Request, sub adapters.Submission,
	reason string, keepArchived bool) error {
	// Save the reason before asking DocuSeal to archive. If its answer is lost,
	// a follower can recognize the archived submission and use the same reason.
	if d.archiveReason == "" {
		save := func(ctx context.Context, saved *string) error {
			return s.c.DB.QueryRowContext(ctx, `UPDATE document_request_dispatches
				SET archive_reason = COALESCE(NULLIF(archive_reason, ''), $2)
				WHERE request_id = $1 AND sent_outcome IS NULL
				AND EXISTS (SELECT 1 FROM document_requests WHERE id = $1 AND `+dispatchCanSettle+`)
				RETURNING archive_reason`, d.id, reason).Scan(saved)
		}
		if err := save(ctx, &d.archiveReason); err != nil {
			if !errors.Is(err, errNoRows) {
				s.keepDispatchWrite(d, func(ctx context.Context) error {
					var saved string
					err := save(ctx, &saved)
					if errors.Is(err, errNoRows) {
						return nil
					}
					return err
				})
			}
			return err
		}
		reason = d.archiveReason
	}
	if err := s.docuseal(st).Archive(ctx, sub.ID); err != nil && !adapters.DocuSealNotFound(err) {
		var refusal *adapters.DocuSealError
		if !errors.As(err, &refusal) || (refusal.HTTPStatus != http.StatusBadRequest && refusal.HTTPStatus != http.StatusUnprocessableEntity) {
			return err
		}
		s.finishDispatchFailure(ctx, d, "Orphan DocuSeal submission "+sub.ID+" could not be archived after: "+reason, true)
		s.openException(ctx, exception{Kind: "docuseal_orphan", MatterID: g.MatterID, SigningID: g.ID, TransactionID: sub.ID,
			Detail: "A DocuSeal submission was left behind after a failed send. Archive it in DocuSeal."})
		return nil
	}
	if !keepArchived {
		if err := s.deleteArchivedRequest(ctx, g.ID); err == nil {
			return nil
		}
	}
	s.finishDispatchFailure(ctx, d, reason, false)
	return nil
}

func (s *Server) finishDispatchFailure(ctx context.Context, d *requestDispatch, reason string, clearSubmission bool) {
	if err := s.retryRequestWrite(ctx, "recording failed request", d.id, func(ctx context.Context) error {
		return s.applyDispatchFailure(ctx, d.id, reason, clearSubmission)
	}); err == nil {
		s.deleteDispatch(ctx, d.id, false)
		return
	}
	id := d.id
	save := func(ctx context.Context) error {
		_, err := s.c.DB.ExecContext(ctx, `INSERT INTO document_request_failures (request_id, reason, clear_submission)
			VALUES ($1, $2, $3) ON CONFLICT (request_id) DO NOTHING`, id, reason, clearSubmission)
		return err
	}
	if err := s.retryRequestWrite(ctx, "saving fallback for failed request", id, save); err != nil {
		s.keepDispatchWrite(d, save)
	}
}

func (s *Server) applyDispatchFailure(ctx context.Context, id, reason string, clearSubmission bool) error {
	_, err := s.c.DB.ExecContext(ctx, `UPDATE document_requests SET state = 'error', last_error = $3,
		docuseal_submission_id = CASE WHEN $4 THEN NULL ELSE docuseal_submission_id END, updated_at = $2, dispatch_unconfirmed = false, dispatch_pending = false
		WHERE id = $1 AND (`+dispatchCanSettle+` OR (state = 'sent'
			AND EXISTS (SELECT 1 FROM document_request_dispatches WHERE request_id = $1)))`, id, s.now(), reason, clearSubmission)
	return err
}

// Keep interrupted work recoverable within the existing state constraint.
// dispatch_unconfirmed also recognizes pending rows left by older versions.
const dispatchIsPending = `state = 'error' AND (dispatch_pending OR dispatch_unconfirmed)`

const dispatchCanSettle = `(state = 'sending' OR (` + dispatchIsPending + `))`

func (s *Server) reportMissingSubmission(ctx context.Context, d requestDispatch, reason string) error {
	tx, err := s.c.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// Lock the outbox row first so a known outcome cannot be overwritten.
	var saved bool
	err = tx.QueryRowContext(ctx, `SELECT sent_outcome IS NOT NULL FROM document_request_dispatches WHERE request_id = $1 FOR UPDATE`, d.id).Scan(&saved)
	if errors.Is(err, errNoRows) {
		return nil
	}
	if err != nil || saved {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE document_requests SET dispatch_pending = true, state = 'error', last_error = $2, updated_at = $3,
		dispatch_unconfirmed = true
		WHERE id = $1 AND `+dispatchCanSettle+` AND (NOT dispatch_pending OR NOT dispatch_unconfirmed OR last_error <> $2)
		AND NOT EXISTS (SELECT 1 FROM document_request_failures WHERE request_id = $1)`, d.id, reason, s.now()); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Server) applySentOutcome(ctx context.Context, auth coreapi.Auth, st Settings, d *requestDispatch,
	out sentRequestOutcome, sub adapters.Submission) error {
	if err := s.storeDispatchLinks(ctx, d.id, out); err != nil {
		return err
	}
	state, err := s.markRequestSent(ctx, d.id, d.sentAt, d.expires, d.every, d.most)
	if err != nil {
		return err
	}
	invitationsSettled := false
	if state == "sent" {
		g, found, err := s.requestByID(ctx, d.id)
		if err != nil {
			return err
		}
		if found && g.State == "sent" {
			// Read after linking so events that arrived before the submission
			// could be routed are reflected before we queue an invitation.
			if !sub.Completed() && !submissionDeclined(sub) {
				sub, err = s.docuseal(st).Submission(ctx, out.SubmissionID)
				if err != nil {
					return err
				}
				if sub.ID != out.SubmissionID {
					return errors.New("DocuSeal returned a different submission")
				}
			}
			ended, err := s.reconcileDispatchSigners(ctx, st, g, sub)
			if err != nil {
				return err
			}
			if !ended {
				if auth.Context == "" {
					return errDispatchNeedsSender
				}
				if err := s.sendNext(ctx, auth, st, g); err != nil {
					return err
				}
				invitationsSettled = true
			}
		}
	}
	s.deleteDispatch(ctx, d.id, invitationsSettled)
	return nil
}

func (s *Server) flushRequestSentEvent(ctx context.Context, auth coreapi.Auth, sender, id string) error {
	if auth.Context == "" || sender == "" {
		return nil
	}
	var matter, title string
	err := s.c.DB.QueryRowContext(ctx, `SELECT matter_id, title FROM document_requests
		WHERE id = $1 AND sent_by = $2 AND sent_event_pending`, id, sender).Scan(&matter, &title)
	if errors.Is(err, errNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	auth.Idempotency = "lpds-signature-sent-" + id
	if err := s.core.Event(ctx, auth, "signature.sent", "signature_request", id, matter, title+" sent for signature", false); err != nil {
		return err
	}
	_, err = s.c.DB.ExecContext(ctx, `UPDATE document_requests SET sent_event_pending = false WHERE id = $1`, id)
	return err
}

func (s *Server) markRequestSent(ctx context.Context, id string, sentAt time.Time, expiresAt sql.NullTime, every, most int) (string, error) {
	state := "sending"
	readState := func(ctx context.Context) error {
		state = ""
		var current string
		if err := s.c.DB.QueryRowContext(ctx, `SELECT CASE WHEN `+dispatchCanSettle+`
			THEN 'sending' ELSE state END FROM document_requests WHERE id = $1`, id).Scan(&current); err != nil {
			return err
		}
		state = current
		return nil
	}
	markSent := func(ctx context.Context) error {
		if state == "" {
			if err := readState(ctx); err != nil {
				return err
			}
			if state != "sending" {
				return nil
			}
		}
		res, err := s.c.DB.ExecContext(ctx, `UPDATE document_requests SET state = 'sent', sent_at = $3, expires_at = $4, sent_event_pending = true,
			reminder_every = $5, reminder_max = $6, updated_at = $2, last_error = '', dispatch_unconfirmed = false, dispatch_pending = false
			WHERE id = $1 AND `+dispatchCanSettle+`
			AND NOT EXISTS (SELECT 1 FROM document_request_failures WHERE request_id = $1)`,
			id, s.now(), sentAt, expiresAt, every, most)
		if err == nil {
			var rows int64
			rows, err = res.RowsAffected()
			if err == nil && rows == oneRow {
				state = "sent"
				return nil
			}
			if err == nil {
				err = errors.New("sent update did not change the request")
			}
		}
		if readErr := readState(ctx); readErr != nil {
			return readErr
		}
		if state == "sending" {
			return err
		}
		return nil
	}
	err := s.retryRequestWrite(ctx, "recording sent request", id, markSent)
	return state, err
}

func (s *Server) storeDispatchLinks(ctx context.Context, id string, out sentRequestOutcome) error {
	tx, err := s.c.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `UPDATE document_requests SET docuseal_submission_id = $2, audit_url = $3, sent_file_id = NULLIF($4, ''),
		share_executed_with_client = share_executed_with_client OR $5
		WHERE id = $1 AND `+dispatchCanSettle, id, out.SubmissionID, out.AuditURL, out.SentFileID, out.ShareExecuted)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == noRows {
		return err
	}
	for _, sg := range out.Signers {
		if _, err := tx.ExecContext(ctx, `UPDATE signers SET docuseal_submitter_id = $3, signing_link_sealed = $4
			WHERE request_id = $1 AND id = $2`, id, sg.ID, sg.SubmitterID, sg.SealedLink); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Keep dispatches with invitations outstanding or an unconfirmed create that
// could still appear in DocuSeal after a void.
func (s *Server) deleteDispatch(ctx context.Context, id string, invitationsSettled bool) {
	if _, err := s.c.DB.ExecContext(ctx, `DELETE FROM document_request_dispatches d USING document_requests r
		WHERE d.request_id = $1 AND r.id = d.request_id AND r.state <> 'voiding'
		AND NOT `+dispatchCanSettle+` AND (r.state <> 'sent' OR ($2 AND NOT EXISTS (
			SELECT 1 FROM signer_invitations WHERE request_id = d.request_id)))
		AND NOT (r.state = 'voided' AND r.docuseal_submission_id IS NULL AND COALESCE(d.create_attempted, d.started))`, id, invitationsSettled); err != nil {
		s.c.Logf("lawpay-docuseal: clearing dispatch for %s: %v", id, err)
	}
}

func (s *Server) reconcileRequestDispatch(ctx context.Context, id string, fresh actor) error {
	err := s.reconcileDispatch(ctx, id, fresh)
	if fresh.canEdit() {
		err = errors.Join(err, s.flushRequestSentEvent(ctx, fresh.auth, fresh.userID, id))
	}
	return err
}

func (s *Server) reconcileDispatch(ctx context.Context, id string, fresh actor) error {
	d := requestDispatch{id: id}
	var exists bool
	if err := s.c.DB.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM document_request_dispatches WHERE request_id = $1
		UNION ALL SELECT 1 FROM document_requests WHERE id = $1 AND state = 'voiding')`, id).Scan(&exists); err != nil || !exists {
		return err
	}
	lock, err := s.tryLockDispatch(ctx, id)
	if err != nil || lock == nil {
		return err
	}
	d.lock = lock
	defer d.close()

	g, found, err := s.requestByID(ctx, id)
	if err != nil || !found {
		return err
	}
	if g.State == "voiding" {
		return s.recoverRequestVoid(ctx, &d, g)
	}
	var state, failure string
	var pending, clearSubmission bool
	var raw, options []byte
	err = s.c.DB.QueryRowContext(ctx, `SELECT d.started, COALESCE(d.create_attempted, d.started), d.create_options, d.docuseal_base_url, d.sent_at, d.expires_at,
		d.reminder_every, d.reminder_max, d.lookup_reason, d.archive_reason, d.sent_outcome, r.state, r.dispatch_pending OR r.dispatch_unconfirmed,
		COALESCE(f.reason, ''), COALESCE(f.clear_submission, false), d.submission_id, d.portal_upload_id
		FROM document_request_dispatches d JOIN document_requests r ON r.id = d.request_id
		LEFT JOIN document_request_failures f ON f.request_id = d.request_id WHERE d.request_id = $1`, id).
		Scan(&d.started, &d.attempted, &options, &d.base, &d.sentAt, &d.expires, &d.every, &d.most, &d.lookupReason, &d.archiveReason,
			&raw, &state, &pending, &failure, &clearSubmission, &d.submissionID, &d.uploadID)
	if errors.Is(err, errNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	switch {
	case state == "voided" && d.attempted && g.submissionID == "":
		// A void can race with the arrival of an uncertain POST. Keep only
		// the lookup until DocuSeal shows a submission we can archive.
	case failure != "":
		if err := s.applyDispatchFailure(ctx, id, failure, clearSubmission); err != nil {
			return err
		}
		s.deleteDispatch(ctx, id, false)
		return nil
	case docTerminal[state] && !pending, state == "processing_post_execution":
		s.deleteDispatch(ctx, id, false)
		return nil
	case !d.started:
		s.finishDispatchFailure(ctx, &d, "The request stopped before it could be sent.", false)
		return nil
	case state == "sending", state == "error":
		if err := s.markDispatchPending(ctx, id); err != nil {
			return err
		}
	}
	var auth coreapi.Auth
	if fresh.userID != "" && fresh.userID == g.SentBy && fresh.canEdit() {
		auth = fresh.auth
	}
	var out sentRequestOutcome
	if len(raw) > zero {
		if err := json.Unmarshal(raw, &out); err != nil {
			return err
		}
		d.submissionID = firstNonEmpty(d.submissionID, out.SubmissionID)
	}
	st, err := s.settings(ctx)
	if err != nil {
		return err
	}
	if st.DocuSealKey == "" || d.base != strings.TrimRight(st.DocuSealBase, "/") {
		return errors.New("DocuSeal settings for this request are unavailable")
	}
	ds := s.docuseal(st)
	var sub adapters.Submission
	if d.submissionID == "" {
		// FindSubmission resolves the external ID and reads the current submission.
		sub, err = ds.FindSubmission(ctx, d.externalID())
	} else {
		sub, err = ds.Submission(ctx, d.submissionID)
		if adapters.DocuSealNotFound(err) && d.archiveReason != "" {
			s.finishDispatchFailure(ctx, &d, d.archiveReason, false)
			return nil
		}
		if err == nil && sub.ID != d.submissionID {
			return errors.New("DocuSeal returned a different submission")
		}
	}
	if err != nil {
		return err
	}
	if state == "voided" {
		if sub.ID != "" {
			if sub.Completed() {
				if err := s.completeRequestFromState(ctx, st, id, s.now(), "voided", sub.ID); err != nil {
					return err
				}
				s.deleteDispatch(ctx, id, false)
				return nil
			}
			if !sub.Archived {
				if err := ds.Archive(ctx, sub.ID); err != nil && !adapters.DocuSealNotFound(err) {
					return err
				}
			}
			if err := s.setRequest(ctx, id, `docuseal_submission_id = $3`, sub.ID); err != nil {
				return err
			}
			s.deleteDispatch(ctx, id, false)
		}
		return nil
	}
	if sub.ID == "" {
		if !g.dispatchUnconfirmed {
			reason := firstNonEmpty(d.lookupReason, "No submission was found in DocuSeal.")
			if err := s.reportMissingSubmission(ctx, d, reason); err != nil {
				return err
			}
		}
		if len(options) == zero || auth.Context == "" {
			return nil
		}
		if err := json.Unmarshal(options, &d.options); err != nil {
			return err
		}
		payload, err := s.prepareDispatchRetry(ctx, auth, ds, &d, g)
		if err != nil {
			return s.reportMissingSubmission(ctx, d, dispatchPreparationFailure(err))
		}
		if d.attempted {
			// An earlier POST may have become visible while Core read the source.
			sub, err = ds.FindSubmission(ctx, d.externalID())
			if err != nil {
				return err
			}
		}
		if sub.ID == "" {
			_, err = s.createDispatch(ctx, auth, st, &d, g, payload, true, false)
			return err
		}
	}
	if sub.Archived {
		s.finishDispatchFailure(ctx, &d, firstNonEmpty(d.archiveReason, "The DocuSeal submission was archived before the send finished."), false)
		return nil
	}
	if d.archiveReason != "" {
		return s.archiveDispatch(ctx, st, &d, g, sub, d.archiveReason, true)
	}
	if strings.EqualFold(sub.Status, "expired") {
		_, err := s.requestViewAfterExpiry(ctx, &d, g, sub)
		return err
	}
	if len(raw) > zero {
		err = s.applySentOutcome(ctx, auth, st, &d, out, sub)
	} else {
		_, err = s.finishDispatch(ctx, auth, st, &d, g, sub, true)
	}
	if errors.Is(err, errDispatchNeedsSender) {
		return nil
	}
	return err
}

var errDispatchNeedsSender = errors.New("the sender's authorization for this dispatch is unavailable")

func (s *Server) runRequestRecovery(ctx context.Context) {
	for delay := requestWriteBackoff; ctx.Err() == nil; delay = min(delay*two, requestReleaseMaxBackoff) {
		s.recoverRequestDispatches(ctx)
		s.recoverSignerInvitations(ctx)
		s.recoverRequestPDFs(ctx)
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

func (s *Server) recoverRequestDispatches(ctx context.Context) {
	rows, err := s.c.DB.QueryContext(ctx, `SELECT request_id FROM document_request_dispatches
		UNION SELECT id FROM document_requests WHERE state = 'voiding' ORDER BY request_id`)
	if err != nil {
		return
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			break
		}
		ids = append(ids, id)
	}
	_ = rows.Close()
	for _, id := range ids {
		if err := s.reconcileRequestDispatch(ctx, id, actor{}); err != nil && ctx.Err() == nil {
			s.c.Logf("lawpay-docuseal: recovering request %s: %v", id, err)
		}
	}
}

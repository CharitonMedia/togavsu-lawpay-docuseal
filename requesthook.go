package lawpaydocuseal

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/CharitonMedia/togavsu-lawpay-docuseal/adapters"
	"github.com/CharitonMedia/togavsu-lawpay-docuseal/internal/coreapi"
)

// After signing (PRD 11.6): DocuSeal's webhook moves a document request's signers on,
// files the executed PDF and audit trail when everyone has signed, and ends the request
// on a decline or expiry. Every change is a compare-and-set, so a repeated webhook
// changes nothing more.

// docTerminal are the states a document request never leaves.
var docTerminal = map[string]bool{"executed": true, "voided": true, "error": true, "declined": true, "expired": true}

func (s *Server) applyDocument(ctx context.Context, st Settings, ev DocuSealEvent, id string) (string, string, error) {
	g, found, err := s.requestByID(ctx, id)
	if err != nil {
		return "", "", err
	}
	if !found {
		return "orphan", "", nil
	}
	if docTerminal[g.State] {
		return "terminal", g.ID, nil
	}
	at := s.now()
	if t, err := time.Parse(time.RFC3339Nano, ev.Timestamp); err == nil {
		at = t.UTC()
	}
	var signer *RequestSigner
	for i, sg := range g.Signers {
		if (ev.SubmitterID != "" && sg.submitterID == ev.SubmitterID) || (ev.Role != "" && strings.EqualFold(sg.Role, ev.Role)) {
			signer = &g.Signers[i]
			break
		}
	}
	switch ev.Type {
	case "form.completed":
		if signer == nil || g.State != "sent" {
			return "ignored", g.ID, nil
		}
		applied, err := s.markDocumentSignerSigned(ctx, g, *signer, at)
		if err != nil {
			return "", "", err
		}
		if !applied {
			return "ignored", g.ID, nil
		}
		g, _, err = s.requestByID(ctx, id)
		if err != nil {
			return "", "", err
		}
		if allSigned(g) {
			sub, err := s.docuseal(st).Submission(ctx, g.submissionID)
			if err != nil {
				return "", "", err
			}
			if sub.Completed() {
				return "applied", g.ID, s.complete(ctx, st, g.ID, at)
			}
			return "applied", g.ID, nil
		}
		if err := s.sendNext(ctx, coreapi.Service, st, g); err != nil {
			s.c.Logf("lawpay-docuseal: next links for request %s: %v", g.ID, err)
		}
		return "applied", g.ID, nil
	case "form.declined":
		if signer == nil || g.State != "sent" {
			return "ignored", g.ID, nil
		}
		return "applied", g.ID, s.declineDocumentRequest(ctx, g, signer, at)
	case "submission.expired":
		sub, err := s.docuseal(st).Submission(ctx, g.submissionID)
		if err != nil {
			return "", "", err
		}
		if !strings.EqualFold(sub.Status, "expired") {
			return "ignored", g.ID, nil
		}
		applied, err := s.expireDocumentRequest(ctx, g, "", false)
		if err != nil {
			return "", "", err
		}
		if !applied {
			return "ignored", g.ID, nil
		}
		return "applied", g.ID, nil
	case "submission.completed":
		if g.State != "sent" {
			return "ignored", g.ID, nil
		}
		sub, err := s.docuseal(st).Submission(ctx, g.submissionID)
		if err != nil {
			return "", "", err
		}
		if !sub.Completed() {
			return "ignored", g.ID, nil
		}
		return "applied", g.ID, s.complete(ctx, st, g.ID, at)
	}
	return "ignored", g.ID, nil
}

func (s *Server) markDocumentSignerSigned(ctx context.Context, g Request, signer RequestSigner, at time.Time) (bool, error) {
	res, err := s.c.DB.ExecContext(ctx, `UPDATE signers SET status = 'signed', signed_at = $2
		WHERE id = $1 AND status IN ('waiting', 'sent')`, signer.ID, at)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n != oneRow {
		return false, err
	}
	s.stopReminder(ctx, signer.ID, "signed")
	s.event(ctx, coreapi.Service, "signature.signer_signed", "signature_request", g.ID, g.MatterID, signer.Role+" signed "+g.Title, false)
	s.contractEvent(ctx, g, "signature.signer_signed", signer.ID, map[string]any{"role": signer.Kind, "contact_id": nullable(signer.ContactID),
		"user_id": nullable(signer.UserID), "signed_at": at.Format(time.RFC3339Nano)})
	return true, nil
}

func (s *Server) declineDocumentRequest(ctx context.Context, g Request, signer *RequestSigner, at time.Time) error {
	tx, err := s.c.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `UPDATE document_requests SET state = 'declined', declined_at = $2, last_action_by = 'webhook', updated_at = $3
		WHERE id = $1 AND state = 'sent'`, g.ID, at, s.now())
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != oneRow {
		return err
	}
	who := "A signer"
	if signer != nil {
		if _, err := tx.ExecContext(ctx, `UPDATE signers SET status = 'declined', declined_at = $2 WHERE id = $1`, signer.ID, at); err != nil {
			return err
		}
		who = signer.Role
	}
	if _, err := tx.ExecContext(ctx, `UPDATE signers SET status = 'stopped' WHERE request_id = $1 AND status IN ('waiting', 'sent')`, g.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE reminder_schedule SET stopped_at = $2, stop_reason = 'declined' WHERE request_id = $1 AND stopped_at IS NULL`,
		g.ID, s.now()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM signer_invitations WHERE request_id = $1`, g.ID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.ended(ctx, g, "signature.declined", who+" declined to sign "+g.Title, who+" declined to sign.")
	return nil
}

func submissionDeclined(sub adapters.Submission) bool {
	if strings.EqualFold(sub.Status, "declined") {
		return true
	}
	for _, submitter := range sub.Submitters {
		if strings.EqualFold(submitter.Status, "declined") {
			return true
		}
	}
	return false
}

func (s *Server) reconcileDispatchSigners(ctx context.Context, st Settings, g Request, sub adapters.Submission) (bool, error) {
	if strings.EqualFold(sub.Status, "expired") {
		_, err := s.expireDocumentRequest(ctx, g, sub.ID, false)
		return true, err
	}
	now := s.now()
	var declined *RequestSigner
	for i, signer := range g.Signers {
		submitter, _ := sub.Submitter(signer.Role)
		switch strings.ToLower(submitter.Status) {
		case "completed":
			at := submitter.CompletedAt
			if at.IsZero() {
				at = now
			}
			if _, err := s.markDocumentSignerSigned(ctx, g, signer, at); err != nil {
				return false, err
			}
		case "declined":
			declined = &g.Signers[i]
		}
	}
	if sub.Completed() {
		return true, s.complete(ctx, st, g.ID, now)
	}
	if submissionDeclined(sub) {
		return true, s.declineDocumentRequest(ctx, g, declined, now)
	}
	return false, nil
}

func (s *Server) expireDocumentRequest(ctx context.Context, g Request, submission string, dispatching bool) (bool, error) {
	tx, err := s.c.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	now := s.now()
	res, err := tx.ExecContext(ctx, `UPDATE document_requests SET state = 'expired', expired_at = $2, last_action_by = 'webhook',
		updated_at = $2, docuseal_submission_id = COALESCE(NULLIF($3, ''), docuseal_submission_id), dispatch_unconfirmed = false, dispatch_pending = false, last_error = ''
		WHERE id = $1 AND (state = 'sent' OR ($4 AND `+dispatchCanSettle+`))`, g.ID, now, submission, dispatching)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n != oneRow {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE signers SET status = 'stopped' WHERE request_id = $1 AND status IN ('waiting', 'sent')`, g.ID); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE reminder_schedule SET stopped_at = $2, stop_reason = 'expired'
		WHERE request_id = $1 AND stopped_at IS NULL`, g.ID, now); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM signer_invitations WHERE request_id = $1`, g.ID); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	s.ended(ctx, g, "signature.expired", g.Title+" expired before everyone signed", "expired")
	return true, nil
}

func allSigned(g Request) bool {
	for _, sg := range g.Signers {
		if sg.Status != "signed" {
			return false
		}
	}
	return len(g.Signers) > zero
}

// ended tells the sender in app and writes the timeline event of a declined or expired
// request. Nothing is filed. The consumer's event is signature.declined, or for an
// expiry signature.voided with the reason expired, since the contract has no expired
// event.
func (s *Server) ended(ctx context.Context, g Request, action, summary, reason string) {
	s.event(ctx, coreapi.Service, action, "signature_request", g.ID, g.MatterID, summary, false)
	if g.SentBy != "" {
		title := summary
		if len([]rune(title)) > maxSubjectRunes {
			title = string([]rune(title)[:maxSubjectRunes])
		}
		if err := s.core.NotifyUser(ctx, coreapi.Service, "signing", title, requestLink(g.ID), g.SentBy, g.MatterID); err != nil {
			s.c.Logf("lawpay-docuseal: notice for request %s failed: %v", g.ID, err)
		}
	}
	event := "signature.declined"
	if action == "signature.expired" {
		event = "signature.voided"
	}
	s.contractEvent(ctx, g, event, "", map[string]any{"reason": reason})
}

// requestLink is the staff page of a request: the Signature requests tab opened on it.
func requestLink(id string) string {
	return "/modules/" + ID + "/tabs/requests?" + url.Values{"request_id": {id}}.Encode()
}

func (s *Server) stopReminder(ctx context.Context, signer, reason string) {
	_, _ = s.c.DB.ExecContext(ctx, `UPDATE reminder_schedule SET stopped_at = $2, stop_reason = $3 WHERE signer_id = $1 AND stopped_at IS NULL`,
		signer, s.now(), reason)
}

// complete moves a request everyone signed to processing and files its documents.
func (s *Server) complete(ctx context.Context, st Settings, id string, at time.Time) error {
	return s.completeRequestFromState(ctx, st, id, at, "sent", "")
}

func (s *Server) completeRequestFromState(ctx context.Context, st Settings, id string, at time.Time, state, submission string) error {
	res, err := s.c.DB.ExecContext(ctx, `UPDATE document_requests SET state = 'processing_post_execution', executed_at = $2, last_action_by = 'webhook',
		updated_at = $3, prior_state = NULL, voided_at = NULL, void_reason = '', void_submission_id = NULL,
		docuseal_submission_id = COALESCE(NULLIF($5, ''), docuseal_submission_id)
		WHERE id = $1 AND state = $4`, id, at, s.now(), state, submission)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != oneRow {
		return nil
	}
	if err := s.reconcileSigners(ctx, id, at); err != nil {
		s.c.Logf("lawpay-docuseal: signers of request %s not reconciled: %v", id, err)
	}
	_, _ = s.c.DB.ExecContext(ctx, `UPDATE reminder_schedule SET stopped_at = $2, stop_reason = 'signed' WHERE request_id = $1 AND stopped_at IS NULL`,
		id, s.now())
	if err := s.fileDocument(ctx, st, id); err != nil {
		s.c.Logf("lawpay-docuseal: executed request %s filing deferred: %v", id, err)
	}
	return nil
}

// reconcileSigners marks signed every signer DocuSeal's completion covers whose own
// form.completed hasn't arrived, and writes each one's signature.signer_signed event, as
// that webhook would have. A form.completed arriving later is ignored, since the request
// has left sent; the outbox key (request, event, signer) keeps a consumer from getting
// the same signer's event twice.
func (s *Server) reconcileSigners(ctx context.Context, id string, at time.Time) error {
	rows, err := s.c.DB.QueryContext(ctx, `UPDATE signers SET status = 'signed', signed_at = COALESCE(signed_at, $2)
		WHERE request_id = $1 AND status IN ('waiting', 'sent', 'stopped') RETURNING id`, id, at)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var sid string
		if err := rows.Scan(&sid); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, sid)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(ids) == zero {
		return err
	}
	g, found, err := s.requestByID(ctx, id)
	if err != nil || !found {
		return err
	}
	for _, sg := range g.Signers {
		if !has(ids, sg.ID) {
			continue
		}
		signed := at
		if sg.SignedAt != nil {
			signed = *sg.SignedAt
		}
		s.event(ctx, coreapi.Service, "signature.signer_signed", "signature_request", g.ID, g.MatterID, sg.Role+" signed "+g.Title, false)
		s.contractEvent(ctx, g, "signature.signer_signed", sg.ID, map[string]any{"role": sg.Kind, "contact_id": nullable(sg.ContactID),
			"user_id": nullable(sg.UserID), "signed_at": signed.Format(time.RFC3339Nano)})
	}
	return nil
}

var docLocks sync.Map

// fileDocument files the executed PDF (marked executed, linked to the original file) and
// the audit trail (linked to the executed PDF) on the matter, then marks the request
// executed and writes signature.completed once. A failure leaves the request processing
// and the sweep tries again; the idempotency keys keep the core from filing a second copy.
func (s *Server) fileDocument(ctx context.Context, st Settings, id string) error {
	lock, _ := docLocks.LoadOrStore(id, &sync.Mutex{})
	mu := lock.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	g, found, err := s.requestByID(ctx, id)
	if err != nil || !found || g.State != "processing_post_execution" {
		return err
	}
	ferr := s.fileExecuted(ctx, st, &g)
	if ferr != nil {
		bg := context.WithoutCancel(ctx)
		var attempts int
		_ = s.c.DB.QueryRowContext(bg, `UPDATE document_requests SET pdf_attempts = pdf_attempts + 1, last_error = $2 WHERE id = $1 RETURNING pdf_attempts`,
			id, "The executed PDF wasn't filed: "+ferr.Error()).Scan(&attempts)
		if st.RetryLimit > zero && attempts >= st.RetryLimit {
			s.openException(bg, exception{Kind: "signed_pdf_failed", MatterID: g.MatterID, SigningID: g.ID, TransactionID: g.submissionID,
				Detail: "The executed copy of " + g.Title + " couldn't be downloaded from DocuSeal and filed on the matter."})
		}
		return ferr
	}
	res, err := s.c.DB.ExecContext(ctx, `UPDATE document_requests SET state = 'executed', last_error = '', updated_at = $2
		WHERE id = $1 AND state = 'processing_post_execution'`, id, s.now())
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == oneRow {
		s.event(ctx, coreapi.Service, "signature.completed", "signature_request", g.ID, g.MatterID, g.Title+" signed by everyone and filed", false)
		done := s.now()
		if g.CompletedAt != nil {
			done = *g.CompletedAt
		}
		s.contractEvent(ctx, g, "signature.completed", "", map[string]any{"signed_file_id": g.ExecutedFileID,
			"completed_at": done.Format(time.RFC3339Nano)})
	}
	return nil
}

func (s *Server) fileExecuted(ctx context.Context, st Settings, g *Request) error {
	ds := s.docuseal(st)
	var shared bool
	if err := s.c.DB.QueryRowContext(ctx, `SELECT share_executed_with_client FROM document_requests WHERE id = $1`, g.ID).Scan(&shared); err != nil {
		return err
	}
	for _, sg := range g.Signers {
		if portalSigner(*g, sg) {
			shared = true
		}
	}
	if g.ExecutedFileID == "" || g.AuditFileID == "" {
		if err := s.fileGrant(ctx, g.MatterID); err != nil {
			return err
		}
	}
	if g.ExecutedFileID == "" {
		f, err := s.publishExecutionFile(ctx, g, "executed", "executed", shared, func() ([]byte, error) {
			return ds.CompletedPDF(ctx, g.submissionID)
		})
		if err != nil {
			return err
		}
		if err := s.setRequest(ctx, g.ID, `executed_file_id = $3`, f.ID); err != nil {
			return err
		}
		g.ExecutedFileID = f.ID
		if _, err := s.core.FileStatus(ctx, coreapi.Service, f.ID, "executed"); err != nil {
			s.c.Logf("lawpay-docuseal: file %s not marked executed: %v", f.ID, err)
		}
		if g.FileID != "" {
			s.link(ctx, g.ID, f.ID, g.FileID)
		}
	}
	if g.AuditFileID == "" {
		f, err := s.publishExecutionFile(ctx, g, "audit", "audit trail", false, func() ([]byte, error) {
			return ds.AuditPDF(ctx, g.submissionID)
		})
		if err != nil {
			return err
		}
		if err := s.setRequest(ctx, g.ID, `audit_file_id = $3`, f.ID); err != nil {
			return err
		}
		g.AuditFileID = f.ID
		s.link(ctx, g.ID, f.ID, g.ExecutedFileID)
	}
	return nil
}

func (s *Server) publishExecutionFile(ctx context.Context, g *Request, kind, label string, shared bool,
	download func() ([]byte, error)) (coreapi.File, error) {
	column := kind + "_upload_id"
	name := g.Title + " (" + label + ").pdf"
	var upload string
	if err := s.c.DB.QueryRowContext(ctx, `SELECT COALESCE(`+column+`, '') FROM document_requests WHERE id = $1`,
		g.ID).Scan(&upload); err != nil {
		return coreapi.File{}, err
	}
	if upload == "" {
		pdf, err := download()
		if err != nil {
			return coreapi.File{}, errors.New("DocuSeal " + label + " download: " + docusealMessage(err))
		}
		staged, err := s.core.StageFile(ctx, coreapi.Service, g.MatterID, name, "application/pdf", pdf)
		if err != nil {
			return coreapi.File{}, err
		}
		// Another process may have staged a copy. Every publisher uses the
		// first upload ID committed for this request and document.
		if err := s.c.DB.QueryRowContext(ctx, `UPDATE document_requests SET `+column+` = COALESCE(`+column+`, $2)
			WHERE id = $1 RETURNING `+column, g.ID, staged).Scan(&upload); err != nil {
			return coreapi.File{}, err
		}
	}
	auth := coreapi.Auth{Idempotency: "lpds-" + kind + "-" + g.ID}
	file, err := s.core.PublishFile(ctx, auth, upload, g.MatterID, name, shared)
	if err == nil && file.ID == "" {
		err = errors.New("Core returned no published file ID")
	}
	return file, err
}

// link links a filed copy to the file it belongs to. A refusal is kept on the request
// (link_error) and does not stop the filing.
func (s *Server) link(ctx context.Context, id, from, to string) {
	err := s.core.LinkFiles(ctx, coreapi.Service, from, to)
	if err == nil || coreapi.Is(err, http.StatusConflict) {
		return
	}
	s.c.Logf("lawpay-docuseal: file link %s to %s for request %s failed: %v", from, to, id, err)
	_ = s.setRequest(context.WithoutCancel(ctx), id, `link_error = $3`, "The filed copy couldn't be linked: "+asAppError(err).Message)
}

// sweepDocuments files executed requests that are still waiting to be filed.
func (s *Server) sweepDocuments(ctx context.Context, st Settings) error {
	rows, err := s.c.DB.QueryContext(ctx, `SELECT id FROM document_requests WHERE state = 'processing_post_execution'`)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		_ = s.fileDocument(ctx, st, id)
	}
	return nil
}

// sweepReminders sends each reminder that is due by the ways the link went, every
// every_days, at most max_count, and stops a signer's reminders once the request ends or
// its DocuSeal expiry has passed (MOD-SIG-06).
func (s *Server) sweepReminders(ctx context.Context, st Settings) error {
	now := s.now()
	rows, err := s.c.DB.QueryContext(ctx, `SELECT m.signer_id, m.request_id, m.next_at FROM reminder_schedule m
		WHERE m.stopped_at IS NULL AND m.next_at <= $1
		AND NOT EXISTS (SELECT 1 FROM signer_invitations WHERE signer_id = m.signer_id)
		ORDER BY m.next_at`, now)
	if err != nil {
		return err
	}
	type due struct {
		signer, signing string
		at              time.Time
	}
	var all []due
	for rows.Next() {
		var d due
		if err := rows.Scan(&d.signer, &d.signing, &d.at); err != nil {
			rows.Close()
			return err
		}
		all = append(all, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, d := range all {
		if err := s.sendDueReminder(ctx, st, d.signer, d.signing, d.at, now); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) sendDueReminder(ctx context.Context, st Settings, signer, request string, at, now time.Time) error {
	lock, err := s.tryRequestLock(ctx, invitationLock, request)
	if err != nil || lock == nil {
		return err
	}
	defer discardRequestConnection(lock)
	g, found, err := s.requestByID(ctx, request)
	if err != nil || !found || g.State == "voiding" {
		return err
	}
	for _, sg := range g.Signers {
		if sg.ID != signer || sg.invitationPending {
			continue
		}
		switch {
		case g.State != "sent":
			s.stopReminder(ctx, signer, g.State)
		case sg.Status != "sent":
			s.stopReminder(ctx, signer, sg.Status)
		case g.ExpiresAt != nil && !now.Before(*g.ExpiresAt):
			s.stopReminder(ctx, signer, "expired")
		default:
			res, err := s.c.DB.ExecContext(ctx, `UPDATE reminder_schedule SET sent_count = sent_count + 1,
				next_at = next_at + every_days * interval '1 day',
				stopped_at = CASE WHEN sent_count + 1 >= max_count THEN $3::timestamptz END,
				stop_reason = CASE WHEN sent_count + 1 >= max_count THEN 'max' ELSE '' END
				WHERE signer_id = $1 AND next_at = $2 AND stopped_at IS NULL`, signer, at, now)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == oneRow {
				s.deliver(ctx, coreapi.Service, st, g, sg, "reminder")
			}
		}
		break
	}
	return nil
}

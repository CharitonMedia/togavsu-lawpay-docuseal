package lawpaydocuseal

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/CharitonMedia/togavsu-lawpay-docuseal/adapters"
	"github.com/CharitonMedia/togavsu-lawpay-docuseal/internal/coreapi"
)

const dispatchLock = "lawpay-docuseal request dispatch"

type requestDispatch struct {
	id, base, lookupReason, archiveReason string
	sentAt                                time.Time
	expires                               sql.NullTime
	every, most                           int
	started, missing                      bool
	lock                                  *sql.Conn
}

type sentRequestOutcome struct {
	SubmissionID, AuditURL, SentFileID string
	Signers                            []sentRequestSigner
}

type sentRequestSigner struct {
	ID, SubmitterID, SealedLink string
}

func (d *requestDispatch) externalID() string { return ID + ":" + d.id }

func (d *requestDispatch) insert(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO document_request_dispatches
		(request_id, docuseal_base_url, sent_at, expires_at, reminder_every, reminder_max)
		VALUES ($1, $2, $3, $4, $5, $6)`, d.id, d.base, d.sentAt, d.expires, d.every, d.most)
	return err
}

func (d *requestDispatch) start(ctx context.Context, db *sql.DB) (bool, error) {
	if err := d.lock.PingContext(ctx); err != nil {
		return false, err
	}
	res, err := db.ExecContext(ctx, `UPDATE document_request_dispatches SET started = true
		WHERE request_id = $1 AND NOT started AND EXISTS (
			SELECT 1 FROM document_requests WHERE id = $1 AND state = 'sending')`, d.id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == oneRow, err
}

func (s *Server) tryLockDispatch(ctx context.Context, id string) (*sql.Conn, error) {
	conn, err := s.requestLockConnection(ctx)
	if err != nil {
		return nil, err
	}
	var locked bool
	err = conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1)`, requestLockID(dispatchLock, id)).Scan(&locked)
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
		s.archiveDispatch(ctx, st, d, g, sub, reason, keepArchived)
		return Request{}, fail(http.StatusBadGateway, "send_failed", "The document wasn't sent. "+reason)
	}
	out := sentRequestOutcome{SubmissionID: sub.ID, AuditURL: sub.AuditURL, SentFileID: g.SentFileID}
	portal := false
	for _, signer := range g.Signers {
		submitter, ok := sub.Submitter(signer.Role)
		if !ok || submitter.ID == "" {
			return undo("DocuSeal didn't return the " + signer.Role + " signer.")
		}
		if submitter.SigningURL == "" {
			return undo("DocuSeal didn't return a signing link for the " + signer.Role + " signer.")
		}
		sealed, err := s.sealLink(signer.ID, submitter.SigningURL)
		if err != nil {
			return undo("The signing link couldn't be stored safely.")
		}
		out.Signers = append(out.Signers, sentRequestSigner{signer.ID, submitter.ID, sealed})
		portal = portal || (signer.ContactID != "" && signer.Kind == kindClient && signsInPortal(signer.DeliverBy))
	}
	if portal && out.SentFileID == "" {
		pdf, err := s.docuseal(st).CurrentPDF(ctx, sub.ID)
		if err != nil {
			return undo("The copy for the client portal couldn't be filed on the matter.")
		}
		auth.Idempotency = "lpds-sent-" + g.ID
		file, err := s.core.StoreFile(ctx, auth, g.MatterID, g.Title+" (sent for signature).pdf", "application/pdf", pdf, true)
		auth.Idempotency = ""
		if err != nil {
			return undo("The copy for the client portal couldn't be filed on the matter.")
		}
		out.SentFileID = file.ID
	}

	id := d.id
	save := func(ctx context.Context) error {
		raw, err := json.Marshal(out)
		if err != nil {
			return err
		}
		_, err = s.c.DB.ExecContext(ctx, `UPDATE document_request_dispatches SET sent_outcome = $2 WHERE request_id = $1`, id, raw)
		return err
	}
	if err := s.retryRequestWrite(ctx, "saving DocuSeal send outcome", id, save); err != nil {
		s.keepDispatchWrite(d, save)
		return Request{}, errRequestClaimUncertain
	}
	if err := s.applySentOutcome(ctx, auth, st, d, out); err != nil {
		return Request{}, errRequestClaimUncertain
	}
	return s.requestView(ctx, id)
}

func (s *Server) archiveDispatch(ctx context.Context, st Settings, d *requestDispatch, g Request, sub adapters.Submission,
	reason string, keepArchived bool) {
	// Save the reason before asking DocuSeal to archive. If its answer is lost,
	// a follower can recognize the archived submission and use the same reason.
	_, err := s.c.DB.ExecContext(ctx, `UPDATE document_request_dispatches SET archive_reason = $2 WHERE request_id = $1`, d.id, reason)
	if err != nil {
		s.c.Logf("lawpay-docuseal: saving archive reason for request %s: %v", d.id, err)
	}
	if err := s.docuseal(st).Archive(ctx, sub.ID); err != nil && !adapters.DocuSealNotFound(err) {
		s.finishDispatchFailure(ctx, d, "Orphan DocuSeal submission "+sub.ID+" could not be archived after: "+reason, true)
		s.openException(ctx, exception{Kind: "docuseal_orphan", MatterID: g.MatterID, SigningID: g.ID, TransactionID: sub.ID,
			Detail: "A DocuSeal submission was left behind after a failed send. Archive it in DocuSeal."})
		return
	}
	if !keepArchived {
		if err := s.deleteArchivedRequest(ctx, g.ID); err == nil {
			return
		}
	}
	s.finishDispatchFailure(ctx, d, reason, false)
}

func (s *Server) finishDispatchFailure(ctx context.Context, d *requestDispatch, reason string, clearSubmission bool) {
	if err := s.retryRequestWrite(ctx, "recording failed request", d.id, func(ctx context.Context) error {
		return s.applyDispatchFailure(ctx, d.id, reason, clearSubmission)
	}); err == nil {
		s.deleteDispatch(ctx, d.id)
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
		docuseal_submission_id = CASE WHEN $4 THEN NULL ELSE docuseal_submission_id END, updated_at = $2, dispatch_unconfirmed = false
		WHERE id = $1 AND `+dispatchCanSettle, id, s.now(), reason, clearSubmission)
	return err
}

// A session can disappear while the original process still holds a DocuSeal
// answer in memory. Only an error based on a missing submission can be revised
// by a later answer. Staff actions and confirmed failures stay terminal.
const dispatchWasMissing = `state = 'error' AND dispatch_unconfirmed`

const dispatchCanSettle = `(state = 'sending' OR (` + dispatchWasMissing + `))`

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
	if _, err := tx.ExecContext(ctx, `UPDATE document_requests SET state = 'error', last_error = $2, updated_at = $3, dispatch_unconfirmed = true
		WHERE id = $1 AND `+dispatchCanSettle+` AND (state = 'sending' OR last_error <> $2)
		AND NOT EXISTS (SELECT 1 FROM document_request_failures WHERE request_id = $1)`, d.id, reason, s.now()); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Server) applySentOutcome(ctx context.Context, auth coreapi.Auth, st Settings, d *requestDispatch, out sentRequestOutcome) error {
	if err := s.storeDispatchLinks(ctx, d.id, out); err != nil {
		return err
	}
	state, err := s.markRequestSent(ctx, d.id, d.sentAt, d.expires, d.every, d.most)
	if err != nil {
		return err
	}
	if state == "sent" {
		g, found, err := s.requestByID(ctx, d.id)
		if err != nil {
			return err
		}
		if found && g.State == "sent" {
			if !st.DocumentsReady() {
				st, err = s.settings(ctx)
				if err != nil {
					return err
				}
			}
			s.event(ctx, auth, "signature.sent", "signature_request", g.ID, g.MatterID, g.Title+" sent for signature", false)
			if err := s.sendNext(ctx, auth, st, g); err != nil {
				return err
			}
		}
	}
	s.deleteDispatch(ctx, d.id)
	return nil
}

func (s *Server) markRequestSent(ctx context.Context, id string, sentAt time.Time, expiresAt sql.NullTime, every, most int) (string, error) {
	state := "sending"
	readState := func(ctx context.Context) error {
		state = ""
		var current string
		if err := s.c.DB.QueryRowContext(ctx, `SELECT CASE WHEN `+dispatchWasMissing+`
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
		res, err := s.c.DB.ExecContext(ctx, `UPDATE document_requests SET state = 'sent', sent_at = $3, expires_at = $4,
			reminder_every = $5, reminder_max = $6, updated_at = $2, last_error = '', dispatch_unconfirmed = false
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
	res, err := tx.ExecContext(ctx, `UPDATE document_requests SET docuseal_submission_id = $2, audit_url = $3, sent_file_id = NULLIF($4, '')
		WHERE id = $1 AND `+dispatchCanSettle, id, out.SubmissionID, out.AuditURL, out.SentFileID)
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

func (s *Server) deleteDispatch(ctx context.Context, id string) {
	if _, err := s.c.DB.ExecContext(ctx, `DELETE FROM document_request_dispatches WHERE request_id = $1`, id); err != nil {
		s.c.Logf("lawpay-docuseal: clearing dispatch for %s: %v", id, err)
	}
}

func (s *Server) reconcileRequestDispatch(ctx context.Context, id string, recheckMissing bool) error {
	d := requestDispatch{id: id}
	// Legacy requests and failed requests whose dispatch is finished need no lock.
	var exists bool
	if err := s.c.DB.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM document_request_dispatches WHERE request_id = $1)`, id).Scan(&exists); err != nil || !exists {
		return err
	}
	lock, err := s.tryLockDispatch(ctx, id)
	if err != nil || lock == nil {
		return err
	}
	d.lock = lock
	defer d.close()

	var state, failure string
	var clearSubmission bool
	var raw []byte
	err = s.c.DB.QueryRowContext(ctx, `SELECT d.started, d.docuseal_base_url, d.sent_at, d.expires_at,
		d.reminder_every, d.reminder_max, d.lookup_reason, d.archive_reason, r.dispatch_unconfirmed, d.sent_outcome, r.state,
		COALESCE(f.reason, ''), COALESCE(f.clear_submission, false)
		FROM document_request_dispatches d JOIN document_requests r ON r.id = d.request_id
		LEFT JOIN document_request_failures f ON f.request_id = d.request_id WHERE d.request_id = $1`, id).
		Scan(&d.started, &d.base, &d.sentAt, &d.expires, &d.every, &d.most, &d.lookupReason, &d.archiveReason, &d.missing,
			&raw, &state, &failure, &clearSubmission)
	if errors.Is(err, errNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	switch {
	case state != "sending" && state != "sent" && !(state == "error" && d.missing):
		s.deleteDispatch(ctx, id)
		return nil
	case failure != "":
		if err := s.applyDispatchFailure(ctx, id, failure, clearSubmission); err != nil {
			return err
		}
		s.deleteDispatch(ctx, id)
		return nil
	case !d.started:
		s.finishDispatchFailure(ctx, &d, "The request stopped before it could be sent.", false)
		return nil
	case d.missing && len(raw) == zero && !recheckMissing:
		return nil
	}

	if len(raw) > zero {
		var out sentRequestOutcome
		if err := json.Unmarshal(raw, &out); err != nil {
			return err
		}
		return s.applySentOutcome(ctx, coreapi.Service, Settings{}, &d, out)
	}
	st, err := s.settings(ctx)
	if err != nil {
		return err
	}
	if st.DocuSealKey == "" || d.base != strings.TrimRight(st.DocuSealBase, "/") {
		return errors.New("DocuSeal settings for this request are unavailable")
	}
	sub, err := s.docuseal(st).FindSubmission(ctx, d.externalID())
	if err != nil {
		return err
	}
	ctx = context.WithoutCancel(ctx)
	if sub.ID == "" {
		reason := firstNonEmpty(d.archiveReason, d.lookupReason, "DocuSeal did not find a submission for this request.")
		return s.reportMissingSubmission(ctx, d, reason)
	}
	if sub.Archived {
		s.finishDispatchFailure(ctx, &d, firstNonEmpty(d.archiveReason, "The DocuSeal submission was archived before the send finished."), false)
		return nil
	}

	g, found, err := s.requestByID(ctx, id)
	if err != nil || !found {
		return err
	}
	if d.archiveReason != "" {
		s.archiveDispatch(ctx, st, &d, g, sub, d.archiveReason, true)
		return nil
	}
	_, err = s.finishDispatch(ctx, coreapi.Service, st, &d, g, sub, true)
	return err
}

func (s *Server) runRequestRecovery(ctx context.Context) {
	for delay := requestWriteBackoff; ctx.Err() == nil; delay = min(delay*two, requestReleaseMaxBackoff) {
		s.recoverRequestDispatches(ctx)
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
	rows, err := s.c.DB.QueryContext(ctx, `SELECT request_id FROM document_request_dispatches d
		WHERE sent_outcome IS NOT NULL
		OR EXISTS (SELECT 1 FROM document_request_failures WHERE request_id = d.request_id)
		OR NOT EXISTS (SELECT 1 FROM document_requests WHERE id = d.request_id AND dispatch_unconfirmed)
		ORDER BY request_id`)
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
		if err := s.reconcileRequestDispatch(ctx, id, false); err != nil && ctx.Err() == nil {
			s.c.Logf("lawpay-docuseal: recovering request %s: %v", id, err)
		}
	}
}

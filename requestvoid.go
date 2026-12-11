package lawpaydocuseal

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/CharitonMedia/togavsu-lawpay-docuseal/adapters"
	"github.com/CharitonMedia/togavsu-lawpay-docuseal/internal/coreapi"
)

var (
	errVoidBusy      = fail(http.StatusConflict, "not_voidable", "The request is being updated. Try voiding it again.")
	errVoidCompleted = fail(http.StatusConflict, "already_completed", "Everyone has signed, so it can't be voided.")
	errNotVoidable   = fail(http.StatusConflict, "not_voidable", "Only an open request or a pending send can be voided.")
)

// VoidRequest holds the dispatch lock when a send can still create a submission.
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
	lock, err := s.tryLockDispatch(ctx, id)
	if err != nil {
		return Request{}, err
	}
	if lock == nil && (g.State != "sent" || g.submissionID == "") {
		return Request{}, errVoidBusy
	}
	d := requestDispatch{id: id, lock: lock}
	if lock != nil {
		defer d.close()
	}
	invitations, err := s.tryRequestLock(ctx, invitationLock, id)
	if err != nil {
		return Request{}, err
	}
	if invitations == nil {
		return Request{}, errVoidBusy
	}
	defer discardRequestConnection(invitations)
	g, err = s.requestView(ctx, id)
	if err != nil {
		return Request{}, err
	}
	if g.Status == "completed" {
		return Request{}, errVoidCompleted
	}
	if g.State != "sent" && g.State != "sending" && g.State != "pending" && g.State != "voiding" {
		return Request{}, errNotVoidable
	}
	if lock == nil {
		// The sent update can commit while its worker still holds the
		// dispatch lock. The saved submission and invitation lock let
		// the void proceed while that worker is finishing the send.
		if g.State != "sent" || g.submissionID == "" {
			return Request{}, errVoidBusy
		}
		d.lock = invitations
	}

	bg := context.WithoutCancel(ctx)
	if g.State == "voiding" {
		if err := s.resumeRequestVoid(bg, a.auth, &d, g); err != nil {
			return Request{}, err
		}
		return s.requestView(bg, id)
	}

	var dispatchID, dispatchBase string
	var attempted bool
	err = d.lock.QueryRowContext(ctx, `SELECT COALESCE(d.submission_id, ''), COALESCE(NULLIF(r.docuseal_base_url, ''), d.docuseal_base_url, ''),
		COALESCE(d.create_attempted, d.started, false)
		FROM document_requests r LEFT JOIN document_request_dispatches d ON d.request_id = r.id
		WHERE r.id = $1`, id).Scan(&dispatchID, &dispatchBase, &attempted)
	if err != nil {
		return Request{}, err
	}
	base := strings.TrimRight(st.DocuSealBase, "/")
	submission := firstNonEmpty(g.submissionID, dispatchID)
	if (attempted || submission != "") && dispatchBase != "" && dispatchBase != base {
		return Request{}, errNoDocuSeal
	}
	ds := s.docuseal(st)
	var sub adapters.Submission
	if submission == "" && attempted {
		sub, err = ds.FindSubmission(ctx, d.externalID())
		submission = sub.ID
	} else {
		sub, err = readVoidSubmission(ctx, ds, submission)
	}
	if err != nil {
		return Request{}, err
	}
	if sub.Completed() {
		return Request{}, s.completeBeforeVoid(bg, a.auth, st, &d, g, sub)
	}
	res, err := d.lock.ExecContext(bg, `UPDATE document_requests SET state = 'voiding', prior_state = state, void_reason = $2,
		last_action_by = $3, updated_at = $4, void_submission_id = $5, docuseal_base_url = COALESCE(NULLIF(docuseal_base_url, ''), $6)
		WHERE id = $1 AND (state = 'sent' OR `+dispatchCanSettle+`)
		AND NOT EXISTS (SELECT 1 FROM document_request_failures WHERE request_id = $1)`,
		id, reason, a.userID, s.now(), submission, base)
	if err != nil {
		// A committed intent will be picked up by recovery if the write reply was lost.
		return Request{}, err
	}
	if n, err := res.RowsAffected(); err != nil || n != oneRow {
		return Request{}, errNotVoidable
	}
	g.VoidReason = reason
	if err := s.finishRequestVoid(bg, a.auth, ds, &d, g, sub, submission); err != nil {
		return Request{}, err
	}
	return s.requestView(bg, id)
}

func readVoidSubmission(ctx context.Context, ds adapters.DocuSeal, id string) (adapters.Submission, error) {
	if id == "" {
		return adapters.Submission{}, nil
	}
	sub, err := ds.Submission(ctx, id)
	if adapters.DocuSealNotFound(err) {
		return adapters.Submission{ID: id, Archived: true}, nil
	}
	if err == nil && sub.ID != id {
		return adapters.Submission{}, errors.New("DocuSeal returned a different submission")
	}
	return sub, err
}

func (s *Server) recoverRequestVoid(ctx context.Context, d *requestDispatch, g Request) error {
	invitations, err := s.tryRequestLock(ctx, invitationLock, g.ID)
	if err != nil || invitations == nil {
		return err
	}
	defer discardRequestConnection(invitations)
	err = s.resumeRequestVoid(ctx, coreapi.Service, d, g)
	if errors.Is(err, errVoidCompleted) {
		return nil
	}
	return err
}

func (s *Server) resumeRequestVoid(ctx context.Context, auth coreapi.Auth, d *requestDispatch, g Request) error {
	var id, base, priorState string
	if err := d.lock.QueryRowContext(ctx, `SELECT COALESCE(void_submission_id, ''), COALESCE(docuseal_base_url, ''), prior_state
		FROM document_requests WHERE id = $1 AND state = 'voiding'`, g.ID).Scan(&id, &base, &priorState); err != nil {
		return err
	}
	// Earlier voids saved their target on the request itself.
	if base == "" {
		id = g.submissionID
	}
	if id == "" {
		return s.finishRequestVoid(ctx, auth, nil, d, g, adapters.Submission{}, "")
	}
	st, err := s.settings(ctx)
	if err != nil {
		return err
	}
	if !st.DocumentsReady() || (base != "" && base != strings.TrimRight(st.DocuSealBase, "/")) {
		return errNoDocuSeal
	}
	ds := s.docuseal(st)
	sub, err := readVoidSubmission(ctx, ds, id)
	if err != nil {
		return err
	}
	if sub.Completed() {
		if priorState == "sent" {
			if err := s.completeRequestFromState(ctx, st, g.ID, s.now(), "voiding", sub.ID); err != nil {
				return err
			}
			return errVoidCompleted
		}
		if err := s.restoreRequestBeforeVoid(ctx, d, ""); err != nil {
			return err
		}
		g, err = s.requestView(ctx, g.ID)
		if err != nil {
			return err
		}
		return s.completeBeforeVoid(ctx, auth, st, d, g, sub)
	}
	return s.finishRequestVoid(ctx, auth, ds, d, g, sub, id)
}

func (s *Server) restoreRequestBeforeVoid(ctx context.Context, d *requestDispatch, lastError string) error {
	_, err := d.lock.ExecContext(ctx, `UPDATE document_requests SET state = prior_state, last_error = $2, updated_at = $3,
		prior_state = NULL, void_reason = '', void_submission_id = NULL
		WHERE id = $1 AND state = 'voiding'`, d.id, lastError, s.now())
	return err
}

func (s *Server) completeBeforeVoid(ctx context.Context, auth coreapi.Auth, st Settings, d *requestDispatch, g Request, sub adapters.Submission) error {
	if g.State == "sent" {
		if _, err := s.reconcileDispatchSigners(ctx, st, g, sub); err != nil {
			return err
		}
	} else if g.State == "pending" || g.State == "sending" {
		if err := d.lock.QueryRowContext(ctx, `SELECT sent_at, expires_at, reminder_every, reminder_max, submission_id
			FROM document_request_dispatches WHERE request_id = $1`, g.ID).Scan(&d.sentAt, &d.expires, &d.every, &d.most, &d.submissionID); err != nil {
			return err
		}
		if _, err := s.finishDispatch(ctx, auth, st, d, g, sub, true); err != nil {
			return err
		}
	}
	return errVoidCompleted
}

func (s *Server) finishRequestVoid(ctx context.Context, auth coreapi.Auth, ds adapters.DocuSeal,
	d *requestDispatch, g Request, sub adapters.Submission, id string) error {
	if err := d.lock.PingContext(ctx); err != nil {
		return err
	}
	if id != "" && !sub.Archived {
		if err := ds.Archive(ctx, id); err != nil && !adapters.DocuSealNotFound(err) {
			if definitiveDocuSealRefusal(err) {
				if err := s.restoreRequestBeforeVoid(ctx, d, "DocuSeal couldn't archive the submission: "+docusealMessage(err)); err != nil {
					return err
				}
			}
			return fail(http.StatusBadGateway, "docuseal_failed", "DocuSeal couldn't void the request. Try again.")
		}
	}
	// Finalize the request and stop deliveries in the same database write.
	_, err := d.lock.ExecContext(ctx, `WITH done AS (
		UPDATE document_requests SET state = 'voided', voided_at = $2, updated_at = $2, last_error = '',
			dispatch_pending = false, dispatch_unconfirmed = false, void_submission_id = NULL, prior_state = NULL,
			docuseal_submission_id = COALESCE(NULLIF($3, ''), docuseal_submission_id)
		WHERE id = $1 AND state = 'voiding' RETURNING id
	), stopped AS (
		UPDATE signers SET status = 'stopped' WHERE request_id IN (SELECT id FROM done) AND status IN ('waiting', 'sent')
	), reminders AS (
		UPDATE reminder_schedule SET stopped_at = $2, stop_reason = 'voided' WHERE request_id IN (SELECT id FROM done) AND stopped_at IS NULL
	), options AS (
		UPDATE document_request_dispatches SET create_options = NULL WHERE request_id IN (SELECT id FROM done)
	)
	DELETE FROM signer_invitations WHERE request_id IN (SELECT id FROM done)`, g.ID, s.now(), id)
	if err != nil {
		var state string
		if readErr := d.lock.QueryRowContext(ctx, `SELECT state FROM document_requests WHERE id = $1`, g.ID).Scan(&state); readErr != nil || state != "voided" {
			return err
		}
	}
	s.deleteDispatch(ctx, g.ID, false)
	s.event(ctx, auth, "signature.voided", "signature_request", g.ID, g.MatterID, g.Title+" voided: "+g.VoidReason, false)
	s.contractEvent(ctx, g, "signature.voided", "", map[string]any{"reason": g.VoidReason})
	return nil
}

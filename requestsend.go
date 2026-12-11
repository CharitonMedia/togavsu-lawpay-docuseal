package lawpaydocuseal

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/CharitonMedia/togavsu-lawpay-docuseal/adapters"
	"github.com/CharitonMedia/togavsu-lawpay-docuseal/internal/coreapi"
)

const unfinishedSend = "The send did not finish and may need checking in DocuSeal."

func requestSendContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), sendTimeoutLimit)
}

func (s *Server) markRequestSent(ctx context.Context, id string, sentAt, expireAt time.Time, reminders ReminderInput) (bool, error) {
	var exp any
	if !expireAt.IsZero() {
		exp = expireAt
	}
	res, err := s.c.DB.ExecContext(ctx, `UPDATE document_requests SET state = 'sent', sent_at = $2, expires_at = $3,
		reminder_every = $4, reminder_max = $5, updated_at = $6, send_lease_until = NULL,
		send_create_pending = false, send_portal_upload_id = NULL
		WHERE id = $1 AND state = 'sending' AND send_lease_until > clock_timestamp()`,
		id, sentAt, exp, reminders.EveryDays, reminders.Max, s.now())
	if err == nil {
		var n int64
		n, err = res.RowsAffected()
		if err == nil {
			return n == oneRow, nil
		}
	}

	// The connection can drop after Postgres commits. A new context can
	// check the stored send time even if the update's context expired.
	verify, cancel := context.WithTimeout(context.WithoutCancel(ctx), sendCleanupCallLimit)
	defer cancel()
	var sent bool
	readErr := s.c.DB.QueryRowContext(verify, `SELECT sent_at IS NOT NULL FROM document_requests WHERE id = $1`, id).Scan(&sent)
	if readErr != nil {
		return false, errors.Join(errSendOutcomeUnknown, err, readErr)
	}
	if sent {
		return true, nil
	}
	return false, err
}

// Legacy senders must be drained before upgrading. Their last update provides
// a grace period for rows made before send leases were recorded.
const staleSend = `state = 'sending' AND (send_lease_until <= clock_timestamp() OR
	(send_lease_until IS NULL AND updated_at <= clock_timestamp() - $1::bigint * interval '1 microsecond'))`

func (s *Server) expireRequestSend(ctx context.Context, id string) error {
	_, err := s.c.DB.ExecContext(ctx, `UPDATE document_requests SET state = 'error',
		last_error = $3, send_cleanup_pending = true, updated_at = $4 WHERE id = $2 AND `+staleSend,
		legacySendGrace.Microseconds(), id, unfinishedSend, s.now())
	return err
}

var errSendOutcomeUnknown = errors.New("the send outcome could not be verified")

func unknownRequestSend(keyed bool, id string) *appError {
	message := "The send outcome is unknown. Check the original request before sending again."
	if keyed {
		message = "The send outcome is unknown. Replay the same request body and Idempotency-Key to check its status."
	}
	err := fail(http.StatusBadGateway, "send_outcome_unknown", message)
	err.Extra = map[string]any{"request_id": id}
	return err
}

// Claim the failure before reporting it or touching either external system.
// A request with a committed final update cannot be claimed.
func (s *Server) failRequestSend(ctx context.Context, auth coreapi.Auth, id, reason string, createRefused bool) (bool, error) {
	var pending bool
	err := s.c.DB.QueryRowContext(ctx, `UPDATE document_requests SET state = 'error',
		last_error = CASE WHEN state = 'sending' THEN $2 ELSE last_error END,
		updated_at = $3,
		send_create_pending = send_create_pending AND NOT $4,
		send_docuseal_key_sealed = CASE WHEN $4 THEN NULL ELSE send_docuseal_key_sealed END,
		send_cleanup_pending = send_cleanup_pending OR (send_create_pending AND NOT $4) OR send_portal_upload_id IS NOT NULL
		WHERE id = $1 AND state IN ('sending', 'error') AND sent_at IS NULL
		RETURNING send_cleanup_pending`, id, reason, s.now(), createRefused).Scan(&pending)
	if err != nil {
		return false, err
	}
	if pending {
		if err := s.cleanupRequestSend(ctx, auth, id); err != nil {
			return true, err
		}
	}
	return true, nil
}

type failedSend struct {
	matter, title, file, upload, submission, base, sealed                 string
	createPending, archiveStarted, leaseExpired, keyed, mayHavePortalCopy bool
}

func (s *Server) cleanupRequestSend(ctx context.Context, auth coreapi.Auth, id string) error {
	var f failedSend
	err := s.c.DB.QueryRowContext(ctx, `SELECT matter_id, title, COALESCE(sent_file_id, ''),
		COALESCE(send_portal_upload_id, ''), COALESCE(send_archive_id, docuseal_submission_id, ''),
		COALESCE(send_docuseal_base, ''), COALESCE(send_docuseal_key_sealed, ''), send_create_pending,
		send_archive_id IS NOT NULL, send_lease_until IS NULL OR send_lease_until <= clock_timestamp(),
		EXISTS (SELECT 1 FROM api_request_keys WHERE request_id = $1),
		EXISTS (SELECT 1 FROM signers WHERE request_id = $1 AND contact_id IS NOT NULL
			AND deliver_by && ARRAY['portal', 'text']::text[])
		FROM document_requests WHERE id = $1 AND state = 'error' AND send_cleanup_pending`, id).
		Scan(&f.matter, &f.title, &f.file, &f.upload, &f.submission, &f.base, &f.sealed,
			&f.createPending, &f.archiveStarted, &f.leaseExpired, &f.keyed, &f.mayHavePortalCopy)
	if errors.Is(err, errNoRows) {
		return nil
	}
	if err != nil {
		return err
	}

	portalErr := s.revokeFailedPortalCopy(ctx, auth, id, f)
	archiveErr := s.archiveFailedSubmission(ctx, id, f)
	if portalErr != nil || archiveErr != nil {
		if errors.Is(portalErr, errPortalCopyUnverified) {
			portalErr = nil
		}
		if errors.Is(archiveErr, errSubmissionUnverified) {
			archiveErr = nil
		}
		return errors.Join(portalErr, archiveErr)
	}

	if !f.keyed && (f.createPending || f.submission != "") {
		return s.deleteArchivedRequest(ctx, id)
	}
	_, err = s.c.DB.ExecContext(ctx, `UPDATE document_requests SET send_cleanup_pending = false,
		docuseal_submission_id = NULL, sent_file_id = NULL, audit_url = '', send_archive_id = NULL,
		send_docuseal_key_sealed = NULL WHERE id = $1 AND state = 'error'`, id)
	return err
}

func portalCopyName(title string) string {
	return title + " (sent for signature).pdf"
}

var errPortalCopyUnverified = errors.New("the portal copy could not be verified")

func (s *Server) revokeFailedPortalCopy(ctx context.Context, auth coreapi.Auth, id string, f failedSend) error {
	call, cancel := context.WithTimeout(ctx, sendCleanupCallLimit)
	defer cancel()
	var err error
	switch {
	case f.upload != "" && f.file == "":
		// Core consumes an upload once. If rollback publishes first, any
		// delayed shared publish replays the private file. If the sender
		// published first, this returns that same file so we can unshare it.
		auth = coreapi.Service
		var file coreapi.File
		file, err = s.core.PublishFile(call, auth, f.upload, f.matter, portalCopyName(f.title), false, false)
		if err == nil {
			f.file = file.ID
			if f.file == "" {
				err = errors.New("Core did not return the portal copy ID")
			} else {
				_, err = s.c.DB.ExecContext(call, `UPDATE document_requests SET sent_file_id = $2
					WHERE id = $1 AND state = 'error' AND send_portal_upload_id = $3`, id, f.file, f.upload)
			}
		}
	case f.file == "" && f.base == "" && f.mayHavePortalCopy:
		err = errPortalCopyUnverified
	}
	if err == nil && f.file != "" {
		if f.upload != "" {
			auth = coreapi.Service
		}
		err = s.core.UnshareFile(call, auth, f.file)
	}
	if err != nil {
		detail := "A portal copy for a failed send could not be verified. Check the matter for a shared copy of request " + id + " and remove client access."
		if f.file != "" {
			detail = "The portal copy for a failed send could not be unshared. Check file " + f.file + " on the matter and remove client access."
		}
		s.openException(ctx, exception{Kind: "portal_copy_shared", MatterID: f.matter, SigningID: id, TransactionID: f.file, Detail: detail})
		return err
	}
	if f.upload != "" {
		_, err = s.c.DB.ExecContext(ctx, `UPDATE document_requests SET send_portal_upload_id = NULL, sent_file_id = NULL
			WHERE id = $1 AND state = 'error' AND send_portal_upload_id = $2`, id, f.upload)
	}
	return err
}

func (s *Server) requestDocuSealClient(st Settings) adapters.DocuSeal {
	ds := s.docuseal(st)
	if live, ok := ds.(*adapters.DocuSealHTTP); ok {
		return live.PinAPIOrigin()
	}
	return ds
}

func (s *Server) requestDocuSeal(id, base, sealed string) (adapters.DocuSeal, error) {
	if base == "" {
		return nil, errSubmissionUnverified
	}
	key, err := s.openLink("docuseal request "+id, sealed)
	if err != nil {
		return nil, err
	}
	return s.requestDocuSealClient(Settings{DocuSealBase: base, DocuSealKey: key}), nil
}

var errSubmissionUnverified = errors.New("the DocuSeal submission could not be verified")

func (s *Server) archiveFailedSubmission(ctx context.Context, id string, f failedSend) error {
	if f.base != "" && !f.createPending {
		return nil
	}
	call, cancel := context.WithTimeout(ctx, sendCleanupCallLimit)
	defer cancel()
	ds, err := s.requestDocuSeal(id, f.base, f.sealed)
	if err == nil {
		f.submission, err = s.verifyFailedSubmission(call, ds, id, f.submission, f.archiveStarted)
		if err == nil && f.submission != "" {
			err = ds.Archive(call, f.submission)
			if adapters.DocuSealNotFound(err) {
				err = nil
			}
		}
	}
	if err != nil && (f.leaseExpired || f.submission != "" || f.base == "") {
		s.openException(ctx, exception{Kind: "docuseal_orphan", MatterID: f.matter, SigningID: id, TransactionID: f.submission,
			Detail: "Check the DocuSeal instance used for request " + id + " and archive its submission if it exists."})
	}
	if err == nil {
		_, err = s.c.DB.ExecContext(ctx, `UPDATE document_requests SET send_create_pending = false
			WHERE id = $1 AND state = 'error'`, id)
	}
	return err
}

// Save a discovered ID before archiving so the next attempt can verify it even
// if an archived submission no longer appears in the external ID search.
func (s *Server) verifyFailedSubmission(ctx context.Context, ds adapters.DocuSeal, id, known string, archiveStarted bool) (string, error) {
	if known == "" {
		found, err := ds.FindSubmission(ctx, id)
		if err != nil {
			return "", err
		}
		if found == "" {
			return "", errSubmissionUnverified
		}
		known = found
	}
	sub, err := ds.Submission(ctx, known)
	if adapters.DocuSealNotFound(err) {
		if archiveStarted {
			return "", nil
		}
		return known, errSubmissionUnverified
	}
	if err != nil {
		return known, err
	}
	if sub.ID != known || !sub.HasExternalID(id) {
		return known, errSubmissionUnverified
	}
	_, err = s.c.DB.ExecContext(ctx, `UPDATE document_requests SET send_archive_id = $2
		WHERE id = $1 AND state = 'error' AND send_cleanup_pending`, id, known)
	return known, err
}

func (s *Server) recoverRequestReplay(ctx context.Context, a actor, g Request) (Request, error) {
	if g.State != "sending" && g.State != "error" {
		return g, nil
	}
	if g.State == "sending" {
		if err := s.expireRequestSend(ctx, g.ID); err != nil {
			return Request{}, err
		}
	}
	var pending bool
	if err := s.c.DB.QueryRowContext(ctx, `SELECT send_cleanup_pending FROM document_requests WHERE id = $1`, g.ID).Scan(&pending); err != nil {
		return Request{}, err
	}
	if pending {
		cleanup, cancel := context.WithTimeout(ctx, sendCleanupLimit)
		defer cancel()
		err := s.cleanupRequestSend(cleanup, a.auth, g.ID)
		if err != nil {
			s.c.Logf("lawpay-docuseal: cleanup for request %s: %v", g.ID, err)
		}
	}
	return s.requestView(ctx, g.ID)
}

func (s *Server) sweepRequestSends(ctx context.Context) error {
	rows, err := s.c.DB.QueryContext(ctx, `SELECT id FROM document_requests WHERE
		(`+staleSend+`) OR (state = 'error' AND send_cleanup_pending)`, legacySendGrace.Microseconds())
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
	var errs []error
	for _, id := range ids {
		cleanup, cancel := context.WithTimeout(ctx, sendCleanupLimit)
		err := s.expireRequestSend(cleanup, id)
		if err == nil {
			err = s.cleanupRequestSend(cleanup, coreapi.Service, id)
		}
		cancel()
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *Server) sweepInitialDeliveries(ctx context.Context, st Settings) error {
	rows, err := s.c.DB.QueryContext(ctx, `SELECT id FROM document_requests g WHERE state = 'sent' AND EXISTS (
		SELECT 1 FROM signers sg WHERE sg.request_id = g.id AND (sg.status = 'waiting' OR (sg.status = 'sent' AND sg.initial_delivery_pending)) AND sg.sign_order = (
			SELECT min(sign_order) FROM signers WHERE request_id = g.id AND status IN ('waiting', 'sent')))`)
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
		send, cancel := context.WithTimeout(ctx, sendTimeoutLimit)
		g, err := s.requestView(send, id)
		if err == nil {
			err = s.sendNext(send, coreapi.Service, st, g)
		}
		cancel()
		if err != nil && !errors.Is(err, errNotFound) {
			s.c.Logf("lawpay-docuseal: links for request %s: %v", id, err)
		}
	}
	return nil
}

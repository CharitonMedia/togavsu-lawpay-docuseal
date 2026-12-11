package lawpaydocuseal

import (
	"context"
	"errors"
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
		reminder_every = $4, reminder_max = $5, updated_at = $6, send_lease_until = NULL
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
	if readErr == nil && sent {
		return true, nil
	}
	return false, errors.Join(err, readErr)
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

// Claim cleanup in the database before touching either external system. A send
// with a committed final update cannot be claimed, even if its response was lost.
func (s *Server) failRequestSend(ctx context.Context, auth coreapi.Auth, ds adapters.DocuSeal, id, reason, submission string, cleanup, shareUncertain bool) {
	_, err := s.c.DB.ExecContext(ctx, `UPDATE document_requests SET state = 'error',
		last_error = CASE WHEN state = 'sending' THEN $2 ELSE last_error END, updated_at = $3,
		send_cleanup_pending = send_cleanup_pending OR $4, send_share_uncertain = send_share_uncertain OR $6,
		docuseal_submission_id = COALESCE(NULLIF($5, ''), docuseal_submission_id)
		WHERE id = $1 AND (state = 'sending' OR (state = 'error' AND $5 <> ''))`,
		id, reason, s.now(), cleanup, submission, shareUncertain)
	if err == nil && cleanup {
		err = s.cleanupRequestSend(ctx, auth, ds, id)
	}
	if err != nil {
		s.c.Logf("lawpay-docuseal: cleanup for request %s: %v", id, err)
	}
}

type failedSend struct {
	matter, file, submission                    string
	tagged, leaseExpired, keyed, shareUncertain bool
}

func (s *Server) cleanupRequestSend(ctx context.Context, auth coreapi.Auth, ds adapters.DocuSeal, id string) error {
	var f failedSend
	err := s.c.DB.QueryRowContext(ctx, `SELECT matter_id, COALESCE(sent_file_id, ''), COALESCE(docuseal_submission_id, ''),
		send_tagged, send_lease_until IS NULL OR send_lease_until <= clock_timestamp(), send_share_uncertain,
		EXISTS (SELECT 1 FROM api_request_keys WHERE request_id = $1)
		FROM document_requests WHERE id = $1 AND state = 'error' AND send_cleanup_pending`, id).
		Scan(&f.matter, &f.file, &f.submission, &f.tagged, &f.leaseExpired, &f.shareUncertain, &f.keyed)
	if errors.Is(err, errNoRows) {
		return nil
	}
	if err != nil {
		return err
	}

	var unshareErr, archiveErr error
	if f.file != "" {
		call, cancel := context.WithTimeout(ctx, sendCleanupCallLimit)
		unshareErr = s.core.UnshareFile(call, auth, f.file)
		cancel()
	}
	call, cancel := context.WithTimeout(ctx, sendCleanupCallLimit)
	if f.submission == "" && f.tagged {
		f.submission, archiveErr = ds.FindSubmission(call, id)
	}
	if archiveErr == nil && f.submission != "" {
		archiveErr = ds.Archive(call, f.submission)
		if adapters.DocuSealNotFound(archiveErr) {
			archiveErr = nil
		}
	}
	cancel()

	if unshareErr != nil {
		s.openException(ctx, exception{Kind: "portal_copy_shared", MatterID: f.matter, SigningID: id, TransactionID: f.file,
			Detail: "The portal copy for a failed send could not be unshared. Check file " + f.file + " on the matter and remove client access."})
	}
	// A timed-out create or share can finish remotely. Check again after
	// the lease expires if either operation's result is still uncertain.
	waitingForCreate := f.tagged && f.submission == "" && !f.leaseExpired
	waitingForShare := f.shareUncertain && !f.leaseExpired
	if archiveErr != nil && !waitingForCreate {
		detail := "The submission for a failed send could not be verified. Check DocuSeal for request " + id + "."
		if f.submission != "" {
			detail = "The submission for a failed send could not be archived. Archive it in DocuSeal."
		}
		s.openException(ctx, exception{Kind: "docuseal_orphan", MatterID: f.matter, SigningID: id, TransactionID: f.submission, Detail: detail})
	}
	if archiveErr != nil || unshareErr != nil || waitingForCreate || waitingForShare {
		return errors.Join(archiveErr, unshareErr)
	}
	if !f.keyed && f.submission != "" {
		return s.deleteArchivedRequest(ctx, id)
	}
	_, err = s.c.DB.ExecContext(ctx, `UPDATE document_requests SET send_cleanup_pending = false,
		docuseal_submission_id = NULL, sent_file_id = NULL, audit_url = ''
		WHERE id = $1 AND state = 'error'`, id)
	return err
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
		st, err := s.settings(cleanup)
		if err == nil && st.DocumentsReady() {
			err = s.cleanupRequestSend(cleanup, a.auth, s.docuseal(st), g.ID)
		}
		if err != nil {
			s.c.Logf("lawpay-docuseal: cleanup for request %s: %v", g.ID, err)
		}
	}
	return s.requestView(ctx, g.ID)
}

func (s *Server) sweepRequestSends(ctx context.Context, st Settings) error {
	rows, err := s.c.DB.QueryContext(ctx, `SELECT id FROM document_requests WHERE
		(`+staleSend+`) OR ($2 AND state = 'error' AND send_cleanup_pending)`, legacySendGrace.Microseconds(), st.DocumentsReady())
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
		if err == nil && st.DocumentsReady() {
			err = s.cleanupRequestSend(cleanup, coreapi.Service, s.docuseal(st), id)
		}
		cancel()
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *Server) sweepWaitingSigners(ctx context.Context, st Settings) error {
	rows, err := s.c.DB.QueryContext(ctx, `SELECT id FROM document_requests g WHERE state = 'sent' AND EXISTS (
		SELECT 1 FROM signers sg WHERE sg.request_id = g.id AND sg.status = 'waiting' AND sg.sign_order = (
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

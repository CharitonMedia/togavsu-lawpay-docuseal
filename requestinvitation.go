package lawpaydocuseal

import (
	"context"
	"errors"
	"net/http"

	"github.com/CharitonMedia/togavsu-lawpay-docuseal/internal/coreapi"
)

const invitationLock = "lawpay-docuseal invitations"

func invitationPending() *appError {
	return fail(http.StatusConflict, "not_sent", "The first invitation is still pending. Check the request before resending.")
}

// sendNext queues the current turn and delivers any invitations still outstanding.
func (s *Server) sendNext(ctx context.Context, auth coreapi.Auth, st Settings, g Request) error {
	lock, err := s.tryRequestLock(ctx, invitationLock, g.ID)
	if err != nil {
		return err
	}
	if lock == nil {
		return errors.New("another worker is handling the invitations")
	}
	defer discardRequestConnection(lock)
	useSender := auth.Context != ""
	if err := s.queueInvitations(ctx, g.ID, useSender); err != nil {
		return err
	}
	g, found, err := s.requestByID(ctx, g.ID)
	if err != nil || !found || g.State != "sent" {
		return err
	}
	sender := actor{auth: auth}
	if useSender {
		sender.userID = g.SentBy
	}
	var retry error
	for _, sg := range g.Signers {
		if !sg.invitationPending || sg.invitationUseSender != useSender {
			continue
		}
		if err := s.deliverInvitation(ctx, sender, st, g, sg); err != nil {
			retry = errors.Join(retry, err)
		}
	}
	return retry
}

// deliverInvitation settles a queued invitation while the caller holds the invitation lock.
func (s *Server) deliverInvitation(ctx context.Context, sender actor, st Settings, g Request, sg RequestSigner) error {
	if sg.Status == "sent" {
		if _, err := s.deliverWithReceipts(ctx, sender, st, g, sg, "link", true); err != nil {
			return err
		}
	}
	_, err := s.c.DB.ExecContext(ctx, `DELETE FROM signer_invitations WHERE signer_id = $1`, sg.ID)
	return err
}

var errInvitationNeedsSender = fail(http.StatusConflict, "not_sent", "The staff user who started the first email needs to retry it.")

// invitationMailAuth preserves the Core caller and link type across retries.
func (s *Server) invitationMailAuth(ctx context.Context, sg RequestSigner, user string, auth coreapi.Auth, viaPortal bool) (coreapi.Auth, error) {
	if sg.invitationMailBy != nil {
		switch *sg.invitationMailBy {
		case "":
			user = ""
			auth = coreapi.Auth{Idempotency: auth.Idempotency}
		case user:
		default:
			return coreapi.Auth{}, errInvitationNeedsSender
		}
	}
	if sg.invitationViaPortal == nil {
		res, err := s.c.DB.ExecContext(ctx, `UPDATE signer_invitations SET mail_attempt_by = $2, mail_via_portal = $3
			WHERE signer_id = $1 AND mail_via_portal IS NULL`, sg.ID, user, viaPortal)
		if err != nil {
			return coreapi.Auth{}, err
		}
		if n, err := res.RowsAffected(); err != nil || n != oneRow {
			return coreapi.Auth{}, errors.New("the invitation changed before its email could be sent")
		}
	}
	return auth, nil
}

func (s *Server) queueInvitations(ctx context.Context, id string, useSender bool) error {
	tx, err := s.c.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var state string
	var every, most int
	var dispatch bool
	err = tx.QueryRowContext(ctx, `SELECT state, reminder_every, reminder_max,
		EXISTS (SELECT 1 FROM document_request_dispatches WHERE request_id = $1)
		FROM document_requests WHERE id = $1 FOR UPDATE`, id).Scan(&state, &every, &most, &dispatch)
	if err != nil || state != "sent" || (dispatch && !useSender) {
		return err
	}
	now := s.now()
	_, err = tx.ExecContext(ctx, `WITH invited AS (
		UPDATE signers SET status = 'sent', sent_at = $2
		WHERE request_id = $1 AND status = 'waiting' AND sign_order = (
			SELECT min(sign_order) FROM signers WHERE request_id = $1 AND status IN ('waiting', 'sent'))
		RETURNING id
	), work AS (
		INSERT INTO signer_invitations (signer_id, request_id, use_sender, mail_attempt_by)
		SELECT id, $1, $3, 'unattempted' FROM invited
	)
	INSERT INTO reminder_schedule (signer_id, request_id, every_days, max_count, next_at)
	SELECT id, $1, $4, $5, $6 FROM invited WHERE $4 > 0 AND $5 > 0
	ON CONFLICT (signer_id) DO NOTHING`, id, now, useSender, every, most, now.AddDate(zero, zero, every))
	if err != nil {
		return err
	}
	return tx.Commit()
}

// A later signing turn may be interrupted after a webhook advances the previous signer.
// Look for both saved work and newly eligible signers whose transition never committed.
func (s *Server) recoverSignerInvitations(ctx context.Context) {
	rows, err := s.c.DB.QueryContext(ctx, `SELECT r.id FROM document_requests r WHERE r.state = 'sent'
		AND NOT EXISTS (SELECT 1 FROM document_request_dispatches WHERE request_id = r.id)
		AND (EXISTS (SELECT 1 FROM signer_invitations WHERE request_id = r.id)
			OR EXISTS (SELECT 1 FROM signers sg WHERE sg.request_id = r.id AND sg.status = 'waiting' AND sg.sign_order = (
				SELECT min(sign_order) FROM signers WHERE request_id = r.id AND status IN ('waiting', 'sent'))))
		ORDER BY r.id`)
	if err != nil {
		return
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return
		}
		ids = append(ids, id)
	}
	rows.Close()
	if rows.Err() != nil || len(ids) == zero {
		return
	}
	st, err := s.settings(ctx)
	if err != nil || !st.DocumentsReady() {
		return
	}
	for _, id := range ids {
		if err := s.sendNext(ctx, coreapi.Service, st, Request{ID: id}); err != nil && ctx.Err() == nil {
			s.c.Logf("lawpay-docuseal: recovering invitations for request %s: %v", id, err)
		}
	}
}

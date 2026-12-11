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
	rows, err := s.c.DB.QueryContext(ctx, `SELECT signer_id FROM signer_invitations WHERE request_id = $1 AND use_sender = $2`, g.ID, useSender)
	if err != nil {
		return err
	}
	pending := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		pending[id] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var retry error
	for _, sg := range g.Signers {
		if !pending[sg.ID] {
			continue
		}
		if sg.Status == "sent" {
			if _, err := s.deliverWithReceipts(ctx, auth, st, g, sg, "link", true); err != nil {
				retry = errors.Join(retry, err)
				continue
			}
		}
		if _, err := s.c.DB.ExecContext(ctx, `DELETE FROM signer_invitations WHERE signer_id = $1`, sg.ID); err != nil {
			retry = errors.Join(retry, err)
		}
	}
	return retry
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
		INSERT INTO signer_invitations (signer_id, request_id, use_sender)
		SELECT id, $1, $3 FROM invited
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

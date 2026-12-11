package lawpaydocuseal

import (
	"context"
	"time"

	"github.com/CharitonMedia/togavsu-lawpay-docuseal/internal/coreapi"
)

func (s *Server) cleanDisplacedRequestPDF(ctx context.Context, a actor, claim *requestClaim) {
	if claim.pdf.id != "" && !s.tryCleanRequestPDF(ctx, a, claim.pdf) {
		s.queueRequestPDFCleanup(ctx, claim.id, claim.pdf)
	}
}

func (s *Server) queueRequestPDFCleanup(ctx context.Context, attempt string, pdf requestPDF) {
	write := func(ctx context.Context) error { return s.saveRequestPDFCleanup(ctx, attempt, pdf) }
	if err := s.retryRequestWrite(ctx, "saving converted PDF cleanup", attempt, write); err != nil {
		s.requestWrites.Go(func() { s.retryPendingRequestWrite(write) })
	}
}

func (s *Server) retryPendingRequestWrite(write func(context.Context) error) {
	for delay := requestWriteBackoff; ; delay = min(delay*two, requestReleaseMaxBackoff) {
		time.Sleep(delay)
		if err := write(context.Background()); err == nil {
			return
		}
	}
}

const insertRequestPDFCleanup = `INSERT INTO request_pdf_cleanups
	(attempt_id, document_id, version_id, matter_id, contact_id, folder_id)`

func (s *Server) saveRequestPDFCleanup(ctx context.Context, attempt string, pdf requestPDF) error {
	_, err := s.c.DB.ExecContext(ctx, insertRequestPDFCleanup+`
		SELECT $1, $2, $3, $4, $5, $6 WHERE NOT EXISTS (SELECT 1 FROM document_requests WHERE id = $1)
		ON CONFLICT (attempt_id) DO NOTHING`, attempt, pdf.id, pdf.version, pdf.matter, pdf.contact, pdf.folder)
	return err
}

func (s *Server) recoverRequestPDFs(ctx context.Context) {
	if err := s.detachLinkedRequestPDFs(ctx); err != nil && ctx.Err() == nil {
		s.c.Logf("lawpay-docuseal: detaching converted PDF cleanup: %v", err)
	}
	rows, err := s.c.DB.QueryContext(ctx, `SELECT attempt_id, document_id, version_id, matter_id, contact_id, folder_id
		FROM request_pdf_cleanups ORDER BY attempt_id`)
	if err != nil {
		return
	}
	type cleanup struct {
		attempt string
		pdf     requestPDF
	}
	var pending []cleanup
	for rows.Next() {
		var item cleanup
		if err := rows.Scan(&item.attempt, &item.pdf.id, &item.pdf.version, &item.pdf.matter, &item.pdf.contact, &item.pdf.folder); err != nil {
			break
		}
		pending = append(pending, item)
	}
	_ = rows.Close()
	for _, item := range pending {
		if err := s.cleanRequestPDF(ctx, actor{auth: coreapi.Service}, item.pdf); err == nil {
			_, _ = s.c.DB.ExecContext(ctx, `DELETE FROM request_pdf_cleanups WHERE attempt_id = $1`, item.attempt)
		}
	}
}

// A legacy writer can save a permanent key while a preparation is still in
// flight. Release its stale claim independently of replays of the saved key.
func (s *Server) detachLinkedRequestPDFs(ctx context.Context) error {
	rows, err := s.c.DB.QueryContext(ctx, `SELECT c.user_id, c.key_sha256, c.claim_owner, c.claim_id, c.reclaimable
		FROM api_request_claims c JOIN api_request_keys k USING (user_id, key_sha256)`)
	if err != nil {
		return err
	}
	type linkedClaim struct {
		key apiRequestKey
		row requestClaimRow
	}
	var linked []linkedClaim
	for rows.Next() {
		var claim linkedClaim
		if err := rows.Scan(&claim.key.userID, &claim.key.digest, &claim.row.owner, &claim.row.id, &claim.row.reclaimable); err != nil {
			_ = rows.Close()
			return err
		}
		linked = append(linked, claim)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, claim := range linked {
		if _, active := s.requestAttempts.Load(claim.row.id); active && !claim.row.reclaimable {
			continue
		}
		if err := s.detachLinkedRequestPDF(ctx, claim.key, claim.row); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) detachLinkedRequestPDF(ctx context.Context, key apiRequestKey, row requestClaimRow) error {
	tx, err := s.c.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if !row.reclaimable {
		var locked bool
		err := tx.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock($1)`,
			requestLockID(requestOwnerLock, row.owner)).Scan(&locked)
		if err != nil || !locked {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `WITH abandoned AS (
		DELETE FROM api_request_claims WHERE user_id = $1 AND key_sha256 = $2 AND claim_owner = $3 AND claim_id = $4
		RETURNING `+requestPDFColumns+`
	) `+insertRequestPDFCleanup+`
	SELECT attempt, id, version, matter, contact, folder FROM abandoned AS a(id, version, matter, contact, folder, attempt)
	WHERE id <> '' ON CONFLICT (attempt_id) DO NOTHING`,
		key.userID, key.digest, row.owner, row.id)
	if err != nil {
		return err
	}
	return tx.Commit()
}

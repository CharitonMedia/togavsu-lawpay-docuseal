package lawpaydocuseal

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"errors"
	"net/http"
	"time"

	"github.com/CharitonMedia/togavsu-lawpay-docuseal/internal/coreapi"
)

const requestOwnerLock = "lawpay-docuseal request owner"

type requestClaimOwner struct {
	id   string
	conn *sql.Conn
}

func requestLockID(namespace, id string) int64 {
	digest := sha256.Sum256([]byte(namespace + "\x00" + id))
	return int64(binary.BigEndian.Uint64(digest[:]))
}

// StartRequestClaims reserves the advisory lock before serving requests.
func (s *Server) StartRequestClaims(ctx context.Context) error {
	_, err := s.requestOwnerSession(ctx)
	return err
}

func (s *Server) requestOwnerSession(ctx context.Context) (*requestClaimOwner, error) {
	s.requestOwnerMu.Lock()
	defer s.requestOwnerMu.Unlock()
	if owner := s.requestOwner; owner != nil {
		if err := owner.conn.PingContext(ctx); err == nil {
			return owner, nil
		}
		discardRequestConnection(owner.conn)
		s.requestOwner = nil
	}

	conn, err := s.c.DB.Conn(ctx)
	if err != nil {
		return nil, err
	}
	// Each new session uses a fresh ID so reconnecting cannot revive its predecessor's claims.
	owner := &requestClaimOwner{id: rand.Text(), conn: conn}
	var locked bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1)`,
		requestLockID(requestOwnerLock, owner.id)).Scan(&locked); err != nil {
		discardRequestConnection(conn)
		return nil, err
	}
	if !locked {
		_ = conn.Close()
		return nil, errors.New("request owner lock is already held")
	}
	s.requestOwner = owner
	return owner, nil
}

// CloseRequestClaims saves pending releases before giving up the advisory lock.
func (s *Server) CloseRequestClaims() {
	s.requestOwnerMu.Lock()
	defer s.requestOwnerMu.Unlock()
	s.requestReleases.Wait()
	if s.requestOwner != nil {
		discardRequestConnection(s.requestOwner.conn)
		s.requestOwner = nil
	}
}

func discardRequestConnection(conn *sql.Conn) {
	// Closing a sql.Conn alone returns the session to its pool.
	_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	_ = conn.Close()
}

func (s *Server) requestOwnerFailed(owner *requestClaimOwner, err error) error {
	if owner != nil {
		s.requestOwnerMu.Lock()
		if s.requestOwner == owner {
			discardRequestConnection(owner.conn)
			s.requestOwner = nil
		}
		s.requestOwnerMu.Unlock()
	}
	s.c.Logf("lawpay-docuseal: checking retry key lock: %v", err)
	return errRequestClaimUncertain
}

func (s *Server) requestClaimActive(ctx context.Context, row requestClaimRow, owner *requestClaimOwner) (bool, error) {
	if row.reclaimable || row.owner == owner.id {
		return false, nil
	}
	// The probe and unlock run on the same session, independently of HTTP cancellation.
	var unlocked bool
	err := owner.conn.QueryRowContext(ctx, `SELECT CASE WHEN pg_try_advisory_lock($1)
		THEN pg_advisory_unlock($1) ELSE false END`, requestLockID(requestOwnerLock, row.owner)).Scan(&unlocked)
	return !unlocked, err
}

type apiRequestKey struct {
	userID, digest, fingerprint string
}

type requestClaim struct {
	key         apiRequestKey
	id          string // The candidate request ID also identifies this attempt before it is ready.
	owner       string
	pdf         requestPDF
	pdfRecorded bool
	ready       bool
	lost        bool
}

type requestClaimRow struct {
	owner, id, requestID, fingerprint string
	pdf                               requestPDF
	reclaimable, hasPDFCleanup        bool
}

type requestPDF struct {
	id, version, matter, contact, folder string
}

func convertedRequestPDF(f coreapi.FileInfo) requestPDF {
	return requestPDF{id: f.ID, version: f.CurrentVersionID, matter: f.Matter(), contact: f.ContactID, folder: f.FolderID}
}

var (
	errRequestClaimUncertain = &appError{Status: http.StatusServiceUnavailable, Code: "request_claim_uncertain", RetryAfter: "1",
		Message: "The request could not be saved. Retry with the same key and body."}
	errRequestKeyReused = fail(http.StatusUnprocessableEntity, "idempotency_key_reused",
		"This Idempotency-Key was already used with a different request body or matter. Use a new key.")
	errRequestKeyTaken       = errors.New("signing request key already linked")
	errRequestPDFUnavailable = fail(http.StatusServiceUnavailable, "request_pdf_cleanup_unconfirmed",
		"Core could not confirm whether the earlier converted PDF was purged or is inaccessible. The retry key still has its cleanup record.")
)

func (s *Server) sendKeyedRequest(ctx context.Context, a actor, in SendInput, key apiRequestKey) (Request, error) {
	linked, err := key.readLinked(ctx, s.c.DB.QueryRowContext)
	if err == nil && (!linked.hasPDFCleanup || linked.fingerprint != key.fingerprint) {
		return s.replayRequest(ctx, a, key, linked)
	}
	if err != nil && !errors.Is(err, errNoRows) {
		s.c.Logf("lawpay-docuseal: reading retry key: %v", err)
		return Request{}, errRequestClaimUncertain
	}

	claim := requestClaim{key: key, id: s.id()}
	cleanup := context.WithoutCancel(ctx)
	s.requestAttempts.Store(claim.id, false)
	defer func() {
		if claim.owner != "" && !claim.ready && !claim.lost {
			s.releaseRequestClaim(cleanup, claim)
		} else {
			s.requestAttempts.Delete(claim.id)
		}
	}()
	row, commitErr, err := s.acquireRequestClaim(ctx, &claim)
	if commitErr != nil {
		s.c.Logf("lawpay-docuseal: committing retry key claim: %v", commitErr)
		// Reuse the attempt ID so its own committed claim can be recognized.
		row, commitErr, err = s.acquireRequestClaim(cleanup, &claim)
		if commitErr != nil {
			s.c.Logf("lawpay-docuseal: retrying retry key claim commit: %v", commitErr)
			return Request{}, errRequestClaimUncertain
		}
	}
	if err != nil {
		var ae *appError
		if errors.As(err, &ae) {
			return Request{}, ae
		}
		s.c.Logf("lawpay-docuseal: acquiring retry key: %v", err)
		return Request{}, errRequestClaimUncertain
	}
	if !claim.heldBy(row) {
		if row.requestID != "" {
			return s.replayRequest(ctx, a, key, row)
		}
		return Request{}, &appError{Status: http.StatusConflict, Code: "request_in_progress", RetryAfter: "1",
			Message: "A request with this key is still being prepared. Retry with the same key and body."}
	}

	if row.pdf.id != "" {
		if err := s.cleanRequestPDF(cleanup, a, row.pdf); err != nil {
			return Request{}, err
		}
		if row.requestID == "" {
			if err := s.recordRequestPDF(cleanup, &claim); err != nil {
				return Request{}, err
			}
		}
	}
	if row.requestID != "" {
		if err := s.deleteRequestClaim(cleanup, &claim); err != nil {
			s.c.Logf("lawpay-docuseal: deleting finished retry key claim: %v", err)
		}
		return s.replayRequest(ctx, a, key, row)
	}
	defer func() {
		if !claim.ready {
			s.cleanupRequestClaim(cleanup, a, &claim)
		}
	}()
	g, err := s.sendRequest(ctx, a, in, &claim)
	if !errors.Is(err, errRequestKeyTaken) {
		return g, err
	}
	// A version that writes directly to api_request_keys may win while we prepare.
	linked, err = key.readLinked(ctx, s.c.DB.QueryRowContext)
	if err != nil {
		s.c.Logf("lawpay-docuseal: reading the winning retry key: %v", err)
		return Request{}, errRequestClaimUncertain
	}
	return s.replayRequest(ctx, a, key, linked)
}

func (s *Server) replayRequest(ctx context.Context, a actor, key apiRequestKey, row requestClaimRow) (Request, error) {
	if row.fingerprint != key.fingerprint {
		return Request{}, errRequestKeyReused
	}
	return s.GetRequest(ctx, a, row.requestID)
}

func (s *Server) retryRequestWrite(ctx context.Context, action, id string, write func(context.Context) error) error {
	var err error
	for attempt := range requestWriteAttempts {
		if attempt > zero {
			time.Sleep(time.Duration(attempt) * requestWriteBackoff)
		}
		if err = write(ctx); err == nil {
			return nil
		}
	}
	s.c.Logf("lawpay-docuseal: %s for request %s: %v", action, id, err)
	return err
}

func (claim *requestClaim) heldBy(row requestClaimRow) bool {
	return !row.reclaimable && row.owner == claim.owner && row.id == claim.id
}

func (key apiRequestKey) readLinked(ctx context.Context, query func(context.Context, string, ...any) *sql.Row) (requestClaimRow, error) {
	var row requestClaimRow
	err := query(ctx, `SELECT fingerprint, request_id, EXISTS (
		SELECT 1 FROM api_request_claims WHERE user_id = $1 AND key_sha256 = $2 AND converted_document_id <> ''
	) FROM api_request_keys WHERE user_id = $1 AND key_sha256 = $2`,
		key.userID, key.digest).Scan(&row.fingerprint, &row.requestID, &row.hasPDFCleanup)
	return row, err
}

const requestPDFColumns = `COALESCE(converted_document_id, ''), COALESCE(converted_document_version_id, ''),
	COALESCE(converted_document_matter_id, ''), COALESCE(converted_document_contact_id, ''), COALESCE(converted_document_folder_id, '')`

func (key apiRequestKey) readClaim(ctx context.Context, tx *sql.Tx, lock bool) (requestClaimRow, error) {
	query := `SELECT claim_owner, claim_id, fingerprint, reclaimable, ` + requestPDFColumns +
		` FROM api_request_claims WHERE user_id = $1 AND key_sha256 = $2`
	if lock {
		query += ` FOR UPDATE`
	}
	var row requestClaimRow
	err := tx.QueryRowContext(ctx, query, key.userID, key.digest).
		Scan(&row.owner, &row.id, &row.fingerprint, &row.reclaimable,
			&row.pdf.id, &row.pdf.version, &row.pdf.matter, &row.pdf.contact, &row.pdf.folder)
	return row, err
}

func (s *Server) acquireRequestClaim(ctx context.Context, claim *requestClaim) (row requestClaimRow, commitErr, err error) {
	probe := context.WithoutCancel(ctx)
	owner, err := s.requestOwnerSession(probe)
	if err != nil {
		return row, nil, s.requestOwnerFailed(nil, err)
	}
	return s.acquireRequestClaimTx(ctx, claim, owner)
}

func (s *Server) acquireRequestClaimTx(ctx context.Context, claim *requestClaim, owner *requestClaimOwner) (row requestClaimRow, commitErr, err error) {
	probe := context.WithoutCancel(ctx)
	tx, err := s.c.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return row, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	key := claim.key
	for {
		row, err = key.readClaim(ctx, tx, false)
		missing := errors.Is(err, errNoRows)
		if err != nil && !missing {
			return row, nil, err
		}
		// Read the permanent key after the preparation row. Finalization swaps the two
		// in one transaction, and an older version may write a key during preparation.
		linked, err := key.readLinked(ctx, tx.QueryRowContext)
		if !errors.Is(err, errNoRows) {
			if err != nil || !linked.hasPDFCleanup || linked.fingerprint != key.fingerprint {
				return linked, nil, err
			}
			if missing || row.pdf.id == "" {
				// A cleanup record appeared between the two reads.
				continue
			}
		}
		if !missing {
			if linked.requestID == "" && row.fingerprint != key.fingerprint {
				return row, nil, errRequestKeyReused
			}
			if claim.heldBy(row) && row.owner == owner.id {
				if linked.requestID != "" {
					row.requestID, row.fingerprint = linked.requestID, linked.fingerprint
				}
				return row, nil, nil
			}
			if pending, ok := s.requestAttempts.Load(row.id); ok && !row.reclaimable {
				if linked.requestID != "" {
					return linked, nil, nil
				}
				if pending.(bool) {
					return row, nil, errRequestClaimUncertain
				}
				return row, nil, nil
			}
			active, err := s.requestClaimActive(probe, row, owner)
			if err != nil {
				_ = tx.Rollback()
				return row, nil, s.requestOwnerFailed(owner, err)
			}
			if active {
				if linked.requestID != "" {
					return linked, nil, nil
				}
				return row, nil, nil
			}
		}
		if err := owner.conn.PingContext(probe); err != nil {
			_ = tx.Rollback()
			return row, nil, s.requestOwnerFailed(owner, err)
		}
		now := s.now()
		if missing {
			err = tx.QueryRowContext(ctx, `INSERT INTO api_request_claims
				(user_id, key_sha256, fingerprint, claim_owner, claim_id, created_at, updated_at)
				VALUES ($1, $2, $3, $4, $5, $6, $6) ON CONFLICT DO NOTHING RETURNING claim_id`,
				key.userID, key.digest, key.fingerprint, owner.id, claim.id, now).Scan(&row.id)
		} else {
			err = tx.QueryRowContext(ctx, `UPDATE api_request_claims SET claim_owner = $3, claim_id = $4, updated_at = $5, reclaimable = false
				WHERE user_id = $1 AND key_sha256 = $2 AND claim_id = $6 AND claim_owner = $7
				RETURNING `+requestPDFColumns,
				key.userID, key.digest, owner.id, claim.id, now, row.id, row.owner).
				Scan(&row.pdf.id, &row.pdf.version, &row.pdf.matter, &row.pdf.contact, &row.pdf.folder)
		}
		if err == nil {
			// A concurrent send may have replaced its claim after both of our reads.
			linked, err := key.readLinked(ctx, tx.QueryRowContext)
			if err == nil {
				if row.pdf.id == "" {
					if _, err := tx.ExecContext(ctx, deleteRequestClaimSQL, key.userID, key.digest, owner.id, claim.id); err != nil {
						return row, nil, err
					}
					return linked, tx.Commit(), nil
				}
				row.requestID, row.fingerprint = linked.requestID, linked.fingerprint
			} else if !errors.Is(err, errNoRows) {
				return row, nil, err
			}
			claim.owner = owner.id
			row.owner, row.id, row.reclaimable = owner.id, claim.id, false
			return row, tx.Commit(), nil
		}
		if !errors.Is(err, errNoRows) {
			return row, nil, err
		}
		// The row changed after the read. Read again before deciding whether to write.
	}
}

func (s *Server) rereadRequestClaim(ctx context.Context, key apiRequestKey) (requestClaimRow, error) {
	tx, err := s.c.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return requestClaimRow{}, err
	}
	defer func() { _ = tx.Rollback() }()
	// Wait for an in-flight update or delete of this claim to settle before reading the link.
	row, err := key.readClaim(ctx, tx, true)
	if err != nil && !errors.Is(err, errNoRows) {
		return row, err
	}
	linked, linkErr := key.readLinked(ctx, tx.QueryRowContext)
	if linkErr == nil {
		row.requestID = linked.requestID
		return row, nil
	}
	if !errors.Is(linkErr, errNoRows) {
		return row, linkErr
	}
	return row, err
}

func (s *Server) recordRequestPDF(ctx context.Context, claim *requestClaim) error {
	var id string
	pdf := claim.pdf
	err := s.c.DB.QueryRowContext(ctx, `UPDATE api_request_claims SET converted_document_id = $5,
		converted_document_version_id = $6, converted_document_matter_id = $7,
		converted_document_contact_id = $8, converted_document_folder_id = $9, updated_at = $10
		WHERE user_id = $1 AND key_sha256 = $2 AND claim_owner = $3 AND claim_id = $4 AND NOT reclaimable RETURNING claim_id`,
		claim.key.userID, claim.key.digest, claim.owner, claim.id, nullable(pdf.id),
		nullable(pdf.version), nullable(pdf.matter), nullable(pdf.contact), nullable(pdf.folder), s.now()).Scan(&id)
	if errors.Is(err, errNoRows) {
		claim.lost = true
		return errRequestClaimUncertain
	}
	claim.pdfRecorded = err == nil && pdf.id != ""
	return err
}

func (s *Server) cleanRequestPDF(ctx context.Context, a actor, pdf requestPDF) error {
	// The converted file may have been selected as the source of another request.
	var used bool
	err := s.c.DB.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM document_requests WHERE file_id = $1)`, pdf.id).Scan(&used)
	if err != nil || used {
		return err
	}
	f, err := s.core.GetFileInfo(ctx, a.auth, pdf.id)
	if err == nil {
		// Older claims have no conversion snapshot. Leave their files in place.
		if f.TrashedAt != nil || pdf.version == "" || convertedRequestPDF(f) != pdf {
			return nil
		}
		err = s.core.TrashFile(ctx, a.auth, pdf.id)
		if !coreapi.Is(err, http.StatusNotFound) {
			return err
		}
		// The file may have been purged or become inaccessible since the first read.
		f, err = s.core.GetFileInfo(ctx, a.auth, pdf.id)
		if err == nil {
			if f.TrashedAt != nil || convertedRequestPDF(f) != pdf {
				return nil
			}
			return errRequestPDFUnavailable
		}
	}
	var problem *coreapi.Error
	if errors.As(err, &problem) && (problem.Status == http.StatusGone ||
		(problem.Status == http.StatusNotFound && problem.Code == "file_purged")) {
		return nil
	}
	if coreapi.Is(err, http.StatusNotFound) || coreapi.Is(err, http.StatusForbidden) {
		return errRequestPDFUnavailable
	}
	return err
}

func (s *Server) cleanupRequestClaim(ctx context.Context, a actor, claim *requestClaim) {
	if claim.lost {
		if claim.pdf.id != "" && !claim.pdfRecorded {
			s.tryCleanRequestPDF(ctx, a, claim.pdf)
		}
		return
	}
	row, err := s.rereadRequestClaim(ctx, claim.key)
	if err != nil && !errors.Is(err, errNoRows) {
		s.c.Logf("lawpay-docuseal: checking retry key before cleanup: %v", err)
		// A failed write of the newly converted PDF stopped preparation before commit.
		if claim.pdf.id != "" && !claim.pdfRecorded {
			if s.tryCleanRequestPDF(ctx, a, claim.pdf) {
				claim.pdf = requestPDF{}
			}
		}
		return
	}
	if row.requestID == claim.id {
		return
	}
	if err == nil && !claim.heldBy(row) {
		if claim.pdf.id != "" && !claim.pdfRecorded && row.pdf.id != claim.pdf.id {
			s.tryCleanRequestPDF(ctx, a, claim.pdf)
		}
		return
	}
	pdf := row.pdf
	if pdf.id == "" {
		pdf = claim.pdf
	}
	if pdf.id != "" && !s.tryCleanRequestPDF(ctx, a, pdf) {
		return
	}
	if errors.Is(err, errNoRows) {
		return
	}
	if err := s.deleteRequestClaim(ctx, claim); err != nil {
		s.c.Logf("lawpay-docuseal: deleting retry key claim: %v", err)
		row, err := s.rereadRequestClaim(ctx, claim.key)
		if err == nil && claim.heldBy(row) {
			if err := s.deleteRequestClaim(ctx, claim); err != nil {
				s.c.Logf("lawpay-docuseal: retrying deletion of retry key claim: %v", err)
			}
		} else if err != nil && !errors.Is(err, errNoRows) {
			s.c.Logf("lawpay-docuseal: checking retry key after deletion error: %v", err)
		}
	}
}

func (s *Server) tryCleanRequestPDF(ctx context.Context, a actor, pdf requestPDF) bool {
	if err := s.cleanRequestPDF(ctx, a, pdf); err != nil {
		s.c.Logf("lawpay-docuseal: cleaning up converted PDF %s: %v", pdf.id, err)
		return false
	}
	return true
}

const deleteRequestClaimSQL = `DELETE FROM api_request_claims
	WHERE user_id = $1 AND key_sha256 = $2 AND claim_owner = $3 AND claim_id = $4 AND NOT reclaimable`

func (s *Server) deleteRequestClaim(ctx context.Context, claim *requestClaim) error {
	_, err := s.c.DB.ExecContext(ctx, deleteRequestClaimSQL, claim.key.userID, claim.key.digest, claim.owner, claim.id)
	if err == nil {
		claim.owner = ""
	}
	return err
}

func (s *Server) releaseRequestClaim(ctx context.Context, claim requestClaim) {
	err := s.retryRequestWrite(ctx, "releasing retry key claim", claim.id, func(ctx context.Context) error {
		return s.saveRequestRelease(ctx, claim)
	})
	if err == nil {
		s.requestAttempts.Delete(claim.id)
		return
	}

	s.requestOwnerMu.Lock()
	defer s.requestOwnerMu.Unlock()
	s.requestAttempts.Store(claim.id, true)
	s.requestReleases.Go(func() { s.retryRequestRelease(claim) })
}

func (s *Server) retryRequestRelease(claim requestClaim) {
	defer s.requestAttempts.Delete(claim.id)
	for delay := requestWriteBackoff; ; delay = min(delay*two, requestReleaseMaxBackoff) {
		time.Sleep(delay)
		if err := s.saveRequestRelease(context.Background(), claim); err == nil {
			return
		}
	}
}

func (s *Server) saveRequestRelease(ctx context.Context, claim requestClaim) error {
	pdf := claim.pdf
	_, err := s.c.DB.ExecContext(ctx, `UPDATE api_request_claims SET reclaimable = true,
		converted_document_id = COALESCE(converted_document_id, $5),
		converted_document_version_id = CASE WHEN converted_document_id IS NULL THEN $6 ELSE converted_document_version_id END,
		converted_document_matter_id = CASE WHEN converted_document_id IS NULL THEN $7 ELSE converted_document_matter_id END,
		converted_document_contact_id = CASE WHEN converted_document_id IS NULL THEN $8 ELSE converted_document_contact_id END,
		converted_document_folder_id = CASE WHEN converted_document_id IS NULL THEN $9 ELSE converted_document_folder_id END,
		updated_at = $10 WHERE user_id = $1 AND key_sha256 = $2 AND claim_owner = $3 AND claim_id = $4`,
		claim.key.userID, claim.key.digest, claim.owner, claim.id, nullable(pdf.id),
		nullable(pdf.version), nullable(pdf.matter), nullable(pdf.contact), nullable(pdf.folder), s.now())
	return err
}

func (s *Server) markRequestReady(ctx context.Context, tx *sql.Tx, claim *requestClaim) error {
	var id string
	err := tx.QueryRowContext(ctx, deleteRequestClaimSQL+` RETURNING claim_id`,
		claim.key.userID, claim.key.digest, claim.owner, claim.id).Scan(&id)
	if errors.Is(err, errNoRows) {
		claim.lost = true
		return errRequestClaimUncertain
	}
	if err != nil {
		return err
	}
	err = tx.QueryRowContext(ctx, `INSERT INTO api_request_keys (user_id, key_sha256, fingerprint, request_id, created_at)
		VALUES ($1, $2, $3, $4, $5) ON CONFLICT DO NOTHING RETURNING request_id`,
		claim.key.userID, claim.key.digest, claim.key.fingerprint, claim.id, s.now()).Scan(&id)
	if errors.Is(err, errNoRows) {
		return errRequestKeyTaken
	}
	return err
}

func (s *Server) resolveRequestCommit(ctx context.Context, claim *requestClaim, commitErr error) error {
	row, err := s.rereadRequestClaim(ctx, claim.key)
	if err == nil && row.requestID == claim.id {
		return nil
	}
	s.c.Logf("lawpay-docuseal: committing request %s: %v (retry key read: %v)", claim.id, commitErr, err)
	return errRequestClaimUncertain
}

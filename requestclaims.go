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
	"sync"
	"time"
)

const requestOwnerLock = "lawpay-docuseal request owner"

var requestInstanceID = rand.Text()
var requestAttempts sync.Map

func requestLockID(namespace, id string) int64 {
	digest := sha256.Sum256([]byte(namespace + "\x00" + id))
	return int64(binary.BigEndian.Uint64(digest[:]))
}

// StartRequestClaims reserves the process's advisory lock before serving requests.
func (s *Server) StartRequestClaims(ctx context.Context) error {
	_, err := s.requestOwnerSession(ctx)
	return err
}

func (s *Server) requestOwnerSession(ctx context.Context) (*sql.Conn, error) {
	s.requestOwnerMu.Lock()
	defer s.requestOwnerMu.Unlock()
	if s.requestOwner != nil {
		return s.requestOwner, nil
	}
	conn, err := s.c.DB.Conn(ctx)
	if err != nil {
		return nil, err
	}
	var locked bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1)`,
		requestLockID(requestOwnerLock, requestInstanceID)).Scan(&locked); err != nil {
		discardRequestConnection(conn)
		return nil, err
	}
	if !locked {
		_ = conn.Close()
		return nil, errors.New("request owner lock is already held")
	}
	s.requestOwner = conn
	return conn, nil
}

// CloseRequestClaims releases the advisory lock after the server stops handling requests.
func (s *Server) CloseRequestClaims() {
	s.requestOwnerMu.Lock()
	defer s.requestOwnerMu.Unlock()
	if s.requestOwner != nil {
		discardRequestConnection(s.requestOwner)
		s.requestOwner = nil
	}
}

func discardRequestConnection(conn *sql.Conn) {
	// Closing a sql.Conn alone returns the session to its pool.
	_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	_ = conn.Close()
}

func (row requestClaimRow) active(ctx context.Context, owner *sql.Conn) (bool, error) {
	if row.owner == requestInstanceID {
		_, active := requestAttempts.Load(row.id)
		return active, nil
	}
	// The probe and unlock run on the same session. A canceled HTTP call must not
	// interrupt the unlock and leave another instance's lock held here.
	var unlocked bool
	err := owner.QueryRowContext(ctx, `SELECT CASE WHEN pg_try_advisory_lock($1)
		THEN pg_advisory_unlock($1) ELSE false END`,
		requestLockID(requestOwnerLock, row.owner)).Scan(&unlocked)
	if err != nil {
		discardRequestConnection(owner)
	}
	return !unlocked, err
}

type apiRequestKey struct {
	userID, digest, fingerprint string
}

type requestClaim struct {
	key         apiRequestKey
	id          string // The candidate request ID also identifies this attempt before it is ready.
	convertedID string
	ready       bool
	lost        bool
	failure     string
}

type requestClaimRow struct {
	state, owner, id, requestID, fingerprint, convertedID string
}

var errRequestClaimUncertain = fail(http.StatusServiceUnavailable, "request_claim_uncertain",
	"The request could not be saved. Retry with the same key and body.")

func (s *Server) sendKeyedRequest(ctx context.Context, a actor, in SendInput, key apiRequestKey) (Request, error) {
	claim := requestClaim{key: key, id: s.id()}
	cleanup := context.WithoutCancel(ctx)
	requestAttempts.Store(claim.id, struct{}{})
	defer func() {
		requestAttempts.Delete(claim.id)
		if claim.failure != "" {
			s.saveRequestClaimFailure(cleanup, &claim)
		}
	}()
	row, commitErr, err := s.acquireRequestClaim(ctx, &claim)
	if commitErr != nil {
		s.c.Logf("lawpay-docuseal: committing retry key claim: %v", commitErr)
		// Use the same attempt ID so a competing call from this process cannot be mistaken for this call.
		row, commitErr, err = s.acquireRequestClaim(context.WithoutCancel(ctx), &claim)
		if commitErr != nil || err != nil {
			s.c.Logf("lawpay-docuseal: resolving retry key claim: commit %v, read %v", commitErr, err)
			return Request{}, errRequestClaimUncertain
		}
	}
	if err != nil {
		return Request{}, err
	}
	if row.state == "ready" {
		if row.fingerprint != key.fingerprint {
			return Request{}, fail(http.StatusUnprocessableEntity, "idempotency_key_reused",
				"This Idempotency-Key was already used with a different request body or matter. Use a new key.")
		}
		return s.replayRequest(ctx, a, key, row.requestID)
	}
	if !claim.heldBy(row) {
		return Request{}, &appError{Status: http.StatusConflict, Code: "request_in_progress", RetryAfter: "1",
			Message: "A request with this key is still being prepared. Retry with the same key and body."}
	}

	if row.convertedID != "" {
		if err := s.trashRequestPDF(cleanup, a, row.convertedID); err != nil {
			return Request{}, err
		}
	}
	defer func() {
		if !claim.ready {
			s.cleanupRequestClaim(cleanup, a, &claim)
		}
	}()
	if row.convertedID != "" {
		if err := s.recordRequestPDF(ctx, &claim, ""); err != nil {
			return Request{}, err
		}
	}
	return s.sendRequest(ctx, a, in, &claim)
}

func (s *Server) saveRequestClaimFailure(ctx context.Context, claim *requestClaim) {
	// The attempt has finished before publishing this fallback, including for
	// replays handled by a different process that cannot see our registry.
	s.retryRequestFailure(ctx, "recording failure on retry key", claim.id, func(ctx context.Context) error {
		_, err := s.c.DB.ExecContext(ctx, `UPDATE api_request_claims SET failure_reason = $4, updated_at = $5
			WHERE user_id = $1 AND key_sha256 = $2 AND request_id = $3 AND state = 'ready'`,
			claim.key.userID, claim.key.digest, claim.id, claim.failure, s.now())
		return err
	})
}

func (s *Server) replayRequest(ctx context.Context, a actor, key apiRequestKey, id string) (Request, error) {
	g, err := s.GetRequest(ctx, a, id)
	if err != nil || g.State != "sending" {
		return g, err
	}
	if _, active := requestAttempts.Load(id); active {
		return g, nil
	}
	var reason string
	err = s.c.DB.QueryRowContext(ctx, `SELECT failure_reason FROM api_request_claims
		WHERE user_id = $1 AND key_sha256 = $2 AND request_id = $3`, key.userID, key.digest, id).Scan(&reason)
	if errors.Is(err, errNoRows) {
		return g, nil
	}
	if reason != "" {
		g.State, g.LastError = "error", reason
		g.Status, g.Label = requestStatus(g)
	}
	return g, err
}

func (s *Server) retryRequestFailure(ctx context.Context, action, id string, write func(context.Context) error) bool {
	var err error
	for attempt := range requestFailureWriteAttempts {
		if attempt > zero {
			time.Sleep(time.Duration(attempt) * requestFailureWriteBackoff)
		}
		if err = write(ctx); err == nil {
			return true
		}
	}
	s.c.Logf("lawpay-docuseal: %s for request %s: %v", action, id, err)
	return false
}

func (claim *requestClaim) heldBy(row requestClaimRow) bool {
	return row.state == "preparing" && row.owner == requestInstanceID && row.id == claim.id
}

func (key apiRequestKey) readClaim(ctx context.Context, tx *sql.Tx, lock bool) (requestClaimRow, error) {
	const columns = `SELECT state, COALESCE(claim_owner, ''), COALESCE(claim_id, ''), COALESCE(request_id, ''),
		fingerprint, COALESCE(converted_document_id, '') FROM `
	const byKey = ` WHERE user_id = $1 AND key_sha256 = $2`
	query := columns + `api_request_key_states` + byKey
	if lock {
		query = columns + `api_request_claims` + byKey + ` FOR UPDATE`
	}
	var row requestClaimRow
	err := tx.QueryRowContext(ctx, query, key.userID, key.digest).
		Scan(&row.state, &row.owner, &row.id, &row.requestID, &row.fingerprint, &row.convertedID)
	return row, err
}

func (s *Server) acquireRequestClaim(ctx context.Context, claim *requestClaim) (row requestClaimRow, commitErr, err error) {
	owner, err := s.requestOwnerSession(ctx)
	if err != nil {
		return row, nil, err
	}
	tx, err := s.c.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return row, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	key := claim.key
	for {
		row, err = key.readClaim(ctx, tx, false)
		missing := errors.Is(err, errNoRows)
		if !missing {
			if err != nil || row.state == "ready" || claim.heldBy(row) {
				return row, nil, err
			}
			active, err := row.active(context.WithoutCancel(ctx), owner)
			if err != nil || active {
				return row, nil, err
			}
		}
		if err := owner.PingContext(context.WithoutCancel(ctx)); err != nil {
			return row, nil, err
		}
		now := s.now()
		if missing {
			err = tx.QueryRowContext(ctx, `INSERT INTO api_request_claims
				(user_id, key_sha256, fingerprint, state, claim_owner, claim_id, created_at, updated_at)
				VALUES ($1, $2, $3, 'preparing', $4, $5, $6, $6) ON CONFLICT DO NOTHING RETURNING claim_id`,
				key.userID, key.digest, key.fingerprint, requestInstanceID, claim.id, now).Scan(&row.id)
		} else {
			err = tx.QueryRowContext(ctx, `UPDATE api_request_claims SET fingerprint = $3, claim_owner = $4, claim_id = $5, updated_at = $6
				WHERE user_id = $1 AND key_sha256 = $2 AND state = 'preparing' AND claim_id = $7 AND claim_owner = $8
				RETURNING COALESCE(converted_document_id, '')`,
				key.userID, key.digest, key.fingerprint, requestInstanceID, claim.id, now, row.id, row.owner).Scan(&row.convertedID)
		}
		if err == nil {
			row.state, row.owner, row.id = "preparing", requestInstanceID, claim.id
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
	// Wait for an in-flight update or delete of this claim to settle before acting on it.
	return key.readClaim(ctx, tx, true)
}

func (s *Server) recordRequestPDF(ctx context.Context, claim *requestClaim, fileID string) error {
	var id string
	err := s.c.DB.QueryRowContext(ctx, `UPDATE api_request_claims SET converted_document_id = $5, updated_at = $6
		WHERE user_id = $1 AND key_sha256 = $2 AND claim_owner = $3 AND claim_id = $4 AND state = 'preparing' RETURNING claim_id`,
		claim.key.userID, claim.key.digest, requestInstanceID, claim.id, nullable(fileID), s.now()).Scan(&id)
	if errors.Is(err, errNoRows) {
		claim.lost = true
		return errRequestClaimUncertain
	}
	return err
}

func (s *Server) trashRequestPDF(ctx context.Context, a actor, id string) error {
	if err := s.core.TrashFile(ctx, a.auth, id); err != nil {
		s.c.Logf("lawpay-docuseal: removing converted PDF %s: %v", id, err)
		return err
	}
	return nil
}

func (s *Server) cleanupRequestClaim(ctx context.Context, a actor, claim *requestClaim) {
	if claim.lost {
		if claim.convertedID != "" {
			_ = s.trashRequestPDF(ctx, a, claim.convertedID)
		}
		return
	}
	row, err := s.rereadRequestClaim(ctx, claim.key)
	if err != nil && !errors.Is(err, errNoRows) {
		s.c.Logf("lawpay-docuseal: checking retry key before cleanup: %v", err)
		return
	}
	if err == nil && !claim.heldBy(row) {
		if claim.convertedID != "" && row.requestID != claim.id {
			_ = s.trashRequestPDF(ctx, a, claim.convertedID)
		}
		return
	}
	fileID := firstNonEmpty(row.convertedID, claim.convertedID)
	if fileID != "" {
		if err := s.trashRequestPDF(ctx, a, fileID); err != nil {
			return
		}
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

func (s *Server) deleteRequestClaim(ctx context.Context, claim *requestClaim) error {
	_, err := s.c.DB.ExecContext(ctx, `DELETE FROM api_request_claims
		WHERE user_id = $1 AND key_sha256 = $2 AND claim_owner = $3 AND claim_id = $4 AND state = 'preparing'`,
		claim.key.userID, claim.key.digest, requestInstanceID, claim.id)
	return err
}

func (s *Server) markRequestReady(ctx context.Context, tx *sql.Tx, claim *requestClaim) error {
	var id string
	err := tx.QueryRowContext(ctx, `UPDATE api_request_claims SET state = 'ready', request_id = $4, claim_owner = NULL,
		claim_id = NULL, updated_at = $5
		WHERE user_id = $1 AND key_sha256 = $2 AND claim_owner = $3 AND claim_id = $4 AND state = 'preparing' RETURNING request_id`,
		claim.key.userID, claim.key.digest, requestInstanceID, claim.id, s.now()).Scan(&id)
	if errors.Is(err, errNoRows) {
		claim.lost = true
		return errRequestClaimUncertain
	}
	return err
}

func (s *Server) resolveRequestCommit(ctx context.Context, claim *requestClaim, commitErr error) error {
	row, err := s.rereadRequestClaim(ctx, claim.key)
	if err == nil && row.state == "ready" && row.requestID == claim.id {
		return nil
	}
	s.c.Logf("lawpay-docuseal: committing request %s: %v (retry key read: %v)", claim.id, commitErr, err)
	return errRequestClaimUncertain
}

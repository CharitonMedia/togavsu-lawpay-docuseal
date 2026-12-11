package lawpaydocuseal

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"hash/fnv"
	"io"
	"net/http"
	"sync"
)

// requestRoutes are the JSON endpoints for signing any document (PRD 11.9): DocuSeal
// templates and their maps, the send screen's options, layouts, and requests.
func (s *Server) requestRoutes(m *http.ServeMux) {
	m.HandleFunc("POST /contracts/signature.request.v1/{op}", s.contractHook)
	m.HandleFunc("GET /api/templates", s.api(func(ctx context.Context, v viewer, r *http.Request) (int, any, error) {
		ts, err := s.Templates(ctx, v)
		return http.StatusOK, map[string]any{"data": ts}, err
	}))
	m.HandleFunc("GET /api/template-maps", s.api(func(ctx context.Context, v viewer, r *http.Request) (int, any, error) {
		ms, err := s.TemplateMaps(ctx, v)
		return http.StatusOK, map[string]any{"data": ms}, err
	}))
	m.HandleFunc("POST /api/template-maps", s.api(func(ctx context.Context, v viewer, r *http.Request) (int, any, error) {
		var in TemplateMapInput
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		tm, err := s.SaveTemplateMap(ctx, v, in)
		return http.StatusOK, tm, err
	}))
	m.HandleFunc("GET /api/send-options", s.api(func(ctx context.Context, v viewer, r *http.Request) (int, any, error) {
		o, err := s.SendOptionsFor(ctx, v, matterOf(v, r))
		return http.StatusOK, o, err
	}))
	m.HandleFunc("GET /api/signable-files", s.api(func(ctx context.Context, v viewer, r *http.Request) (int, any, error) {
		fs, err := s.SignableFiles(ctx, v, matterOf(v, r))
		return http.StatusOK, map[string]any{"data": fs}, err
	}))
	m.HandleFunc("GET /api/layouts/{file_id}", s.api(func(ctx context.Context, v viewer, r *http.Request) (int, any, error) {
		l, err := s.GetLayout(ctx, v, r.PathValue("file_id"))
		return http.StatusOK, l, err
	}))
	m.HandleFunc("PUT /api/layouts/{file_id}", s.api(func(ctx context.Context, v viewer, r *http.Request) (int, any, error) {
		var in Layout
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		l, err := s.SaveLayout(ctx, v, r.PathValue("file_id"), in)
		return http.StatusOK, l, err
	}))
	m.HandleFunc("GET /api/requests", s.api(func(ctx context.Context, v viewer, r *http.Request) (int, any, error) {
		gs, err := s.Requests(ctx, v, r.URL.Query().Get("matter_id"), r.URL.Query().Get("status"))
		return http.StatusOK, map[string]any{"data": gs}, err
	}))
	m.HandleFunc("POST /api/requests", s.api(func(ctx context.Context, v viewer, r *http.Request) (int, any, error) {
		body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+one))
		if err != nil {
			return zero, nil, err
		}
		if len(body) > maxBody {
			return zero, nil, fail(http.StatusRequestEntityTooLarge, "body_too_large", "The request body is too large.")
		}
		var in SendInput
		if err := decodeBody(body, &in); err != nil {
			return zero, nil, err
		}
		if in.MatterID == "" {
			in.MatterID = v.Matter()
		}
		key := r.Header.Get("Idempotency-Key")
		if key == "" {
			g, err := s.SendRequest(ctx, v.actor(), in)
			return http.StatusCreated, g, err
		}
		if !v.canEdit() {
			return zero, nil, errForbidden
		}
		digest := sha256.Sum256([]byte(key))
		fingerprint := sha256.Sum256(append([]byte(in.MatterID+"\x00"), body...))
		requestKey := apiRequestKey{
			userID:      v.UserID,
			digest:      hex.EncodeToString(digest[:]),
			fingerprint: hex.EncodeToString(fingerprint[:]),
		}

		in.requestKey = &requestKey
		g, err := s.sendKeyedRequest(ctx, v.actor(), in)
		return http.StatusCreated, g, err
	}))
	m.HandleFunc("GET /api/requests/{id}", s.api(func(ctx context.Context, v viewer, r *http.Request) (int, any, error) {
		if !v.staff() {
			return 0, nil, errNotFound
		}
		g, err := s.GetRequest(ctx, v.actor(), r.PathValue("id"))
		return http.StatusOK, g, err
	}))
	m.HandleFunc("POST /api/requests/{id}/void", s.api(func(ctx context.Context, v viewer, r *http.Request) (int, any, error) {
		var req struct {
			Reason string `json:"reason"`
		}
		if err := decode(r, &req); err != nil {
			return 0, nil, err
		}
		g, err := s.VoidRequest(ctx, v.actor(), r.PathValue("id"), req.Reason)
		return http.StatusOK, g, err
	}))
	m.HandleFunc("POST /api/requests/{id}/signers/{signer_id}/resend", s.api(func(ctx context.Context, v viewer, r *http.Request) (int, any, error) {
		g, err := s.ResendSigner(ctx, v.actor(), r.PathValue("id"), r.PathValue("signer_id"))
		return http.StatusOK, g, err
	}))
}

// requestDB lets a file send use the key transaction for every database read.
type requestDB interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func lockRequestKey(ctx context.Context, tx *sql.Tx, key apiRequestKey) error {
	_, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, advisoryLockKey(key.userID, key.digest))
	return err
}

// lockSendConnection reserves a connection for work that commits in stages.
// Session locks must be released before returning the connection to the pool.
func (s *Server) lockSendConnection(ctx context.Context, lock int64) (*sql.Conn, func(), error) {
	conn, err := s.c.DB.Conn(ctx)
	if err != nil {
		return nil, nil, err
	}
	discard := func() { _ = conn.Raw(func(any) error { return driver.ErrBadConn }) }
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, lock); err != nil {
		discard()
		_ = conn.Close()
		return nil, nil, err
	}
	release := sync.OnceFunc(func() {
		unlock, cancel := context.WithTimeout(context.WithoutCancel(ctx), sendCleanupCallLimit)
		defer cancel()
		var released bool
		if err := conn.QueryRowContext(unlock, `SELECT pg_advisory_unlock($1)`, lock).Scan(&released); err != nil || !released {
			discard()
		}
		_ = conn.Close()
	})
	return conn, release, nil
}

func (s *Server) sendKeyedRequest(ctx context.Context, a actor, in SendInput) (Request, error) {
	key := *in.requestKey
	if in.FileID != "" {
		// Keep the lock through conversion and key insertion, including when the caller disconnects.
		prepare, cancel := requestSendContext(ctx)
		defer cancel()
		conn, release, err := s.lockSendConnection(prepare, advisoryLockKey(key.userID, key.digest))
		if err != nil {
			return Request{}, err
		}
		defer release()
		g, found, err := s.lookupRequestKey(prepare, conn, a, key)
		if err != nil {
			return Request{}, err
		}
		if found {
			release()
			return s.recoverRequestReplay(ctx, a, g)
		}
		return s.sendRequest(prepare, a, in, conn, release)
	}

	// Templates have no conversion side effect. They can prepare in parallel and
	// contend at the key insert, which also takes the lock used by file sends.
	g, found, err := s.replayRequest(ctx, s.c.DB, a, key)
	if found || err != nil {
		return g, err
	}
	g, err = s.SendRequest(ctx, a, in)
	if !errors.Is(err, errKeyTaken) {
		return g, err
	}
	g, found, err = s.replayRequest(ctx, s.c.DB, a, key)
	if !found && err == nil {
		err = fail(http.StatusConflict, "request_in_progress", "Another call with this key just finished. Send the call again.")
	}
	return g, err
}

func (s *Server) replayRequest(ctx context.Context, db requestDB, a actor, key apiRequestKey) (Request, bool, error) {
	g, found, err := s.lookupRequestKey(ctx, db, a, key)
	if !found || err != nil {
		return g, found, err
	}
	g, err = s.recoverRequestReplay(ctx, a, g)
	return g, true, err
}

func (s *Server) lookupRequestKey(ctx context.Context, db requestDB, a actor, key apiRequestKey) (Request, bool, error) {
	var fingerprint, id string
	err := db.QueryRowContext(ctx, `SELECT fingerprint, request_id FROM api_request_keys
		WHERE user_id = $1 AND key_sha256 = $2`, key.userID, key.digest).Scan(&fingerprint, &id)
	if errors.Is(err, errNoRows) {
		return Request{}, false, nil
	}
	if err != nil {
		return Request{}, false, err
	}
	if fingerprint != key.fingerprint {
		return Request{}, true, fail(http.StatusUnprocessableEntity, "idempotency_key_reused",
			"This Idempotency-Key was already used with a different request body or matter. Use a new key.")
	}
	g, err := s.getRequest(ctx, db, a, id)
	return g, true, err
}

// advisoryLockKey computes a 64-bit hash for pg_advisory_xact_lock from user id and key digest.
func advisoryLockKey(userID, digest string) int64 {
	h := fnv.New64a()
	h.Write([]byte(userID))
	h.Write([]byte{byte(zero)})
	h.Write([]byte(digest))
	return int64(h.Sum64())
}

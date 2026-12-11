-- The signing-request API's one-time keys (PRD 11.5). A client may send an
-- Idempotency-Key header with POST /api/requests; the same key and body answer with the
-- request the first call made instead of sending the document again. The screen's keys
-- in form_sends are unchanged.

CREATE TABLE api_request_keys (
  user_id TEXT NOT NULL,
  idempotency_key TEXT NOT NULL,
  fingerprint TEXT NOT NULL,
  request_id TEXT REFERENCES document_requests (id) ON DELETE SET NULL,
  created_at TIMESTAMPTZ NOT NULL,
  PRIMARY KEY (user_id, idempotency_key)
);

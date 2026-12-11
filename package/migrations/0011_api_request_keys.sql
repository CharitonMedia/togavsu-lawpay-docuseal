-- The signing-request API's one-time keys (PRD 11.5). POST /api/requests links the
-- caller's hashed Idempotency-Key when it creates the request. A retry with the same
-- key and body returns that request in its current state.

CREATE TABLE api_request_keys (
  user_id TEXT NOT NULL,
  key_sha256 TEXT NOT NULL,
  fingerprint TEXT NOT NULL,
  request_id TEXT NOT NULL REFERENCES document_requests (id) ON DELETE RESTRICT,
  created_at TIMESTAMPTZ NOT NULL,
  PRIMARY KEY (user_id, key_sha256)
);

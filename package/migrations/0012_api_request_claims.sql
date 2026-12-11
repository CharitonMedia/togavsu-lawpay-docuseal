-- Claim a retry key before preparing the signing request. Existing keys already
-- have a request and the view presents them as ready without rewriting their rows.

CREATE TABLE api_request_claims (
  user_id TEXT NOT NULL,
  key_sha256 TEXT NOT NULL,
  fingerprint TEXT NOT NULL,
  state TEXT NOT NULL,
  request_id TEXT REFERENCES document_requests (id) ON DELETE RESTRICT,
  claim_owner TEXT,
  claim_id TEXT,
  converted_document_id TEXT,
  created_at TIMESTAMPTZ NOT NULL,
  updated_at TIMESTAMPTZ NOT NULL,
  PRIMARY KEY (user_id, key_sha256),
  CHECK (
    (state = 'preparing' AND request_id IS NULL AND claim_owner IS NOT NULL AND claim_id IS NOT NULL) OR
    (state = 'ready' AND request_id IS NOT NULL AND claim_owner IS NULL AND claim_id IS NULL)
  )
);

CREATE VIEW api_request_key_states AS
  SELECT user_id, key_sha256, fingerprint, state, request_id, claim_owner, claim_id,
    converted_document_id, created_at, updated_at
  FROM api_request_claims
  UNION ALL
  SELECT user_id, key_sha256, fingerprint, 'ready'::TEXT, request_id, NULL::TEXT, NULL::TEXT,
    NULL::TEXT, created_at, created_at
  FROM api_request_keys;

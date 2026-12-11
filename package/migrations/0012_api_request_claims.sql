-- Claim a retry key while preparing a signing request. Once the request commits,
-- its link in api_request_keys is the durable record of the key.

CREATE TABLE api_request_claims (
  user_id TEXT NOT NULL,
  key_sha256 TEXT NOT NULL,
  fingerprint TEXT NOT NULL,
  claim_owner TEXT NOT NULL,
  claim_id TEXT NOT NULL,
  converted_document_id TEXT,
  reclaimable BOOLEAN NOT NULL DEFAULT false,
  created_at TIMESTAMPTZ NOT NULL,
  updated_at TIMESTAMPTZ NOT NULL,
  PRIMARY KEY (user_id, key_sha256)
);

-- Keep a terminal error if the update to the request itself fails.
CREATE TABLE document_request_failures (
  request_id TEXT PRIMARY KEY REFERENCES document_requests (id) ON DELETE RESTRICT,
  reason TEXT NOT NULL,
  clear_submission BOOLEAN NOT NULL
);

-- A request ID is also its dispatch attempt and identifies the first DocuSeal submitter.
ALTER TABLE document_requests ADD COLUMN dispatch_unconfirmed BOOLEAN NOT NULL DEFAULT false;
-- Keep the viewer's context sealed so recovery can publish with the same principal.
ALTER TABLE document_requests ADD COLUMN sender_context_sealed TEXT;

ALTER TABLE contract_requests ADD COLUMN document_request_id TEXT;
ALTER TABLE contract_requests ADD CONSTRAINT contract_requests_document_request_fk
  FOREIGN KEY (document_request_id) REFERENCES document_requests (id) ON DELETE RESTRICT;

CREATE TABLE document_request_dispatches (
  request_id TEXT PRIMARY KEY REFERENCES document_requests (id) ON DELETE RESTRICT,
  started BOOLEAN NOT NULL DEFAULT false,
  docuseal_base_url TEXT NOT NULL,
  sent_at TIMESTAMPTZ NOT NULL,
  expires_at TIMESTAMPTZ,
  reminder_every INTEGER NOT NULL,
  reminder_max INTEGER NOT NULL,
  lookup_reason TEXT NOT NULL DEFAULT '',
  archive_reason TEXT NOT NULL DEFAULT '',
  submission_id TEXT NOT NULL DEFAULT '',
  portal_upload_id TEXT NOT NULL DEFAULT '',
  sent_outcome JSONB
);

-- Record the invitation with the signer transition and reminder schedule.
CREATE TABLE signer_invitations (
  signer_id TEXT PRIMARY KEY REFERENCES signers (id) ON DELETE RESTRICT,
  request_id TEXT NOT NULL REFERENCES document_requests (id) ON DELETE RESTRICT,
  use_sender BOOLEAN NOT NULL
);
CREATE INDEX signer_invitations_request ON signer_invitations (request_id);
CREATE INDEX signers_next_order ON signers (request_id, sign_order) WHERE status IN ('waiting', 'sent');

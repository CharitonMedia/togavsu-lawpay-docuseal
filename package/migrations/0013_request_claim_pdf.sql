-- A cleanup may trash a PDF only while its original version and placement match.
ALTER TABLE api_request_claims ADD COLUMN converted_document_version_id TEXT;
ALTER TABLE api_request_claims ADD COLUMN converted_document_matter_id TEXT;
ALTER TABLE api_request_claims ADD COLUMN converted_document_contact_id TEXT;
ALTER TABLE api_request_claims ADD COLUMN converted_document_folder_id TEXT;
ALTER TABLE api_request_claims ADD COLUMN converted_document_attempt_id TEXT;

-- Failed cleanup belongs to the conversion, even after the retry key changes hands.
CREATE TABLE request_pdf_cleanups (
  attempt_id TEXT PRIMARY KEY,
  document_id TEXT NOT NULL,
  version_id TEXT NOT NULL,
  matter_id TEXT NOT NULL,
  contact_id TEXT NOT NULL,
  folder_id TEXT NOT NULL
);

-- Older dispatches may have used a viewer context. Clear it on upgrade.
ALTER TABLE document_requests DROP COLUMN IF EXISTS sender_context_sealed;
-- Keep a recoverable dispatch distinct from a final error using the existing states.
ALTER TABLE document_requests ADD COLUMN dispatch_pending BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE document_requests ADD COLUMN share_executed_with_client BOOLEAN NOT NULL DEFAULT false;
-- A publication retry must send the same upload ID to Core.
ALTER TABLE document_requests ADD COLUMN executed_upload_id TEXT;
ALTER TABLE document_requests ADD COLUMN audit_upload_id TEXT;

-- A NULL marker belongs to the earlier schema. Started rows from that
-- schema may already have made their POST.
ALTER TABLE document_request_dispatches ADD COLUMN create_attempted BOOLEAN;
-- Source references and signing options only. Read the source and recipients
-- from Core under a fresh viewer context when a create needs to resume.
ALTER TABLE document_request_dispatches ADD COLUMN create_options JSONB;

ALTER TABLE document_requests ADD COLUMN sent_event_pending BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE document_requests ADD COLUMN docuseal_base_url TEXT;
ALTER TABLE document_requests ADD COLUMN void_submission_id TEXT;
CREATE INDEX document_requests_voiding ON document_requests (id) WHERE state = 'voiding';

CREATE INDEX document_requests_contract_key ON document_requests (consumer_module, consumer_request_id)
  WHERE consumer_module <> '';

-- Core scopes mail retry keys to the caller and matches the message body.
-- Existing invitations inherit the caller from use_sender.
ALTER TABLE signer_invitations ADD COLUMN mail_attempt_by TEXT;
ALTER TABLE signer_invitations ADD COLUMN mail_via_portal BOOLEAN;

-- Drain old senders before upgrading. Rows without recorded intent are kept
-- for reconciliation if their external artifacts cannot be verified.
ALTER TABLE document_requests ADD COLUMN send_lease_until TIMESTAMPTZ DEFAULT NULL;
ALTER TABLE document_requests ADD COLUMN send_cleanup_pending BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE document_requests ADD COLUMN send_docuseal_base TEXT DEFAULT NULL;
ALTER TABLE document_requests ADD COLUMN send_docuseal_key_sealed TEXT DEFAULT NULL;
ALTER TABLE document_requests ADD COLUMN send_create_pending BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE document_requests ADD COLUMN send_archive_id TEXT DEFAULT NULL;
ALTER TABLE document_requests ADD COLUMN send_portal_upload_id TEXT DEFAULT NULL;

-- Distinguish a failed document send from the existing fee agreement signing errors.
ALTER TABLE exceptions ADD COLUMN portal_copy_issue BOOLEAN NOT NULL DEFAULT false;

-- Publication is replayable by upload ID. Conversion recovery follows Core's
-- conversion link from the published input, and cleanup uses that same ID.
CREATE TABLE request_conversion_uploads (
  identity TEXT PRIMARY KEY,
  upload_id TEXT NOT NULL,
  input_file_id TEXT NOT NULL DEFAULT '',
  pdf_file_id TEXT NOT NULL DEFAULT '',
  pdf_version_id TEXT NOT NULL DEFAULT '',
  started_at TIMESTAMPTZ
);

ALTER TABLE signers ADD COLUMN initial_delivery_pending BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE reminder_schedule ADD COLUMN delivery_pending_at TIMESTAMPTZ DEFAULT NULL;

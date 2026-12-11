-- Drain old senders before upgrading. Rows without a lease can then be recovered
-- after a grace period from their last update.
ALTER TABLE document_requests ADD COLUMN send_lease_until TIMESTAMPTZ DEFAULT NULL;
ALTER TABLE document_requests ADD COLUMN send_tagged BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE document_requests ADD COLUMN send_share_uncertain BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE document_requests ADD COLUMN send_cleanup_pending BOOLEAN NOT NULL DEFAULT false;

-- Distinguish a failed document send from the existing fee agreement signing errors.
ALTER TABLE exceptions ADD COLUMN portal_copy_issue BOOLEAN NOT NULL DEFAULT false;

-- Core can replay publication of a staged upload by its ID.
CREATE TABLE request_conversion_uploads (
  identity TEXT PRIMARY KEY,
  upload_id TEXT NOT NULL,
  pdf_file_id TEXT NOT NULL DEFAULT '',
  pdf_version_id TEXT NOT NULL DEFAULT '',
  started_at TIMESTAMPTZ
);

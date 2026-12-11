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

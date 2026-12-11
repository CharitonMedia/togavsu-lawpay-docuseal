-- A cleanup may trash a PDF only while its original version and placement match.
ALTER TABLE api_request_claims ADD COLUMN converted_document_version_id TEXT;
ALTER TABLE api_request_claims ADD COLUMN converted_document_matter_id TEXT;
ALTER TABLE api_request_claims ADD COLUMN converted_document_contact_id TEXT;
ALTER TABLE api_request_claims ADD COLUMN converted_document_folder_id TEXT;

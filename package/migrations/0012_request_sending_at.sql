-- Track when a request entered sending state so a stuck send can be detected on retry.
ALTER TABLE document_requests ADD COLUMN sending_at TIMESTAMPTZ DEFAULT NULL;

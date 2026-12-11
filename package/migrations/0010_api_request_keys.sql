-- The signing-request API's one-time keys (PRD 11.5). A client may send an
-- Idempotency-Key header with POST /api/requests; the same key and body answer with the
-- request the first call made instead of sending the document again. The screen's keys
-- keep their rows, and the body hash is null for them.

ALTER TABLE form_sends ADD COLUMN body_sha256 TEXT;

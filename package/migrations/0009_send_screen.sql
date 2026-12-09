-- The send screen's one-time keys (PRD 11.5). Each send form carries a key the server
-- made when it drew the form, so a second press of Send, or a reload of the posted form,
-- answers with the request the first press made instead of sending the document again.

CREATE TABLE form_sends (
  idempotency_key TEXT PRIMARY KEY,
  user_id TEXT NOT NULL,
  request_id TEXT REFERENCES document_requests (id) ON DELETE RESTRICT,
  created_at TIMESTAMPTZ NOT NULL
);

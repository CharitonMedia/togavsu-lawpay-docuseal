-- Signing any document (PRD section 11). A document request sends any matter file, or a
-- mapped DocuSeal template, to one or several signers. The fee agreement's signings table
-- is unchanged; the all_requests and request_signers views show both kinds as requests
-- with signers, a fee agreement as two (client and firm). Contact and user details are
-- read from the core at send time and never stored here, except the one saved mobile
-- number a sender picks for a signer's texts (signers.text_to_e164).

CREATE TABLE document_requests (
  id TEXT PRIMARY KEY,
  matter_id TEXT NOT NULL REFERENCES core.matters (id) ON DELETE RESTRICT,
  state TEXT NOT NULL CHECK (state IN ('sending', 'sent', 'processing_post_execution', 'executed', 'declined', 'expired',
    'voiding', 'voided', 'error')),
  prior_state TEXT,
  title TEXT NOT NULL CHECK (length(title) BETWEEN 1 AND 200),
  -- The matter file sent for signature (NULL for a template).
  file_id TEXT REFERENCES core.files (id) ON DELETE RESTRICT,
  file_version_id TEXT NOT NULL DEFAULT '',
  source TEXT NOT NULL CHECK (source IN ('template', 'pdf', 'tags')),
  docuseal_template_id BIGINT,
  order_mode TEXT NOT NULL CHECK (order_mode IN ('in_order', 'all_at_once')),
  message_subject TEXT NOT NULL DEFAULT '',
  message_body TEXT NOT NULL DEFAULT '',
  sent_by TEXT NOT NULL DEFAULT '',
  docuseal_submission_id TEXT UNIQUE,
  audit_url TEXT NOT NULL DEFAULT '',
  sent_at TIMESTAMPTZ,
  executed_at TIMESTAMPTZ,
  declined_at TIMESTAMPTZ,
  expires_at TIMESTAMPTZ,
  expired_at TIMESTAMPTZ,
  voided_at TIMESTAMPTZ,
  -- The shared unsigned copy the portal's Sign tab shows, when a signer signs there.
  sent_file_id TEXT REFERENCES core.files (id) ON DELETE RESTRICT,
  executed_file_id TEXT REFERENCES core.files (id) ON DELETE RESTRICT,
  audit_file_id TEXT REFERENCES core.files (id) ON DELETE RESTRICT,
  void_reason TEXT NOT NULL DEFAULT '',
  last_error TEXT NOT NULL DEFAULT '',
  link_error TEXT NOT NULL DEFAULT '',
  pdf_attempts INTEGER NOT NULL DEFAULT 0,
  -- The module's own reminders: every reminder_every days, at most reminder_max.
  reminder_every INTEGER NOT NULL DEFAULT 0 CHECK (reminder_every >= 0),
  reminder_max INTEGER NOT NULL DEFAULT 0 CHECK (reminder_max >= 0),
  -- The module that created the request through signature.request.v1, and its request id.
  consumer_module TEXT NOT NULL DEFAULT '',
  consumer_request_id TEXT NOT NULL DEFAULT '',
  last_action_by TEXT NOT NULL DEFAULT '',
  created_at TIMESTAMPTZ NOT NULL,
  updated_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX document_requests_matter ON document_requests (matter_id, state);
CREATE INDEX document_requests_file ON document_requests (file_id);

-- The signers of a document request, one row each.
CREATE TABLE signers (
  id TEXT PRIMARY KEY,
  request_id TEXT NOT NULL REFERENCES document_requests (id) ON DELETE RESTRICT,
  position INTEGER NOT NULL CHECK (position >= 1),
  role_label TEXT NOT NULL CHECK (length(role_label) BETWEEN 1 AND 100),
  role_kind TEXT NOT NULL CHECK (role_kind IN ('client', 'other', 'firm')),
  contact_id TEXT REFERENCES core.contacts (id) ON DELETE RESTRICT,
  user_id TEXT REFERENCES core.users (id) ON DELETE RESTRICT,
  deliver_by TEXT[] NOT NULL CHECK (cardinality(deliver_by) >= 1 AND deliver_by <@ ARRAY['email', 'text', 'portal']::TEXT[]),
  sign_order INTEGER NOT NULL CHECK (sign_order >= 1),
  status TEXT NOT NULL CHECK (status IN ('waiting', 'sent', 'signed', 'declined', 'stopped')),
  docuseal_submitter_id TEXT NOT NULL DEFAULT '',
  docuseal_role TEXT NOT NULL DEFAULT '',
  -- The signer's DocuSeal signing link, sealed (signinglink.go); never kept in the clear.
  signing_link_sealed TEXT NOT NULL DEFAULT '',
  sent_at TIMESTAMPTZ,
  signed_at TIMESTAMPTZ,
  declined_at TIMESTAMPTZ,
  -- What the sender sees about the last delivery: a refused text, a failed email.
  delivery_note TEXT NOT NULL DEFAULT '',
  -- The mobile number the sender picked for texts, one of the contact's saved numbers;
  -- '' texts the contact's primary number. Sent as sms.send.v1 to_e164.
  text_to_e164 TEXT NOT NULL DEFAULT '' CHECK (text_to_e164 = '' OR text_to_e164 ~ '^\+[1-9][0-9]{6,14}$'),
  CHECK ((contact_id IS NULL) <> (user_id IS NULL)),
  CHECK ((role_kind = 'firm') = (user_id IS NOT NULL)),
  UNIQUE (request_id, position)
);
CREATE INDEX signers_submitter ON signers (docuseal_submitter_id);

-- Every link, reminder and resend the module sent or tried, per signer and channel.
CREATE TABLE signer_deliveries (
  id TEXT PRIMARY KEY,
  signer_id TEXT NOT NULL REFERENCES signers (id) ON DELETE RESTRICT,
  request_id TEXT NOT NULL REFERENCES document_requests (id) ON DELETE RESTRICT,
  channel TEXT NOT NULL CHECK (channel IN ('email', 'text', 'portal')),
  purpose TEXT NOT NULL CHECK (purpose IN ('link', 'reminder', 'resend')),
  status TEXT NOT NULL CHECK (status IN ('sent', 'failed', 'refused')),
  code TEXT NOT NULL DEFAULT '',
  detail TEXT NOT NULL DEFAULT '',
  at TIMESTAMPTZ NOT NULL
);
CREATE INDEX signer_deliveries_signer ON signer_deliveries (signer_id, at);

-- The module's own reminders, per signer.
CREATE TABLE reminder_schedule (
  signer_id TEXT PRIMARY KEY REFERENCES signers (id) ON DELETE RESTRICT,
  request_id TEXT NOT NULL REFERENCES document_requests (id) ON DELETE RESTRICT,
  every_days INTEGER NOT NULL CHECK (every_days >= 1),
  max_count INTEGER NOT NULL CHECK (max_count >= 1),
  sent_count INTEGER NOT NULL DEFAULT 0,
  next_at TIMESTAMPTZ NOT NULL,
  stopped_at TIMESTAMPTZ,
  stop_reason TEXT NOT NULL DEFAULT ''
);
CREATE INDEX reminder_schedule_due ON reminder_schedule (next_at) WHERE stopped_at IS NULL;

-- A DocuSeal template mapped for use in Togavsu.
CREATE TABLE template_maps (
  id TEXT PRIMARY KEY,
  docuseal_template_id BIGINT NOT NULL UNIQUE,
  name TEXT NOT NULL CHECK (length(name) BETWEEN 1 AND 200),
  practice_area_ids TEXT[] NOT NULL DEFAULT '{}',
  -- [{"role": "<DocuSeal role>", "signer_type": "client" | "other" | "firm"}]
  role_map JSONB NOT NULL,
  -- [{"field": "<DocuSeal field>", "token": "<documents token>"}]
  field_map JSONB NOT NULL,
  active BOOLEAN NOT NULL DEFAULT true,
  updated_by TEXT NOT NULL DEFAULT '',
  created_at TIMESTAMPTZ NOT NULL,
  updated_at TIMESTAMPTZ NOT NULL
);

-- Field placements saved on a file, reused for its later versions.
CREATE TABLE field_layouts (
  file_id TEXT PRIMARY KEY REFERENCES core.files (id) ON DELETE RESTRICT,
  version_id TEXT NOT NULL DEFAULT '',
  -- [{"key": "s1", "role": "Client", "color": "#2f6fdf"}]
  signers JSONB NOT NULL,
  -- [{"signer": "s1", "type": "signature", "required": true, "page": 1, "x": 0.1, "y": 0.8, "w": 0.3, "h": 0.05}]
  fields JSONB NOT NULL,
  saved_by TEXT NOT NULL DEFAULT '',
  created_at TIMESTAMPTZ NOT NULL,
  updated_at TIMESTAMPTZ NOT NULL
);

-- signature.request.v1 idempotency: the same consumer request id gets the same answer.
CREATE TABLE contract_requests (
  consumer TEXT NOT NULL,
  operation TEXT NOT NULL,
  request_id TEXT NOT NULL,
  response JSONB NOT NULL,
  created_at TIMESTAMPTZ NOT NULL,
  PRIMARY KEY (consumer, operation, request_id)
);

-- signature.request.v1 events, written once and pushed until the core takes them.
CREATE TABLE contract_outbox (
  event_id TEXT PRIMARY KEY,
  dedupe_key TEXT NOT NULL UNIQUE,
  request_id TEXT NOT NULL REFERENCES document_requests (id) ON DELETE RESTRICT,
  body JSONB NOT NULL,
  attempts INTEGER NOT NULL DEFAULT 0,
  last_error TEXT NOT NULL DEFAULT '',
  pushed_at TIMESTAMPTZ,
  created_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX contract_outbox_unpushed ON contract_outbox (created_at) WHERE pushed_at IS NULL;

-- Every request of both kinds. A fee agreement reads as a request titled Fee agreement,
-- signed in order, with its signed PDF as the executed file.
CREATE VIEW all_requests AS
  SELECT d.id, 'document' AS kind, d.title, d.matter_id, d.file_id, NULL::TEXT AS fee_agreement_id, d.source, d.docuseal_template_id,
    d.order_mode, d.state, d.sent_at, d.expires_at, d.executed_at, d.executed_file_id, d.audit_file_id, d.sent_file_id, d.void_reason,
    d.last_error, d.sent_by, d.docuseal_submission_id, d.message_subject, d.message_body, d.consumer_module, d.reminder_every,
    d.reminder_max, d.created_at
  FROM document_requests d
  UNION ALL
  SELECT g.id, 'fee_agreement', 'Fee agreement', g.matter_id, NULL::TEXT, g.fee_agreement_id, 'template', NULL::BIGINT,
    'in_order', g.state, g.sent_at, g.expires_at, g.executed_at, g.signed_file_id, NULL::TEXT, g.sent_file_id, g.void_reason,
    g.last_error, g.last_action_by, g.docuseal_submission_id, '', '', '', 0, 0, g.created_at
  FROM signings g;

-- Every signer of every request: a document request's rows, and a fee agreement's client
-- and firm made from its signings row.
CREATE VIEW request_signers AS
  SELECT s.request_id, s.id AS signer_id, s.position, s.role_label, s.role_kind, s.contact_id, s.user_id, s.deliver_by,
    s.sign_order, s.status, s.docuseal_submitter_id, s.sent_at, s.signed_at, s.declined_at, s.delivery_note
  FROM signers s
  UNION ALL
  SELECT g.id, g.id || ':client', 1, 'Client', 'client', g.client_contact_id, NULL::TEXT, ARRAY['portal', 'email']::TEXT[], 1,
    CASE
      WHEN g.client_signed_at IS NOT NULL THEN 'signed'
      WHEN g.state = 'declined' THEN 'declined'
      WHEN g.state = 'sent' THEN 'sent'
      WHEN g.state = 'sending' THEN 'waiting'
      ELSE 'stopped'
    END,
    g.client_submitter_id, g.sent_at, g.client_signed_at, g.declined_at, g.invite_error
  FROM signings g
  UNION ALL
  SELECT g.id, g.id || ':firm', 2, 'Firm', 'firm', NULL::TEXT, NULL::TEXT, ARRAY['email']::TEXT[], 2,
    CASE
      WHEN g.countersigned_at IS NOT NULL THEN 'signed'
      WHEN g.state = 'client_signed' THEN 'sent'
      WHEN g.state IN ('sending', 'sent') THEN 'waiting'
      ELSE 'stopped'
    END,
    g.firm_submitter_id, g.client_signed_at, g.countersigned_at, NULL::TIMESTAMPTZ, ''
  FROM signings g;

-- The client portal's view (client-portal SPEC section 7). A fee agreement's row is the
-- row it always was; a document request adds one row per signer who is a contact with
-- the portal ticked, once that signer's turn has come.
DROP VIEW IF EXISTS signature_requests;
CREATE VIEW signature_requests AS
  SELECT g.sent_file_id AS file_id, g.id AS signing_request_id, g.matter_id, g.client_contact_id AS signer_contact_id,
    CASE g.state
      WHEN 'sent' THEN 'awaiting_client'
      WHEN 'client_signed' THEN 'client_signed'
      WHEN 'processing_post_execution' THEN 'completed'
      WHEN 'executed' THEN 'completed'
      WHEN 'declined' THEN 'declined'
      WHEN 'expired' THEN 'expired'
      ELSE 'void'
    END AS status,
    extract(epoch FROM g.sent_at)::BIGINT AS sent_at,
    extract(epoch FROM g.expires_at)::BIGINT AS expires_at
  FROM signings g
  WHERE g.sent_file_id IS NOT NULL AND g.state NOT IN ('sending', 'error')
  UNION ALL
  SELECT d.sent_file_id, d.id, d.matter_id, s.contact_id,
    CASE
      WHEN d.state IN ('processing_post_execution', 'executed') THEN 'completed'
      WHEN d.state = 'declined' THEN 'declined'
      WHEN d.state = 'expired' THEN 'expired'
      WHEN d.state IN ('voiding', 'voided') THEN 'void'
      WHEN s.status = 'signed' THEN 'client_signed'
      ELSE 'awaiting_client'
    END,
    extract(epoch FROM COALESCE(s.sent_at, d.sent_at))::BIGINT,
    extract(epoch FROM d.expires_at)::BIGINT
  FROM document_requests d
  JOIN signers s ON s.request_id = d.id
  WHERE d.sent_file_id IS NOT NULL AND d.state NOT IN ('sending', 'error') AND s.contact_id IS NOT NULL
    AND 'portal' = ANY (s.deliver_by) AND s.status <> 'waiting';

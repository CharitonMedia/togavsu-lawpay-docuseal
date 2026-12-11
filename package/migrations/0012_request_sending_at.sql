-- Track when a request entered sending state so a stuck send can be detected on retry.
ALTER TABLE document_requests ADD COLUMN sending_at TIMESTAMPTZ DEFAULT NULL;

-- Expose sending_at in the all_requests view so request lists and detail reads work.
DROP VIEW IF EXISTS all_requests;
CREATE VIEW all_requests AS
  SELECT d.id, 'document' AS kind, d.title, d.matter_id, d.file_id, NULL::TEXT AS fee_agreement_id, d.source, d.docuseal_template_id,
    d.order_mode, d.state, d.sent_at, d.expires_at, d.executed_at, d.executed_file_id, d.audit_file_id, d.sent_file_id, d.void_reason,
    d.last_error, d.sent_by, d.docuseal_submission_id, d.message_subject, d.message_body, d.consumer_module, d.reminder_every,
    d.reminder_max, d.created_at, d.sending_at
  FROM document_requests d
  UNION ALL
  SELECT g.id, 'fee_agreement', 'Fee agreement', g.matter_id, NULL::TEXT, g.fee_agreement_id, 'template', NULL::BIGINT,
    'in_order', g.state, g.sent_at, g.expires_at, g.executed_at, g.signed_file_id, NULL::TEXT, g.sent_file_id, g.void_reason,
    g.last_error, g.last_action_by, g.docuseal_submission_id, '', '', '', 0, 0, g.created_at, NULL::TIMESTAMPTZ
  FROM signings g;

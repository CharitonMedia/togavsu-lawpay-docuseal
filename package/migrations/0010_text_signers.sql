-- A signer whose link goes by text signs in the client portal too. The text carries the
-- core's portal signing page (CORE-42 kind signature), which needs the portal sign-in,
-- reads this view and opens the Sign tab. So a document request's row is now made for
-- each signer who is a client party on the matter (the only contacts the core lets into
-- the portal for it) with the portal or text ticked, once that signer's turn has come.
-- The columns and the fee agreement rows don't change.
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
    AND s.role_kind = 'client' AND s.deliver_by && ARRAY['portal', 'text']::TEXT[] AND s.status <> 'waiting';

-- Before this upgrade a text carried the DocuSeal link and its signer needed no portal
-- access. A signer still waiting to sign with a text ticked when this runs is marked: a
-- reminder runs as the module, which may not read client access, so for a marked signer
-- it sends no text and its email carries the DocuSeal link as before. A staff resend
-- reads access and clears the mark once access is good. A migration writes no rows, so
-- the mark is a column filled from each signer's own row; signers added later get false.
ALTER TABLE signers ADD COLUMN text_before_portal BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE signers ALTER COLUMN text_before_portal TYPE BOOLEAN
  USING (status IN ('waiting', 'sent') AND deliver_by && ARRAY['text']::TEXT[]);

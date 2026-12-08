-- The core keeps fee agreements in its billing records and does not write the
-- core.fee_agreements table, so no fee agreement id is ever there and the keys 0004 adds
-- refuse every draft. Hold them back until the core writes that table, as it does for
-- invoices and payments; the ids stay checked by the core API on every call.
ALTER TABLE agreement_details DROP CONSTRAINT IF EXISTS agreement_details_fee_agreement_id_fkey;
ALTER TABLE signings DROP CONSTRAINT IF EXISTS signings_fee_agreement_id_fkey

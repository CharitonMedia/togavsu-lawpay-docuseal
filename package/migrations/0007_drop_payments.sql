-- LawPay moved into the core (Administrative > Payments) and refunds and payment fixes
-- happen in the LawPay dashboard, so this module no longer touches payments. Drop the
-- payment records and the two payment views; the DocuSeal records stay as they are.

-- The views the client portal read for Pay and Make a deposit, and what they read.
DROP VIEW IF EXISTS invoice_payability;
DROP VIEW IF EXISTS matter_payability;
DROP TABLE IF EXISTS payable_invoices;
DROP TABLE IF EXISTS matter_deposits;
DROP TABLE IF EXISTS module_state;

-- Signing exceptions stay. Their links to LawPay charges and refunds go, which also drops
-- the one-open index built on them; a narrower one takes its place for the signing kinds.
-- Rows of the payment kinds stay as history and the module never reads them.
ALTER TABLE exceptions DROP COLUMN IF EXISTS charge_id;
ALTER TABLE exceptions DROP COLUMN IF EXISTS refund_id;
DROP INDEX IF EXISTS exceptions_one_open;
CREATE UNIQUE INDEX exceptions_one_open_signing ON exceptions (kind, COALESCE(signing_id, ''), transaction_id)
  WHERE status = 'open' AND kind IN ('signed_pdf_failed', 'docuseal_orphan', 'signing_error');

-- The LawPay records, children first; nothing else points at them once the exception
-- columns are gone.
DROP TABLE IF EXISTS lawpay_webhook_receipts;
DROP TABLE IF EXISTS lawpay_refunds;
DROP TABLE IF EXISTS lawpay_charges;
DROP TABLE IF EXISTS processor_grants;

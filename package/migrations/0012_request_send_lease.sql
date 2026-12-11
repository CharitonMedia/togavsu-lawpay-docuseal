-- A keyed sender renews its lease while it is sending. When the lease expires,
-- retry can record the unfinished send without starting another one.
ALTER TABLE document_requests ADD COLUMN send_lease_until TIMESTAMPTZ DEFAULT NULL;

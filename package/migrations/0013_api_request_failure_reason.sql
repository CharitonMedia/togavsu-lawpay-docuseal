-- Keep the failure reason when the request's terminal update cannot be saved.
ALTER TABLE api_request_claims ADD COLUMN failure_reason TEXT NOT NULL DEFAULT '';

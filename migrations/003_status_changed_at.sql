-- When the status last changed. Reconciliation waits a grace period after
-- a donation became unknown before asking the provider: a charge that is
-- still being processed must not be read as "nothing was charged".
-- created_at cannot serve: with retries, unknown can come 40 minutes later.
ALTER TABLE donations ADD COLUMN status_changed_at timestamptz NOT NULL DEFAULT now();

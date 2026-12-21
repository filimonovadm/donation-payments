-- Reconciliation's grace period for unknown counts from here, not created_at.
ALTER TABLE donations ADD COLUMN status_changed_at timestamptz NOT NULL DEFAULT now();

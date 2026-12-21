-- Webhook events; the event_id key stops a repeat being applied twice.
CREATE TABLE provider_events (
    event_id        text        PRIMARY KEY,
    idempotency_key text        NOT NULL,
    status          text        NOT NULL,
    payload         jsonb       NOT NULL,
    received_at     timestamptz NOT NULL DEFAULT now()
);

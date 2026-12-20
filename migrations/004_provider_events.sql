-- Webhook events from the payment provider. The provider may send the same
-- event more than once (it retries until it gets a 2xx), so event_id is the
-- primary key: a repeat cannot be stored, or applied, twice. The event is
-- stored in the same transaction that applies it to the donation.
CREATE TABLE provider_events (
    event_id        text        PRIMARY KEY,
    idempotency_key text        NOT NULL,
    status          text        NOT NULL,
    payload         jsonb       NOT NULL,
    received_at     timestamptz NOT NULL DEFAULT now()
);

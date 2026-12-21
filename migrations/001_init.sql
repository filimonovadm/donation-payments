CREATE TABLE donations (
    id              uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    idempotency_key text        NOT NULL,
    request_hash    text        NOT NULL,
    amount_minor    bigint      NOT NULL CHECK (amount_minor > 0),
    currency        char(3)     NOT NULL,
    campaign_id     text        NOT NULL,
    status          text        NOT NULL DEFAULT 'pending',
    created_at      timestamptz NOT NULL DEFAULT now()
);

-- The main guard against a double charge: two requests with one key
-- cannot both insert a row, even when they arrive at the same time.
CREATE UNIQUE INDEX donations_idempotency_key_uidx ON donations (idempotency_key);

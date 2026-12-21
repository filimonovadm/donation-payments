-- Transactional outbox: written with the donation, published by the relay.
CREATE TABLE outbox (
    id              bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    donation_id     uuid        NOT NULL UNIQUE REFERENCES donations (id),
    idempotency_key text        NOT NULL,
    created_at      timestamptz NOT NULL DEFAULT now(),
    published_at    timestamptz
);

-- Partial: only unpublished rows, so it stays small.
CREATE INDEX outbox_unpublished_idx ON outbox (id) WHERE published_at IS NULL;

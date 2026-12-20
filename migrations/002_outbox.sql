-- Transactional outbox: the API writes the donation and its outbox row in
-- one transaction, so a donation can never exist without a task to publish.
-- A separate relay loop reads unpublished rows, publishes them to JetStream
-- and sets published_at. If it crashes in between, the row is published
-- again; JetStream drops the duplicate by message ID (idempotency_key).
CREATE TABLE outbox (
    id              bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    donation_id     uuid        NOT NULL UNIQUE REFERENCES donations (id),
    idempotency_key text        NOT NULL,
    created_at      timestamptz NOT NULL DEFAULT now(),
    published_at    timestamptz
);

-- The relay only looks for unpublished rows in insert order.
-- A partial index stays small: published rows are not in it.
CREATE INDEX outbox_unpublished_idx ON outbox (id) WHERE published_at IS NULL;

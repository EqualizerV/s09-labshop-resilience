-- LabShop orders database (runs once, on an empty volume).

CREATE TABLE orders (
    id            BIGSERIAL   PRIMARY KEY,
    item_id       INT         NOT NULL,
    qty           INT         NOT NULL,
    amount_cents  INT         NOT NULL,
    card_last4    TEXT        NOT NULL,
    status        TEXT        NOT NULL,          -- PENDING, PAID, DECLINED, FAILED, PAYMENT_UNKNOWN
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Idempotency-Key store (GEN-07). Keep rows for at least 24 hours.
CREATE TABLE idempotency_keys (
    key            TEXT        NOT NULL,
    operation      TEXT        NOT NULL,         -- e.g. 'POST /api/orders'
    request_hash   TEXT        NOT NULL,         -- sha256 of the request body
    status_code    INT,                          -- null while the first request is running
    response_body  JSONB,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (key, operation)
);

-- Transactional outbox: events wait here until the relay publishes them.
CREATE TABLE outbox (
    id            BIGSERIAL   PRIMARY KEY,
    event_id      UUID        NOT NULL UNIQUE,
    routing_key   TEXT        NOT NULL,
    payload       JSONB       NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    published_at  TIMESTAMPTZ
);
CREATE INDEX outbox_unpublished ON outbox (id) WHERE published_at IS NULL;

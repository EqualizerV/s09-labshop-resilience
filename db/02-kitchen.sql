-- The kitchen has its own database. One PostgreSQL container keeps the exercise small.
CREATE DATABASE kitchen OWNER labshop;
\connect kitchen

CREATE TABLE tickets (
    id          BIGSERIAL   PRIMARY KEY,
    order_id    BIGINT      NOT NULL,
    item_id     INT         NOT NULL,
    qty         INT         NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Events this consumer has already handled.
CREATE TABLE processed_events (
    event_id      UUID        PRIMARY KEY,
    processed_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

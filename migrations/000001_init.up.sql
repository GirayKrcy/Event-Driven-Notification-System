CREATE TABLE notifications (
    id                  TEXT PRIMARY KEY,
    batch_id            TEXT,
    idempotency_key     TEXT,
    recipient           TEXT        NOT NULL,
    channel             TEXT        NOT NULL CHECK (channel IN ('sms','email','push')),
    content             TEXT        NOT NULL,
    priority            TEXT        NOT NULL CHECK (priority IN ('high','normal','low')),
    priority_rank       SMALLINT    NOT NULL,
    status              TEXT        NOT NULL CHECK (status IN ('pending','processing','sent','failed','cancelled')),
    attempts            INT         NOT NULL DEFAULT 0,
    max_attempts        INT         NOT NULL,
    scheduled_at        TIMESTAMPTZ,
    next_attempt_at     TIMESTAMPTZ NOT NULL,
    locked_at           TIMESTAMPTZ,
    provider_message_id TEXT,
    last_error          TEXT,
    correlation_id      TEXT        NOT NULL DEFAULT '',
    created_at          TIMESTAMPTZ NOT NULL,
    updated_at          TIMESTAMPTZ NOT NULL,
    sent_at             TIMESTAMPTZ
);

-- Idempotency: one row per key.
CREATE UNIQUE INDEX ux_notifications_idempotency
    ON notifications (idempotency_key) WHERE idempotency_key IS NOT NULL;

-- Worker claim query: only pending rows are indexed, ordered by priority then due time.
CREATE INDEX idx_notifications_claim
    ON notifications (channel, priority_rank, next_attempt_at) WHERE status = 'pending';

-- Stale lock recovery.
CREATE INDEX idx_notifications_processing
    ON notifications (locked_at) WHERE status = 'processing';

CREATE INDEX idx_notifications_batch
    ON notifications (batch_id) WHERE batch_id IS NOT NULL;
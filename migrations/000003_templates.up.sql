-- Reusable message bodies with {{variable}} placeholders.
CREATE TABLE templates (
    id          TEXT PRIMARY KEY,
    name        TEXT        NOT NULL UNIQUE,
    channel     TEXT        NOT NULL CHECK (channel IN ('sms','email','push')),
    body        TEXT        NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL
);

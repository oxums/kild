-- Component instances remember whether they are enabled (a disabled instance stays
-- stopped across restarts), and Idempotency-Key answers live in the database so
-- they survive a restart.

-- +goose Up
ALTER TABLE component_instances ADD COLUMN enabled INTEGER NOT NULL DEFAULT 1;

CREATE TABLE idempotency_keys (
    owner        TEXT NOT NULL,               -- user id
    -- running: expires_at is the lease end (an abandoned run is taken over after it);
    -- done: expires_at is the end of api.idempotency.ttl.
    key          TEXT NOT NULL,
    fingerprint  TEXT NOT NULL,               -- sha256 of method, URI and body
    state        TEXT NOT NULL CHECK (state IN ('running', 'done')),
    status       INTEGER NOT NULL DEFAULT 0,
    header       TEXT,                        -- JSON http.Header
    body         BLOB,
    created_at   INTEGER NOT NULL,
    expires_at   INTEGER NOT NULL,
    PRIMARY KEY (owner, key)
);
CREATE INDEX idempotency_keys_expires ON idempotency_keys (expires_at);

-- +goose Down
DROP TABLE idempotency_keys;
ALTER TABLE component_instances DROP COLUMN enabled;

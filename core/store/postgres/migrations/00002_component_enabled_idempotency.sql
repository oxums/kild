-- Component instances remember whether they are enabled (a disabled instance stays
-- stopped across restarts), and Idempotency-Key answers live in the database so
-- they survive a restart.

-- +goose Up
ALTER TABLE component_instances ADD COLUMN enabled BIGINT NOT NULL DEFAULT 1;

CREATE TABLE idempotency_keys (
    owner        TEXT COLLATE "C" NOT NULL,               -- user id
    -- running: expires_at is the lease end (an abandoned run is taken over after it);
    -- done: expires_at is the end of api.idempotency.ttl.
    key          TEXT COLLATE "C" NOT NULL,
    fingerprint  TEXT COLLATE "C" NOT NULL,               -- sha256 of method, URI and body
    state        TEXT COLLATE "C" NOT NULL CHECK (state IN ('running', 'done')),
    status       BIGINT NOT NULL DEFAULT 0,
    header       TEXT COLLATE "C",                        -- JSON http.Header
    body         BYTEA,
    created_at   BIGINT NOT NULL,
    expires_at   BIGINT NOT NULL,
    PRIMARY KEY (owner, key)
);
CREATE INDEX idempotency_keys_expires ON idempotency_keys (expires_at);

-- +goose Down
DROP TABLE idempotency_keys;
ALTER TABLE component_instances DROP COLUMN enabled;


-- Data keys for secrets at rest (core/secrets): one per project and one for the
-- instance, each wrapped by the instance master key, which lives outside the
-- database. master_key_id says which master key wrapped it, for rotation.

-- +goose Up
CREATE TABLE data_keys (
    id             TEXT COLLATE "C" PRIMARY KEY,
    scope          TEXT COLLATE "C" NOT NULL CHECK (scope IN ('instance', 'project')),
    scope_id       TEXT COLLATE "C" NOT NULL DEFAULT '',
    master_key_id  TEXT COLLATE "C" NOT NULL,
    wrapped        BYTEA NOT NULL,
    created_at     BIGINT NOT NULL
);
CREATE UNIQUE INDEX data_keys_scope ON data_keys (scope, scope_id);

-- +goose Down
DROP TABLE data_keys;


-- Data keys for secrets at rest (core/secrets): one per project and one for the
-- instance, each wrapped by the instance master key, which lives outside the
-- database. master_key_id says which master key wrapped it, for rotation.

-- +goose Up
CREATE TABLE data_keys (
    id             TEXT PRIMARY KEY,
    scope          TEXT NOT NULL CHECK (scope IN ('instance', 'project')),
    scope_id       TEXT NOT NULL DEFAULT '',
    master_key_id  TEXT NOT NULL,
    wrapped        BLOB NOT NULL,
    created_at     INTEGER NOT NULL
);
CREATE UNIQUE INDEX data_keys_scope ON data_keys (scope, scope_id);

-- +goose Down
DROP TABLE data_keys;

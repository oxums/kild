-- Data keys for secrets at rest (core/secrets): one per project and one for the
-- instance, each wrapped by the instance master key, which lives outside the
-- database. master_key_id says which master key wrapped it, for rotation.

-- +goose Up
CREATE TABLE data_keys (
    id             VARCHAR(191) PRIMARY KEY,
    scope          VARCHAR(191) NOT NULL CHECK (scope IN ('instance', 'project')),
    scope_id       VARCHAR(191) NOT NULL DEFAULT '',
    master_key_id  LONGTEXT NOT NULL,
    wrapped        LONGBLOB NOT NULL,
    created_at     BIGINT NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_nopad_bin;
CREATE UNIQUE INDEX data_keys_scope ON data_keys (scope, scope_id);

-- +goose Down
DROP TABLE data_keys;


-- P2 backup agent (OXU-641): the backup catalog (core/backup).
--
-- Each row keeps its whole object as JSON in `data` (never queried inside)
-- next to the columns lists filter and sort on. backups and restores have no
-- foreign key to environments on purpose: the catalog outlives a deleted
-- environment, so its backups stay restorable into another one.

-- +goose Up
CREATE TABLE backup_destinations (
    id          TEXT PRIMARY KEY,
    name        TEXT NOT NULL UNIQUE,
    kind        TEXT NOT NULL,
    config      TEXT NOT NULL DEFAULT '{}', -- secret fields sealed (core/secrets)
    is_default  INTEGER NOT NULL DEFAULT 0,
    created_at  INTEGER NOT NULL,
    updated_at  INTEGER NOT NULL
);

CREATE TABLE backup_policies (
    environment_id  TEXT NOT NULL REFERENCES environments (id) ON DELETE CASCADE,
    resource_id     TEXT NOT NULL,
    data            TEXT NOT NULL DEFAULT '{}',
    updated_at      INTEGER NOT NULL,
    PRIMARY KEY (environment_id, resource_id)
);

CREATE TABLE backups (
    id              TEXT PRIMARY KEY,
    environment_id  TEXT NOT NULL,
    resource_id     TEXT NOT NULL,
    destination_id  TEXT NOT NULL DEFAULT '',
    state           TEXT NOT NULL,
    cause           TEXT NOT NULL DEFAULT '',
    pinned          INTEGER NOT NULL DEFAULT 0,
    stored_bytes    INTEGER NOT NULL DEFAULT 0,
    data            TEXT NOT NULL DEFAULT '{}',
    created_at      INTEGER NOT NULL,
    updated_at      INTEGER NOT NULL
);
CREATE INDEX backups_resource ON backups (environment_id, resource_id, id);
CREATE INDEX backups_state ON backups (state, id);
CREATE INDEX backups_destination ON backups (destination_id, state);

CREATE TABLE restores (
    id                     TEXT PRIMARY KEY,
    backup_id              TEXT NOT NULL,
    purpose                TEXT NOT NULL DEFAULT 'restore',
    target_environment_id  TEXT NOT NULL,
    state                  TEXT NOT NULL,
    data                   TEXT NOT NULL DEFAULT '{}',
    work                   TEXT NOT NULL DEFAULT '',
    created_at             INTEGER NOT NULL,
    updated_at             INTEGER NOT NULL
);
CREATE INDEX restores_target ON restores (target_environment_id, id);
CREATE INDEX restores_backup ON restores (backup_id);
CREATE INDEX restores_state ON restores (state);

-- +goose Down
DROP TABLE restores;
DROP TABLE backups;
DROP TABLE backup_policies;
DROP TABLE backup_destinations;

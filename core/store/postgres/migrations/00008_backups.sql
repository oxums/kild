-- P2 backup agent (OXU-641): the backup catalog (core/backup).
--
-- Each row keeps its whole object as JSON in `data` (never queried inside)
-- next to the columns lists filter and sort on. backups and restores have no
-- foreign key to environments on purpose: the catalog outlives a deleted
-- environment, so its backups stay restorable into another one.

-- +goose Up
CREATE TABLE backup_destinations (
    id          TEXT COLLATE "C" PRIMARY KEY,
    name        TEXT COLLATE "C" NOT NULL UNIQUE,
    kind        TEXT COLLATE "C" NOT NULL,
    config      TEXT COLLATE "C" NOT NULL DEFAULT '{}', -- secret fields sealed (core/secrets)
    is_default  BIGINT NOT NULL DEFAULT 0,
    created_at  BIGINT NOT NULL,
    updated_at  BIGINT NOT NULL
);

CREATE TABLE backup_policies (
    environment_id  TEXT COLLATE "C" NOT NULL REFERENCES environments (id) ON DELETE CASCADE,
    resource_id     TEXT COLLATE "C" NOT NULL,
    data            TEXT COLLATE "C" NOT NULL DEFAULT '{}',
    updated_at      BIGINT NOT NULL,
    PRIMARY KEY (environment_id, resource_id)
);

CREATE TABLE backups (
    id              TEXT COLLATE "C" PRIMARY KEY,
    environment_id  TEXT COLLATE "C" NOT NULL,
    resource_id     TEXT COLLATE "C" NOT NULL,
    destination_id  TEXT COLLATE "C" NOT NULL DEFAULT '',
    state           TEXT COLLATE "C" NOT NULL,
    cause           TEXT COLLATE "C" NOT NULL DEFAULT '',
    pinned          BIGINT NOT NULL DEFAULT 0,
    stored_bytes    BIGINT NOT NULL DEFAULT 0,
    data            TEXT COLLATE "C" NOT NULL DEFAULT '{}',
    created_at      BIGINT NOT NULL,
    updated_at      BIGINT NOT NULL
);
CREATE INDEX backups_resource ON backups (environment_id, resource_id, id);
CREATE INDEX backups_state ON backups (state, id);
CREATE INDEX backups_destination ON backups (destination_id, state);

CREATE TABLE restores (
    id                     TEXT COLLATE "C" PRIMARY KEY,
    backup_id              TEXT COLLATE "C" NOT NULL,
    purpose                TEXT COLLATE "C" NOT NULL DEFAULT 'restore',
    target_environment_id  TEXT COLLATE "C" NOT NULL,
    state                  TEXT COLLATE "C" NOT NULL,
    data                   TEXT COLLATE "C" NOT NULL DEFAULT '{}',
    work                   TEXT COLLATE "C" NOT NULL DEFAULT '',
    created_at             BIGINT NOT NULL,
    updated_at             BIGINT NOT NULL
);
CREATE INDEX restores_target ON restores (target_environment_id, id);
CREATE INDEX restores_backup ON restores (backup_id);
CREATE INDEX restores_state ON restores (state);

-- +goose Down
DROP TABLE restores;
DROP TABLE backups;
DROP TABLE backup_policies;
DROP TABLE backup_destinations;

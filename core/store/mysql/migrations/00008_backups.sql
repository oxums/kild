-- P2 backup agent (OXU-641): the backup catalog (core/backup).
--
-- Each row keeps its whole object as JSON in `data` (never queried inside)
-- next to the columns lists filter and sort on. backups and restores have no
-- foreign key to environments on purpose: the catalog outlives a deleted
-- environment, so its backups stay restorable into another one.

-- +goose Up
CREATE TABLE backup_destinations (
    id          VARCHAR(191) NOT NULL PRIMARY KEY,
    name        VARCHAR(191) NOT NULL UNIQUE,
    kind        VARCHAR(191) NOT NULL,
    config      LONGTEXT NOT NULL DEFAULT '{}',
    is_default  BIGINT NOT NULL DEFAULT 0,
    created_at  BIGINT NOT NULL,
    updated_at  BIGINT NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_nopad_bin;

CREATE TABLE backup_policies (
    environment_id  VARCHAR(191) NOT NULL,
    resource_id     VARCHAR(191) NOT NULL,
    data            LONGTEXT NOT NULL DEFAULT '{}',
    updated_at      BIGINT NOT NULL,
    PRIMARY KEY (environment_id, resource_id),
    FOREIGN KEY (environment_id) REFERENCES environments (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_nopad_bin;

CREATE TABLE backups (
    id              VARCHAR(191) NOT NULL PRIMARY KEY,
    environment_id  VARCHAR(191) NOT NULL,
    resource_id     VARCHAR(191) NOT NULL,
    destination_id  VARCHAR(191) NOT NULL DEFAULT '',
    state           VARCHAR(191) NOT NULL,
    cause           VARCHAR(191) NOT NULL DEFAULT '',
    pinned          BIGINT NOT NULL DEFAULT 0,
    stored_bytes    BIGINT NOT NULL DEFAULT 0,
    data            LONGTEXT NOT NULL DEFAULT '{}',
    created_at      BIGINT NOT NULL,
    updated_at      BIGINT NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_nopad_bin;
CREATE INDEX backups_resource ON backups (environment_id, resource_id, id);
CREATE INDEX backups_state ON backups (state, id);
CREATE INDEX backups_destination ON backups (destination_id, state);

CREATE TABLE restores (
    id                     VARCHAR(191) NOT NULL PRIMARY KEY,
    backup_id              VARCHAR(191) NOT NULL,
    purpose                VARCHAR(191) NOT NULL DEFAULT 'restore',
    target_environment_id  VARCHAR(191) NOT NULL,
    state                  VARCHAR(191) NOT NULL,
    data                   LONGTEXT NOT NULL DEFAULT '{}',
    work                   LONGTEXT NOT NULL DEFAULT '',
    created_at             BIGINT NOT NULL,
    updated_at             BIGINT NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_nopad_bin;
CREATE INDEX restores_target ON restores (target_environment_id, id);
CREATE INDEX restores_backup ON restores (backup_id);
CREATE INDEX restores_state ON restores (state);

-- +goose Down
DROP TABLE restores;
DROP TABLE backups;
DROP TABLE backup_policies;
DROP TABLE backup_destinations;

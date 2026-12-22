-- P4 placement (D356). Twin of SQLite's 00016.

-- +goose Up
CREATE TABLE placements (
    workload       VARCHAR(191) NOT NULL PRIMARY KEY,
    deployment_id  VARCHAR(191) NOT NULL,
    environment_id VARCHAR(191) NOT NULL,
    resource_id    VARCHAR(191) NOT NULL,
    replica        BIGINT NOT NULL,
    node           VARCHAR(191) NOT NULL DEFAULT '',
    backend        VARCHAR(191) NOT NULL DEFAULT '',
    bound          BIGINT NOT NULL DEFAULT 0,
    generation     BIGINT NOT NULL,
    state          VARCHAR(191) NOT NULL DEFAULT '',
    detail         LONGTEXT NOT NULL DEFAULT '{}',
    updated_at     BIGINT NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_nopad_bin;

CREATE TABLE volume_leases (
    volume         VARCHAR(191) NOT NULL PRIMARY KEY,
    environment_id VARCHAR(191) NOT NULL,
    resource_id    VARCHAR(191) NOT NULL,
    node           VARCHAR(191) NOT NULL,
    generation     BIGINT NOT NULL,
    state          VARCHAR(191) NOT NULL DEFAULT '',
    detail         LONGTEXT NOT NULL DEFAULT '{}',
    updated_at     BIGINT NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_nopad_bin;

-- +goose Down
DROP TABLE volume_leases;
DROP TABLE placements;

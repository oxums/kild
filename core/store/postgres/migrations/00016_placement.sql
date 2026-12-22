-- P4 placement (D356). Twin of SQLite's 00016.

-- +goose Up
CREATE TABLE placements (
    workload       TEXT COLLATE "C" NOT NULL PRIMARY KEY,
    deployment_id  TEXT COLLATE "C" NOT NULL,
    environment_id TEXT COLLATE "C" NOT NULL,
    resource_id    TEXT COLLATE "C" NOT NULL,
    replica        BIGINT NOT NULL,
    node           TEXT COLLATE "C" NOT NULL DEFAULT '',
    backend        TEXT COLLATE "C" NOT NULL DEFAULT '',
    bound          BIGINT NOT NULL DEFAULT 0,
    generation     BIGINT NOT NULL,
    state          TEXT COLLATE "C" NOT NULL DEFAULT '',
    detail         TEXT COLLATE "C" NOT NULL DEFAULT '{}',
    updated_at     BIGINT NOT NULL
);

CREATE TABLE volume_leases (
    volume         TEXT COLLATE "C" NOT NULL PRIMARY KEY,
    environment_id TEXT COLLATE "C" NOT NULL,
    resource_id    TEXT COLLATE "C" NOT NULL,
    node           TEXT COLLATE "C" NOT NULL,
    generation     BIGINT NOT NULL,
    state          TEXT COLLATE "C" NOT NULL DEFAULT '',
    detail         TEXT COLLATE "C" NOT NULL DEFAULT '{}',
    updated_at     BIGINT NOT NULL
);

-- +goose Down
DROP TABLE volume_leases;
DROP TABLE placements;

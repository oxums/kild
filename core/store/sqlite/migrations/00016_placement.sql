-- P4 placement (D356): which machine each replica runs on and which one may
-- write each volume. Both stay empty while Kild runs on one machine. generation
-- only grows; every write is a compare-and-swap on it, and for volumes it is the
-- fence their drivers check. No foreign keys: a row outlives its deployment
-- until the copy it stands for is stopped.

-- +goose Up
CREATE TABLE placements (
    workload       TEXT NOT NULL PRIMARY KEY,
    deployment_id  TEXT NOT NULL,
    environment_id TEXT NOT NULL,
    resource_id    TEXT NOT NULL,
    replica        INTEGER NOT NULL,
    node           TEXT NOT NULL DEFAULT '',
    backend        TEXT NOT NULL DEFAULT '',
    bound          INTEGER NOT NULL DEFAULT 0,
    generation     INTEGER NOT NULL,
    state          TEXT NOT NULL DEFAULT '',
    detail         TEXT NOT NULL DEFAULT '{}',
    updated_at     INTEGER NOT NULL
);

CREATE TABLE volume_leases (
    volume         TEXT NOT NULL PRIMARY KEY,
    environment_id TEXT NOT NULL,
    resource_id    TEXT NOT NULL,
    node           TEXT NOT NULL,
    generation     INTEGER NOT NULL,
    state          TEXT NOT NULL DEFAULT '',
    detail         TEXT NOT NULL DEFAULT '{}',
    updated_at     INTEGER NOT NULL
);

-- +goose Down
DROP TABLE volume_leases;
DROP TABLE placements;

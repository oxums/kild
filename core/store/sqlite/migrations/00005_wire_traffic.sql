-- Observed traffic between two resources of an environment (D42): a wire
-- exists while a pair has exchanged bytes within net.wires.traffic_ttl.
-- One row per unordered pair (a < b), upserted in batches, never per packet.

-- +goose Up
CREATE TABLE wire_traffic (
    environment_id  TEXT NOT NULL REFERENCES environments (id) ON DELETE CASCADE,
    a               TEXT NOT NULL,
    b               TEXT NOT NULL,
    last_seen       INTEGER NOT NULL,
    bytes_a_to_b    INTEGER NOT NULL DEFAULT 0,
    bytes_b_to_a    INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (environment_id, a, b)
) WITHOUT ROWID;
CREATE INDEX wire_traffic_last_seen ON wire_traffic (last_seen);

-- +goose Down
DROP TABLE wire_traffic;

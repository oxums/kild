-- Observed traffic between two resources of an environment (D42): a wire
-- exists while a pair has exchanged bytes within net.wires.traffic_ttl.
-- One row per unordered pair (a < b), upserted in batches, never per packet.

-- +goose Up
CREATE TABLE wire_traffic (
    environment_id  VARCHAR(191) NOT NULL,
    a               VARCHAR(191) NOT NULL,
    b               VARCHAR(191) NOT NULL,
    last_seen       BIGINT NOT NULL,
    bytes_a_to_b    BIGINT NOT NULL DEFAULT 0,
    bytes_b_to_a    BIGINT NOT NULL DEFAULT 0,
    PRIMARY KEY (environment_id, a, b),
    FOREIGN KEY (environment_id) REFERENCES environments (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_nopad_bin;
CREATE INDEX wire_traffic_last_seen ON wire_traffic (last_seen);

-- +goose Down
DROP TABLE wire_traffic;


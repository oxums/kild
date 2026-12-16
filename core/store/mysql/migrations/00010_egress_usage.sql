-- Egress accounting (D89, core/egress): bytes each service sent to and
-- received from outside its environment network, per hour. Rows are added
-- up in batches by the accounting loop, never per packet.

-- +goose Up
CREATE TABLE egress_usage (
    project_id      VARCHAR(191) NOT NULL,
    environment_id  VARCHAR(191) NOT NULL,
    resource_id     VARCHAR(191) NOT NULL,
    hour            BIGINT NOT NULL,
    tx_bytes        BIGINT NOT NULL DEFAULT 0,
    rx_bytes        BIGINT NOT NULL DEFAULT 0,
    PRIMARY KEY (project_id, environment_id, resource_id, hour),
    FOREIGN KEY (project_id) REFERENCES projects (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_nopad_bin;
CREATE INDEX egress_usage_hour ON egress_usage (hour);

-- +goose Down
DROP TABLE egress_usage;

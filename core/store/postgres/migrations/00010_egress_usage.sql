-- Egress accounting (D89, core/egress): bytes each service sent to and
-- received from outside its environment network, per hour. Rows are added
-- up in batches by the accounting loop, never per packet.

-- +goose Up
CREATE TABLE egress_usage (
    project_id      TEXT COLLATE "C" NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
    environment_id  TEXT COLLATE "C" NOT NULL,
    resource_id     TEXT COLLATE "C" NOT NULL,
    hour            BIGINT NOT NULL,
    tx_bytes        BIGINT NOT NULL DEFAULT 0,
    rx_bytes        BIGINT NOT NULL DEFAULT 0,
    PRIMARY KEY (project_id, environment_id, resource_id, hour)
);
CREATE INDEX egress_usage_hour ON egress_usage (hour);

-- +goose Down
DROP TABLE egress_usage;

-- Egress accounting (D89, core/egress): bytes each service sent to and
-- received from outside its environment network, per hour. Rows are added
-- up in batches by the accounting loop, never per packet.

-- +goose Up
CREATE TABLE egress_usage (
    project_id      TEXT NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
    environment_id  TEXT NOT NULL,
    resource_id     TEXT NOT NULL,
    hour            INTEGER NOT NULL,
    tx_bytes        INTEGER NOT NULL DEFAULT 0,
    rx_bytes        INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (project_id, environment_id, resource_id, hour)
) WITHOUT ROWID;
CREATE INDEX egress_usage_hour ON egress_usage (hour);

-- +goose Down
DROP TABLE egress_usage;

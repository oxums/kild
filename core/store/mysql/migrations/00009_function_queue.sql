-- P3 functions agent: the table-backed queue (core/queue). Twin of SQLite's 00009.

-- +goose Up
CREATE TABLE queue_messages (
    id            VARCHAR(191) NOT NULL PRIMARY KEY,
    queue         VARCHAR(191) NOT NULL,
    state         VARCHAR(191) NOT NULL DEFAULT 'ready',
    body          LONGTEXT NOT NULL DEFAULT '',
    attempts      BIGINT NOT NULL DEFAULT 0,
    max_attempts  BIGINT NOT NULL DEFAULT 5,
    receipt       VARCHAR(191) NOT NULL DEFAULT '',
    last_error    LONGTEXT NOT NULL DEFAULT '',
    visible_at    BIGINT NOT NULL,
    created_at    BIGINT NOT NULL,
    updated_at    BIGINT NOT NULL,
    INDEX queue_messages_claim (queue, state, visible_at, id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_nopad_bin;

-- +goose Down
DROP TABLE queue_messages;

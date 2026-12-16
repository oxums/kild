-- P3 functions agent: the table-backed queue (core/queue). Twin of SQLite's 00009.

-- +goose Up
CREATE TABLE queue_messages (
    id            TEXT COLLATE "C" PRIMARY KEY,
    queue         TEXT COLLATE "C" NOT NULL,
    state         TEXT COLLATE "C" NOT NULL DEFAULT 'ready',
    body          TEXT COLLATE "C" NOT NULL DEFAULT '',
    attempts      BIGINT NOT NULL DEFAULT 0,
    max_attempts  BIGINT NOT NULL DEFAULT 5,
    receipt       TEXT COLLATE "C" NOT NULL DEFAULT '',
    last_error    TEXT COLLATE "C" NOT NULL DEFAULT '',
    visible_at    BIGINT NOT NULL,
    created_at    BIGINT NOT NULL,
    updated_at    BIGINT NOT NULL
);
CREATE INDEX queue_messages_claim ON queue_messages (queue, state, visible_at, id);

-- +goose Down
DROP TABLE queue_messages;

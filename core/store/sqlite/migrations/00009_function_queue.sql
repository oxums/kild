-- P3 functions agent: the table-backed queue (core/queue, D-number in
-- docs/01-decisions.md). At-least-once delivery with a visibility timeout:
-- a receive leases messages (state inflight, receipt, visible_at = lease end);
-- an ack deletes, a nack makes it ready again at visible_at, and a message out
-- of attempts goes to the dead-letter state. Writers are serialised (SQLite's
-- single writer, Postgres' advisory lock), so a claim is one UPDATE … RETURNING
-- and needs no SKIP LOCKED. No foreign keys: queue names carry their scope.

-- +goose Up
CREATE TABLE queue_messages (
    id            TEXT PRIMARY KEY,
    queue         TEXT NOT NULL,
    state         TEXT NOT NULL DEFAULT 'ready', -- ready | inflight | dead
    body          TEXT NOT NULL DEFAULT '',
    attempts      INTEGER NOT NULL DEFAULT 0,
    max_attempts  INTEGER NOT NULL DEFAULT 5,
    receipt       TEXT NOT NULL DEFAULT '',
    last_error    TEXT NOT NULL DEFAULT '',
    visible_at    INTEGER NOT NULL,
    created_at    INTEGER NOT NULL,
    updated_at    INTEGER NOT NULL
);
CREATE INDEX queue_messages_claim ON queue_messages (queue, state, visible_at, id);

-- +goose Down
DROP TABLE queue_messages;

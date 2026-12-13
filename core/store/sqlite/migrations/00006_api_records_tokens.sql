-- P2 api agent (OXU-643): token types and the records table.
--
-- tokens gains project_id (project tokens that reach every environment of a
-- project), trust_id and subject (federated tokens: the trust rule that
-- issued them and the OIDC subject they were exchanged for).
--
-- records holds JSON objects owned by one feature package each (webhook
-- endpoints and deliveries, notification channels and inbox entries, token
-- trust rules): small, scoped lists that need no columns of their own, so
-- every store engine implements them once.

-- +goose Up
ALTER TABLE tokens ADD COLUMN project_id TEXT NOT NULL DEFAULT '';
ALTER TABLE tokens ADD COLUMN trust_id TEXT NOT NULL DEFAULT '';
ALTER TABLE tokens ADD COLUMN subject TEXT NOT NULL DEFAULT '';
CREATE INDEX tokens_expires ON tokens (expires_at);

CREATE TABLE records (
    kind        TEXT NOT NULL,
    id          TEXT NOT NULL,
    scope       TEXT NOT NULL DEFAULT '',
    scope_id    TEXT NOT NULL DEFAULT '',
    data        TEXT NOT NULL DEFAULT '{}',
    created_at  INTEGER NOT NULL,
    updated_at  INTEGER NOT NULL,
    PRIMARY KEY (kind, id)
) WITHOUT ROWID;
CREATE INDEX records_scope ON records (kind, scope, scope_id, id);
CREATE INDEX records_created ON records (kind, created_at);

-- +goose Down
DROP TABLE records;
DROP INDEX tokens_expires;
ALTER TABLE tokens DROP COLUMN subject;
ALTER TABLE tokens DROP COLUMN trust_id;
ALTER TABLE tokens DROP COLUMN project_id;

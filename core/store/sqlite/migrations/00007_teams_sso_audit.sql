-- Teams (invites), single sign-on and the audit log (core/teams, core/sso, core/audit).

-- +goose Up
CREATE TABLE invites (
    id              TEXT PRIMARY KEY,
    email           TEXT NOT NULL DEFAULT '',
    instance_role   TEXT NOT NULL DEFAULT 'user' CHECK (instance_role IN ('admin', 'user')),
    workspace_id    TEXT NOT NULL DEFAULT '',
    workspace_role  TEXT NOT NULL DEFAULT '',
    project_id      TEXT NOT NULL DEFAULT '',
    project_role    TEXT NOT NULL DEFAULT '',
    note            TEXT NOT NULL DEFAULT '',
    token_hash      TEXT NOT NULL UNIQUE,
    hint            TEXT NOT NULL DEFAULT '',
    created_by      TEXT NOT NULL DEFAULT '',
    created_at      INTEGER NOT NULL,
    expires_at      INTEGER NOT NULL,
    accepted_at     INTEGER,
    accepted_by     TEXT NOT NULL DEFAULT '',
    revoked_at      INTEGER
);
CREATE INDEX invites_workspace ON invites (workspace_id, id);

CREATE TABLE sso_providers (
    id               TEXT PRIMARY KEY,
    kind             TEXT NOT NULL CHECK (kind IN ('oidc', 'github')),
    name             TEXT NOT NULL,
    issuer           TEXT NOT NULL DEFAULT '',
    client_id        TEXT NOT NULL DEFAULT '',
    client_secret    TEXT NOT NULL DEFAULT '', -- sealed (core/secrets)
    source_instance  TEXT NOT NULL DEFAULT '', -- github: the g/github instance whose App signs people in
    scopes           TEXT NOT NULL DEFAULT '[]',
    groups_claim     TEXT NOT NULL DEFAULT '',
    mappings         TEXT NOT NULL DEFAULT '[]',
    sync_remove      INTEGER NOT NULL DEFAULT 0,
    allowed_domains  TEXT NOT NULL DEFAULT '[]',
    auto_create      INTEGER NOT NULL DEFAULT 0,
    enabled          INTEGER NOT NULL DEFAULT 1,
    created_at       INTEGER NOT NULL,
    updated_at       INTEGER NOT NULL
);

CREATE TABLE sso_identities (
    provider_id    TEXT NOT NULL REFERENCES sso_providers (id) ON DELETE CASCADE,
    subject        TEXT NOT NULL,
    user_id        TEXT NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    email          TEXT NOT NULL DEFAULT '',
    login          TEXT NOT NULL DEFAULT '',
    access_token   TEXT NOT NULL DEFAULT '', -- sealed
    refresh_token  TEXT NOT NULL DEFAULT '', -- sealed
    token_expires  INTEGER,
    created_at     INTEGER NOT NULL,
    last_login_at  INTEGER NOT NULL,
    PRIMARY KEY (provider_id, subject)
);
CREATE INDEX sso_identities_user ON sso_identities (user_id);

-- Sessions opened through SSO (enabling SSO-only requires one).
CREATE TABLE sso_sessions (
    session_id   TEXT PRIMARY KEY REFERENCES sessions (id) ON DELETE CASCADE,
    provider_id  TEXT NOT NULL
);

CREATE TABLE sso_policy (
    id          INTEGER PRIMARY KEY CHECK (id = 1),
    sso_only    INTEGER NOT NULL DEFAULT 0,
    updated_by  TEXT NOT NULL DEFAULT '',
    updated_at  INTEGER NOT NULL
);

-- Append-only: rows are inserted and pruned past retention, never updated.
CREATE TABLE audit_log (
    seq           INTEGER PRIMARY KEY AUTOINCREMENT,
    id            TEXT NOT NULL UNIQUE,
    time          INTEGER NOT NULL,
    actor_id      TEXT NOT NULL DEFAULT '',
    actor_kind    TEXT NOT NULL DEFAULT 'system',
    actor_name    TEXT NOT NULL DEFAULT '',
    token_id      TEXT NOT NULL DEFAULT '',
    ip            TEXT NOT NULL DEFAULT '',
    user_agent    TEXT NOT NULL DEFAULT '',
    action        TEXT NOT NULL,
    target_kind   TEXT NOT NULL DEFAULT '',
    target_id     TEXT NOT NULL DEFAULT '',
    target_name   TEXT NOT NULL DEFAULT '',
    workspace_id  TEXT NOT NULL DEFAULT '',
    project_id    TEXT NOT NULL DEFAULT '',
    before_value  TEXT,
    after_value   TEXT,
    meta          TEXT,
    prev_hash     TEXT NOT NULL DEFAULT '',
    hash          TEXT NOT NULL
);
CREATE INDEX audit_time ON audit_log (time);
CREATE INDEX audit_actor ON audit_log (actor_id, seq);
CREATE INDEX audit_target ON audit_log (target_id, seq);
CREATE INDEX audit_workspace ON audit_log (workspace_id, seq);
CREATE INDEX audit_action ON audit_log (action, seq);

-- +goose StatementBegin
CREATE TRIGGER audit_log_no_update BEFORE UPDATE ON audit_log
BEGIN
    SELECT RAISE(ABORT, 'audit_log is append-only');
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER audit_log_no_update;
DROP TABLE audit_log;
DROP TABLE sso_policy;
DROP TABLE sso_sessions;
DROP TABLE sso_identities;
DROP TABLE sso_providers;
DROP TABLE invites;

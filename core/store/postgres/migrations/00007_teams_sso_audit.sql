-- Teams (invites), single sign-on and the audit log (core/teams, core/sso, core/audit).

-- +goose Up
CREATE TABLE invites (
    id              TEXT COLLATE "C" PRIMARY KEY,
    email           TEXT COLLATE "C" NOT NULL DEFAULT '',
    instance_role   TEXT COLLATE "C" NOT NULL DEFAULT 'user' CHECK (instance_role IN ('admin', 'user')),
    workspace_id    TEXT COLLATE "C" NOT NULL DEFAULT '',
    workspace_role  TEXT COLLATE "C" NOT NULL DEFAULT '',
    project_id      TEXT COLLATE "C" NOT NULL DEFAULT '',
    project_role    TEXT COLLATE "C" NOT NULL DEFAULT '',
    note            TEXT COLLATE "C" NOT NULL DEFAULT '',
    token_hash      TEXT COLLATE "C" NOT NULL UNIQUE,
    hint            TEXT COLLATE "C" NOT NULL DEFAULT '',
    created_by      TEXT COLLATE "C" NOT NULL DEFAULT '',
    created_at      BIGINT NOT NULL,
    expires_at      BIGINT NOT NULL,
    accepted_at     BIGINT,
    accepted_by     TEXT COLLATE "C" NOT NULL DEFAULT '',
    revoked_at      BIGINT
);
CREATE INDEX invites_workspace ON invites (workspace_id, id);

CREATE TABLE sso_providers (
    id               TEXT COLLATE "C" PRIMARY KEY,
    kind             TEXT COLLATE "C" NOT NULL CHECK (kind IN ('oidc', 'github')),
    name             TEXT COLLATE "C" NOT NULL,
    issuer           TEXT COLLATE "C" NOT NULL DEFAULT '',
    client_id        TEXT COLLATE "C" NOT NULL DEFAULT '',
    client_secret    TEXT COLLATE "C" NOT NULL DEFAULT '', -- sealed (core/secrets)
    source_instance  TEXT COLLATE "C" NOT NULL DEFAULT '', -- github: the g/github instance whose App signs people in
    scopes           TEXT COLLATE "C" NOT NULL DEFAULT '[]',
    groups_claim     TEXT COLLATE "C" NOT NULL DEFAULT '',
    mappings         TEXT COLLATE "C" NOT NULL DEFAULT '[]',
    sync_remove      BIGINT NOT NULL DEFAULT 0,
    allowed_domains  TEXT COLLATE "C" NOT NULL DEFAULT '[]',
    auto_create      BIGINT NOT NULL DEFAULT 0,
    enabled          BIGINT NOT NULL DEFAULT 1,
    created_at       BIGINT NOT NULL,
    updated_at       BIGINT NOT NULL
);

CREATE TABLE sso_identities (
    provider_id    TEXT COLLATE "C" NOT NULL REFERENCES sso_providers (id) ON DELETE CASCADE,
    subject        TEXT COLLATE "C" NOT NULL,
    user_id        TEXT COLLATE "C" NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    email          TEXT COLLATE "C" NOT NULL DEFAULT '',
    login          TEXT COLLATE "C" NOT NULL DEFAULT '',
    access_token   TEXT COLLATE "C" NOT NULL DEFAULT '', -- sealed
    refresh_token  TEXT COLLATE "C" NOT NULL DEFAULT '', -- sealed
    token_expires  BIGINT,
    created_at     BIGINT NOT NULL,
    last_login_at  BIGINT NOT NULL,
    PRIMARY KEY (provider_id, subject)
);
CREATE INDEX sso_identities_user ON sso_identities (user_id);

-- Sessions opened through SSO (enabling SSO-only requires one).
CREATE TABLE sso_sessions (
    session_id   TEXT COLLATE "C" PRIMARY KEY REFERENCES sessions (id) ON DELETE CASCADE,
    provider_id  TEXT COLLATE "C" NOT NULL
);

CREATE TABLE sso_policy (
    id          BIGINT PRIMARY KEY CHECK (id = 1),
    sso_only    BIGINT NOT NULL DEFAULT 0,
    updated_by  TEXT COLLATE "C" NOT NULL DEFAULT '',
    updated_at  BIGINT NOT NULL
);

-- Append-only: rows are inserted and pruned past retention, never updated.
CREATE TABLE audit_log (
    seq           BIGSERIAL PRIMARY KEY,
    id            TEXT COLLATE "C" NOT NULL UNIQUE,
    time          BIGINT NOT NULL,
    actor_id      TEXT COLLATE "C" NOT NULL DEFAULT '',
    actor_kind    TEXT COLLATE "C" NOT NULL DEFAULT 'system',
    actor_name    TEXT COLLATE "C" NOT NULL DEFAULT '',
    token_id      TEXT COLLATE "C" NOT NULL DEFAULT '',
    ip            TEXT COLLATE "C" NOT NULL DEFAULT '',
    user_agent    TEXT COLLATE "C" NOT NULL DEFAULT '',
    action        TEXT COLLATE "C" NOT NULL,
    target_kind   TEXT COLLATE "C" NOT NULL DEFAULT '',
    target_id     TEXT COLLATE "C" NOT NULL DEFAULT '',
    target_name   TEXT COLLATE "C" NOT NULL DEFAULT '',
    workspace_id  TEXT COLLATE "C" NOT NULL DEFAULT '',
    project_id    TEXT COLLATE "C" NOT NULL DEFAULT '',
    before_value  TEXT COLLATE "C",
    after_value   TEXT COLLATE "C",
    meta          TEXT COLLATE "C",
    prev_hash     TEXT COLLATE "C" NOT NULL DEFAULT '',
    hash          TEXT COLLATE "C" NOT NULL
);
CREATE INDEX audit_time ON audit_log (time);
CREATE INDEX audit_actor ON audit_log (actor_id, seq);
CREATE INDEX audit_target ON audit_log (target_id, seq);
CREATE INDEX audit_workspace ON audit_log (workspace_id, seq);
CREATE INDEX audit_action ON audit_log (action, seq);

-- +goose StatementBegin
CREATE FUNCTION audit_log_no_update() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'audit_log is append-only';
END;
$$;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE TRIGGER audit_log_no_update BEFORE UPDATE ON audit_log
    FOR EACH ROW EXECUTE FUNCTION audit_log_no_update();
-- +goose StatementEnd

-- InsertAudit writes seq itself (the sequence's value + 1, read through
-- sqlite_sequence); like SQLite's AUTOINCREMENT, the sequence follows.
-- +goose StatementBegin
CREATE FUNCTION audit_log_follow_seq() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM setval('audit_log_seq_seq', NEW.seq)
        WHERE NEW.seq > (SELECT CASE WHEN is_called THEN last_value ELSE 0 END FROM audit_log_seq_seq);
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER audit_log_follow_seq AFTER INSERT ON audit_log
    FOR EACH ROW EXECUTE FUNCTION audit_log_follow_seq();

-- +goose Down
DROP TRIGGER audit_log_follow_seq ON audit_log;
DROP FUNCTION audit_log_follow_seq();
DROP TRIGGER audit_log_no_update ON audit_log;
DROP FUNCTION audit_log_no_update();
DROP TABLE audit_log;
DROP TABLE sso_policy;
DROP TABLE sso_sessions;
DROP TABLE sso_identities;
DROP TABLE sso_providers;
DROP TABLE invites;


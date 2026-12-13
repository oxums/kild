-- Teams (invites), single sign-on and the audit log (core/teams, core/sso, core/audit).

-- +goose Up
CREATE TABLE invites (
    id              VARCHAR(191) PRIMARY KEY,
    email           LONGTEXT NOT NULL DEFAULT '',
    instance_role   LONGTEXT NOT NULL DEFAULT 'user' CHECK (instance_role IN ('admin', 'user')),
    workspace_id    VARCHAR(191) NOT NULL DEFAULT '',
    workspace_role  LONGTEXT NOT NULL DEFAULT '',
    project_id      LONGTEXT NOT NULL DEFAULT '',
    project_role    LONGTEXT NOT NULL DEFAULT '',
    note            LONGTEXT NOT NULL DEFAULT '',
    token_hash      VARCHAR(191) NOT NULL UNIQUE,
    hint            LONGTEXT NOT NULL DEFAULT '',
    created_by      LONGTEXT NOT NULL DEFAULT '',
    created_at      BIGINT NOT NULL,
    expires_at      BIGINT NOT NULL,
    accepted_at     BIGINT,
    accepted_by     LONGTEXT NOT NULL DEFAULT '',
    revoked_at      BIGINT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_nopad_bin;
CREATE INDEX invites_workspace ON invites (workspace_id, id);

CREATE TABLE sso_providers (
    id               VARCHAR(191) PRIMARY KEY,
    kind             LONGTEXT NOT NULL CHECK (kind IN ('oidc', 'github')),
    name             LONGTEXT NOT NULL,
    issuer           LONGTEXT NOT NULL DEFAULT '',
    client_id        LONGTEXT NOT NULL DEFAULT '',
    client_secret    LONGTEXT NOT NULL DEFAULT '', -- sealed (core/secrets)
    source_instance  LONGTEXT NOT NULL DEFAULT '', -- github: the g/github instance whose App signs people in
    scopes           LONGTEXT NOT NULL DEFAULT '[]',
    groups_claim     LONGTEXT NOT NULL DEFAULT '',
    mappings         LONGTEXT NOT NULL DEFAULT '[]',
    sync_remove      BIGINT NOT NULL DEFAULT 0,
    allowed_domains  LONGTEXT NOT NULL DEFAULT '[]',
    auto_create      BIGINT NOT NULL DEFAULT 0,
    enabled          BIGINT NOT NULL DEFAULT 1,
    created_at       BIGINT NOT NULL,
    updated_at       BIGINT NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_nopad_bin;

CREATE TABLE sso_identities (
    provider_id    VARCHAR(191) NOT NULL,
    subject        VARCHAR(255) NOT NULL,
    user_id        VARCHAR(191) NOT NULL,
    email          LONGTEXT NOT NULL DEFAULT '',
    login          LONGTEXT NOT NULL DEFAULT '',
    access_token   LONGTEXT NOT NULL DEFAULT '', -- sealed
    refresh_token  LONGTEXT NOT NULL DEFAULT '', -- sealed
    token_expires  BIGINT,
    created_at     BIGINT NOT NULL,
    last_login_at  BIGINT NOT NULL,
    PRIMARY KEY (provider_id, subject),
    FOREIGN KEY (provider_id) REFERENCES sso_providers (id) ON DELETE CASCADE,
    FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_nopad_bin;
CREATE INDEX sso_identities_user ON sso_identities (user_id);

-- Sessions opened through SSO (enabling SSO-only requires one).
CREATE TABLE sso_sessions (
    session_id   VARCHAR(191) PRIMARY KEY,
    provider_id  LONGTEXT NOT NULL,
    FOREIGN KEY (session_id) REFERENCES sessions (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_nopad_bin;

CREATE TABLE sso_policy (
    id          BIGINT PRIMARY KEY CHECK (id = 1),
    sso_only    BIGINT NOT NULL DEFAULT 0,
    updated_by  LONGTEXT NOT NULL DEFAULT '',
    updated_at  BIGINT NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_nopad_bin;

-- Append-only: rows are inserted and pruned past retention, never updated.
CREATE TABLE audit_log (
    seq           BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
    id            VARCHAR(191) NOT NULL UNIQUE,
    time          BIGINT NOT NULL,
    actor_id      VARCHAR(191) NOT NULL DEFAULT '',
    actor_kind    LONGTEXT NOT NULL DEFAULT 'system',
    actor_name    LONGTEXT NOT NULL DEFAULT '',
    token_id      LONGTEXT NOT NULL DEFAULT '',
    ip            LONGTEXT NOT NULL DEFAULT '',
    user_agent    LONGTEXT NOT NULL DEFAULT '',
    action        VARCHAR(191) NOT NULL,
    target_kind   LONGTEXT NOT NULL DEFAULT '',
    target_id     VARCHAR(191) NOT NULL DEFAULT '',
    target_name   LONGTEXT NOT NULL DEFAULT '',
    workspace_id  VARCHAR(191) NOT NULL DEFAULT '',
    project_id    LONGTEXT NOT NULL DEFAULT '',
    before_value  LONGTEXT,
    after_value   LONGTEXT,
    meta          LONGTEXT,
    prev_hash     LONGTEXT NOT NULL DEFAULT '',
    hash          LONGTEXT NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_nopad_bin;
CREATE INDEX audit_time ON audit_log (time);
CREATE INDEX audit_actor ON audit_log (actor_id, seq);
CREATE INDEX audit_target ON audit_log (target_id, seq);
CREATE INDEX audit_workspace ON audit_log (workspace_id, seq);
CREATE INDEX audit_action ON audit_log (action, seq);

-- +goose StatementBegin
CREATE TRIGGER audit_log_no_update BEFORE UPDATE ON audit_log FOR EACH ROW
    SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'audit_log is append-only';
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER audit_log_no_update;
DROP TABLE audit_log;
DROP TABLE sso_policy;
DROP TABLE sso_sessions;
DROP TABLE sso_identities;
DROP TABLE sso_providers;
DROP TABLE invites;


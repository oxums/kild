-- Kild system database, MariaDB dialect: the twin of core/store/sqlite/migrations
-- with the same version numbers (the parity test checks every table and column).
-- Times are BIGINT Unix milliseconds (UTC). JSON is LONGTEXT and never queried inside.
-- Tables are utf8mb4_nopad_bin (byte order, no trailing-space padding: like SQLite's
-- BINARY). Keyed text is VARCHAR (InnoDB cannot index LONGTEXT). Partial indexes are
-- emulated with persistent generated columns that are NULL outside the condition
-- (a UNIQUE index ignores NULLs); store code never names those g_* columns.
-- Migrations follow expand-then-contract: add columns and tables first, drop
-- them only in a later release, so the previous binary still runs.

-- +goose Up
-- The writer lock (BeginWrite takes it FOR UPDATE): one row, never data.
CREATE TABLE kild_store_lock (
    id  BIGINT PRIMARY KEY
) ENGINE=InnoDB;
INSERT INTO kild_store_lock (id) VALUES (1);

CREATE TABLE instance (
    id                  VARCHAR(191) PRIMARY KEY,
    name                LONGTEXT NOT NULL,
    setup_token_hash    LONGTEXT NOT NULL DEFAULT '',
    setup_completed_at  BIGINT,
    registration_open   BIGINT NOT NULL DEFAULT 0,
    created_at          BIGINT NOT NULL,
    updated_at          BIGINT NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_nopad_bin;

CREATE TABLE users (
    id                     VARCHAR(191) PRIMARY KEY,
    email                  VARCHAR(320) NOT NULL UNIQUE,
    name                   LONGTEXT NOT NULL DEFAULT '',
    avatar_url             LONGTEXT NOT NULL DEFAULT '',
    password_hash          LONGTEXT NOT NULL DEFAULT '',
    role                   LONGTEXT NOT NULL CHECK (role IN ('owner', 'admin', 'user')),
    personal_workspace_id  LONGTEXT NOT NULL DEFAULT '',
    disabled_at            BIGINT,
    last_seen_at           BIGINT,
    created_at             BIGINT NOT NULL,
    updated_at             BIGINT NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_nopad_bin;

CREATE TABLE sessions (
    id            VARCHAR(191) PRIMARY KEY,
    user_id       VARCHAR(191) NOT NULL,
    token_hash    VARCHAR(191) NOT NULL UNIQUE,
    ip            LONGTEXT NOT NULL DEFAULT '',
    user_agent    LONGTEXT NOT NULL DEFAULT '',
    created_at    BIGINT NOT NULL,
    last_seen_at  BIGINT NOT NULL,
    expires_at    BIGINT NOT NULL,
    FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_nopad_bin;
CREATE INDEX sessions_user ON sessions (user_id);
CREATE INDEX sessions_expires ON sessions (expires_at);

CREATE TABLE tokens (
    id              VARCHAR(191) PRIMARY KEY,
    type            LONGTEXT NOT NULL,
    name            LONGTEXT NOT NULL DEFAULT '',
    user_id         VARCHAR(191) NOT NULL,
    environment_id  LONGTEXT NOT NULL DEFAULT '',
    scopes          LONGTEXT NOT NULL DEFAULT '[]',
    hash            VARCHAR(191) NOT NULL UNIQUE,
    hint            LONGTEXT NOT NULL DEFAULT '',
    created_at      BIGINT NOT NULL,
    expires_at      BIGINT NOT NULL,
    last_used_at    BIGINT,
    last_used_ip    LONGTEXT NOT NULL DEFAULT '',
    revoked_at      BIGINT,
    FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_nopad_bin;
CREATE INDEX tokens_user ON tokens (user_id);

CREATE TABLE workspaces (
    id          VARCHAR(191) PRIMARY KEY,
    name        LONGTEXT NOT NULL,
    slug        VARCHAR(191) NOT NULL UNIQUE,
    personal    BIGINT NOT NULL DEFAULT 0,
    created_at  BIGINT NOT NULL,
    updated_at  BIGINT NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_nopad_bin;

-- scope_id points at a workspace or a project; rows are removed with them in code.
CREATE TABLE memberships (
    scope       VARCHAR(191) NOT NULL CHECK (scope IN ('workspace', 'project')),
    scope_id    VARCHAR(191) NOT NULL,
    user_id     VARCHAR(191) NOT NULL,
    role        LONGTEXT NOT NULL,
    created_at  BIGINT NOT NULL,
    PRIMARY KEY (scope, scope_id, user_id),
    FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_nopad_bin;
CREATE INDEX memberships_user ON memberships (user_id);

CREATE TABLE projects (
    id            VARCHAR(191) PRIMARY KEY,
    workspace_id  VARCHAR(191) NOT NULL,
    name          LONGTEXT NOT NULL,
    description   LONGTEXT NOT NULL DEFAULT '',
    icon          LONGTEXT NOT NULL DEFAULT '{}',
    created_at    BIGINT NOT NULL,
    updated_at    BIGINT NOT NULL,
    FOREIGN KEY (workspace_id) REFERENCES workspaces (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_nopad_bin;
CREATE INDEX projects_workspace ON projects (workspace_id, id);

-- Canvas layout, per project and outside the revision chain so dragging never makes a revision.
CREATE TABLE canvas_positions (
    project_id   VARCHAR(191) NOT NULL,
    resource_id  VARCHAR(191) NOT NULL,
    x            DOUBLE NOT NULL,
    y            DOUBLE NOT NULL,
    updated_at   BIGINT NOT NULL,
    PRIMARY KEY (project_id, resource_id),
    FOREIGN KEY (project_id) REFERENCES projects (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_nopad_bin;

CREATE TABLE environments (
    id             VARCHAR(191) PRIMARY KEY,
    project_id     VARCHAR(191) NOT NULL,
    name           VARCHAR(191) NOT NULL,
    protected      BIGINT NOT NULL DEFAULT 0,
    protection     LONGTEXT NOT NULL DEFAULT 'null',
    head_revision  BIGINT NOT NULL DEFAULT 0,
    created_at     BIGINT NOT NULL,
    updated_at     BIGINT NOT NULL,
    UNIQUE (project_id, name),
    FOREIGN KEY (project_id) REFERENCES projects (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_nopad_bin;

CREATE TABLE revisions (
    environment_id  VARCHAR(191) NOT NULL,
    number          BIGINT NOT NULL,
    document        LONGTEXT NOT NULL,
    message         LONGTEXT NOT NULL DEFAULT '',
    author_id       LONGTEXT NOT NULL DEFAULT '',
    changeset_id    LONGTEXT NOT NULL DEFAULT '',
    created_at      BIGINT NOT NULL,
    PRIMARY KEY (environment_id, number),
    FOREIGN KEY (environment_id) REFERENCES environments (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_nopad_bin;

CREATE TABLE changesets (
    id                VARCHAR(191) PRIMARY KEY,
    environment_id    VARCHAR(191) NOT NULL,
    base_revision     BIGINT NOT NULL,
    state             VARCHAR(191) NOT NULL CHECK (state IN ('draft', 'applied', 'discarded')),
    message           LONGTEXT NOT NULL DEFAULT '',
    author_id         VARCHAR(191) NOT NULL DEFAULT '',
    patches           LONGTEXT NOT NULL DEFAULT '[]',
    applied_revision  BIGINT NOT NULL DEFAULT 0,
    created_at        BIGINT NOT NULL,
    updated_at        BIGINT NOT NULL,
    FOREIGN KEY (environment_id) REFERENCES environments (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_nopad_bin;
CREATE INDEX changesets_env ON changesets (environment_id, state);
ALTER TABLE changesets ADD COLUMN g_draft BIGINT AS (CASE WHEN state = 'draft' THEN 1 END) PERSISTENT;
CREATE UNIQUE INDEX changesets_one_draft ON changesets (environment_id, author_id, g_draft);

CREATE TABLE deployments (
    id              VARCHAR(191) PRIMARY KEY,
    environment_id  VARCHAR(191) NOT NULL,
    resource_id     VARCHAR(191) NOT NULL,
    revision        BIGINT NOT NULL,
    state           VARCHAR(191) NOT NULL,
    step            LONGTEXT NOT NULL DEFAULT '',
    attempt         BIGINT NOT NULL DEFAULT 0,
    lease_owner     LONGTEXT NOT NULL DEFAULT '',
    lease_until     BIGINT,
    snapshot        LONGTEXT,
    image_digest    LONGTEXT NOT NULL DEFAULT '',
    message         LONGTEXT NOT NULL DEFAULT '',
    triggered_by    LONGTEXT NOT NULL DEFAULT '',
    rollback_of     LONGTEXT NOT NULL DEFAULT '',
    created_at      BIGINT NOT NULL,
    updated_at      BIGINT NOT NULL,
    finished_at     BIGINT,
    FOREIGN KEY (environment_id) REFERENCES environments (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_nopad_bin;
CREATE INDEX deployments_resource ON deployments (environment_id, resource_id, id);
CREATE INDEX deployments_unfinished ON deployments (state, finished_at);

CREATE TABLE deployment_transitions (
    id             BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
    deployment_id  VARCHAR(191) NOT NULL,
    from_state     LONGTEXT NOT NULL,
    to_state       LONGTEXT NOT NULL,
    step           LONGTEXT NOT NULL DEFAULT '',
    message        LONGTEXT NOT NULL DEFAULT '',
    actor_id       LONGTEXT NOT NULL DEFAULT '',
    at             BIGINT NOT NULL,
    FOREIGN KEY (deployment_id) REFERENCES deployments (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_nopad_bin;
CREATE INDEX deployment_transitions_dep ON deployment_transitions (deployment_id, id);

CREATE TABLE component_instances (
    id              VARCHAR(191) PRIMARY KEY,
    kind            VARCHAR(191) NOT NULL,
    component       LONGTEXT NOT NULL,
    version         LONGTEXT NOT NULL DEFAULT '',
    name            LONGTEXT NOT NULL,
    config          LONGTEXT,
    config_version  BIGINT NOT NULL DEFAULT 0,
    node_id         LONGTEXT NOT NULL DEFAULT '',
    is_default      BIGINT NOT NULL DEFAULT 0,
    created_at      BIGINT NOT NULL,
    updated_at      BIGINT NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_nopad_bin;
CREATE INDEX component_instances_kind ON component_instances (kind, id);
ALTER TABLE component_instances ADD COLUMN g_default_kind VARCHAR(191) AS (CASE WHEN is_default = 1 THEN kind END) PERSISTENT;
CREATE UNIQUE INDEX component_instances_default ON component_instances (g_default_kind);

CREATE TABLE component_grants (
    instance_id   VARCHAR(191) NOT NULL,
    subject_kind  VARCHAR(191) NOT NULL CHECK (subject_kind IN ('workspace', 'project', 'user')),
    subject_id    VARCHAR(191) NOT NULL,
    created_at    BIGINT NOT NULL,
    PRIMARY KEY (instance_id, subject_kind, subject_id),
    FOREIGN KEY (instance_id) REFERENCES component_instances (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_nopad_bin;

-- The outbox. AUTOINCREMENT so a seq is never reused, even after pruning the newest rows.
CREATE TABLE events (
    seq         BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
    topic       VARCHAR(191) NOT NULL,
    kind        LONGTEXT NOT NULL,
    subject_id  LONGTEXT NOT NULL DEFAULT '',
    actor_id    LONGTEXT NOT NULL DEFAULT '',
    time        BIGINT NOT NULL,
    payload     LONGTEXT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_nopad_bin;
CREATE INDEX events_topic ON events (topic, seq);
CREATE INDEX events_time ON events (time);

CREATE TABLE jobs (
    id                VARCHAR(191) PRIMARY KEY,
    kind              VARCHAR(191) NOT NULL,
    args              LONGTEXT,
    state             VARCHAR(191) NOT NULL CHECK (state IN ('pending', 'running', 'succeeded', 'failed', 'cancelled')),
    priority          BIGINT NOT NULL DEFAULT 0,
    run_at            BIGINT NOT NULL,
    attempt           BIGINT NOT NULL DEFAULT 0,
    max_attempts      BIGINT NOT NULL CHECK (max_attempts >= 1),
    unique_key        VARCHAR(191) NOT NULL DEFAULT '',
    lease_owner       LONGTEXT NOT NULL DEFAULT '',
    lease_until       BIGINT,
    cancel_requested  BIGINT NOT NULL DEFAULT 0,
    last_error        LONGTEXT NOT NULL DEFAULT '',
    created_at        BIGINT NOT NULL,
    updated_at        BIGINT NOT NULL,
    finished_at       BIGINT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_nopad_bin;
CREATE INDEX jobs_runnable ON jobs (state, run_at);
CREATE INDEX jobs_kind ON jobs (kind, id);
CREATE INDEX jobs_finished ON jobs (finished_at);
ALTER TABLE jobs ADD COLUMN g_unique_key VARCHAR(191) AS (CASE WHEN unique_key <> '' AND state IN ('pending', 'running') THEN unique_key END) PERSISTENT;
CREATE UNIQUE INDEX jobs_unique ON jobs (g_unique_key);

CREATE TABLE config_overrides (
    scope       VARCHAR(191) NOT NULL,
    scope_id    VARCHAR(191) NOT NULL DEFAULT '',
    "key"         VARCHAR(255) NOT NULL,
    value       LONGTEXT NOT NULL,
    updated_by  LONGTEXT NOT NULL DEFAULT '',
    updated_at  BIGINT NOT NULL,
    PRIMARY KEY (scope, scope_id, "key")
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_nopad_bin;

-- +goose Down
DROP TABLE config_overrides;
DROP TABLE jobs;
DROP TABLE events;
DROP TABLE component_grants;
DROP TABLE component_instances;
DROP TABLE deployment_transitions;
DROP TABLE deployments;
DROP TABLE changesets;
DROP TABLE revisions;
DROP TABLE environments;
DROP TABLE canvas_positions;
DROP TABLE projects;
DROP TABLE memberships;
DROP TABLE workspaces;
DROP TABLE tokens;
DROP TABLE sessions;
DROP TABLE users;
DROP TABLE instance;
DROP TABLE kild_store_lock;


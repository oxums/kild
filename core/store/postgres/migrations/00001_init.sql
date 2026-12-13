-- Kild system database, Postgres dialect: the twin of core/store/sqlite/migrations
-- with the same version numbers (the parity test checks every table and column).
-- Times are BIGINT Unix milliseconds (UTC). JSON is TEXT and never queried inside.
-- Text is COLLATE "C" (byte order, like SQLite's BINARY), so ordering and cursor
-- pagination match SQLite exactly.
-- Migrations follow expand-then-contract: add columns and tables first, drop
-- them only in a later release, so the previous binary still runs.

-- +goose Up
CREATE TABLE instance (
    id                  TEXT COLLATE "C" PRIMARY KEY,
    name                TEXT COLLATE "C" NOT NULL,
    setup_token_hash    TEXT COLLATE "C" NOT NULL DEFAULT '',
    setup_completed_at  BIGINT,
    registration_open   BIGINT NOT NULL DEFAULT 0,
    created_at          BIGINT NOT NULL,
    updated_at          BIGINT NOT NULL
);

CREATE TABLE users (
    id                     TEXT COLLATE "C" PRIMARY KEY,
    email                  TEXT COLLATE "C" NOT NULL UNIQUE,
    name                   TEXT COLLATE "C" NOT NULL DEFAULT '',
    avatar_url             TEXT COLLATE "C" NOT NULL DEFAULT '',
    password_hash          TEXT COLLATE "C" NOT NULL DEFAULT '',
    role                   TEXT COLLATE "C" NOT NULL CHECK (role IN ('owner', 'admin', 'user')),
    personal_workspace_id  TEXT COLLATE "C" NOT NULL DEFAULT '',
    disabled_at            BIGINT,
    last_seen_at           BIGINT,
    created_at             BIGINT NOT NULL,
    updated_at             BIGINT NOT NULL
);

CREATE TABLE sessions (
    id            TEXT COLLATE "C" PRIMARY KEY,
    user_id       TEXT COLLATE "C" NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    token_hash    TEXT COLLATE "C" NOT NULL UNIQUE,
    ip            TEXT COLLATE "C" NOT NULL DEFAULT '',
    user_agent    TEXT COLLATE "C" NOT NULL DEFAULT '',
    created_at    BIGINT NOT NULL,
    last_seen_at  BIGINT NOT NULL,
    expires_at    BIGINT NOT NULL
);
CREATE INDEX sessions_user ON sessions (user_id);
CREATE INDEX sessions_expires ON sessions (expires_at);

CREATE TABLE tokens (
    id              TEXT COLLATE "C" PRIMARY KEY,
    type            TEXT COLLATE "C" NOT NULL,
    name            TEXT COLLATE "C" NOT NULL DEFAULT '',
    user_id         TEXT COLLATE "C" NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    environment_id  TEXT COLLATE "C" NOT NULL DEFAULT '',
    scopes          TEXT COLLATE "C" NOT NULL DEFAULT '[]',
    hash            TEXT COLLATE "C" NOT NULL UNIQUE,
    hint            TEXT COLLATE "C" NOT NULL DEFAULT '',
    created_at      BIGINT NOT NULL,
    expires_at      BIGINT NOT NULL,
    last_used_at    BIGINT,
    last_used_ip    TEXT COLLATE "C" NOT NULL DEFAULT '',
    revoked_at      BIGINT
);
CREATE INDEX tokens_user ON tokens (user_id);

CREATE TABLE workspaces (
    id          TEXT COLLATE "C" PRIMARY KEY,
    name        TEXT COLLATE "C" NOT NULL,
    slug        TEXT COLLATE "C" NOT NULL UNIQUE,
    personal    BIGINT NOT NULL DEFAULT 0,
    created_at  BIGINT NOT NULL,
    updated_at  BIGINT NOT NULL
);

-- scope_id points at a workspace or a project; rows are removed with them in code.
CREATE TABLE memberships (
    scope       TEXT COLLATE "C" NOT NULL CHECK (scope IN ('workspace', 'project')),
    scope_id    TEXT COLLATE "C" NOT NULL,
    user_id     TEXT COLLATE "C" NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    role        TEXT COLLATE "C" NOT NULL,
    created_at  BIGINT NOT NULL,
    PRIMARY KEY (scope, scope_id, user_id)
);
CREATE INDEX memberships_user ON memberships (user_id);

CREATE TABLE projects (
    id            TEXT COLLATE "C" PRIMARY KEY,
    workspace_id  TEXT COLLATE "C" NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
    name          TEXT COLLATE "C" NOT NULL,
    description   TEXT COLLATE "C" NOT NULL DEFAULT '',
    icon          TEXT COLLATE "C" NOT NULL DEFAULT '{}',
    created_at    BIGINT NOT NULL,
    updated_at    BIGINT NOT NULL
);
CREATE INDEX projects_workspace ON projects (workspace_id, id);

-- Canvas layout, per project and outside the revision chain so dragging never makes a revision.
CREATE TABLE canvas_positions (
    project_id   TEXT COLLATE "C" NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
    resource_id  TEXT COLLATE "C" NOT NULL,
    x            DOUBLE PRECISION NOT NULL,
    y            DOUBLE PRECISION NOT NULL,
    updated_at   BIGINT NOT NULL,
    PRIMARY KEY (project_id, resource_id)
);

CREATE TABLE environments (
    id             TEXT COLLATE "C" PRIMARY KEY,
    project_id     TEXT COLLATE "C" NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
    name           TEXT COLLATE "C" NOT NULL,
    protected      BIGINT NOT NULL DEFAULT 0,
    protection     TEXT COLLATE "C" NOT NULL DEFAULT 'null',
    head_revision  BIGINT NOT NULL DEFAULT 0,
    created_at     BIGINT NOT NULL,
    updated_at     BIGINT NOT NULL,
    UNIQUE (project_id, name)
);

CREATE TABLE revisions (
    environment_id  TEXT COLLATE "C" NOT NULL REFERENCES environments (id) ON DELETE CASCADE,
    number          BIGINT NOT NULL,
    document        TEXT COLLATE "C" NOT NULL,
    message         TEXT COLLATE "C" NOT NULL DEFAULT '',
    author_id       TEXT COLLATE "C" NOT NULL DEFAULT '',
    changeset_id    TEXT COLLATE "C" NOT NULL DEFAULT '',
    created_at      BIGINT NOT NULL,
    PRIMARY KEY (environment_id, number)
);

CREATE TABLE changesets (
    id                TEXT COLLATE "C" PRIMARY KEY,
    environment_id    TEXT COLLATE "C" NOT NULL REFERENCES environments (id) ON DELETE CASCADE,
    base_revision     BIGINT NOT NULL,
    state             TEXT COLLATE "C" NOT NULL CHECK (state IN ('draft', 'applied', 'discarded')),
    message           TEXT COLLATE "C" NOT NULL DEFAULT '',
    author_id         TEXT COLLATE "C" NOT NULL DEFAULT '',
    patches           TEXT COLLATE "C" NOT NULL DEFAULT '[]',
    applied_revision  BIGINT NOT NULL DEFAULT 0,
    created_at        BIGINT NOT NULL,
    updated_at        BIGINT NOT NULL
);
CREATE INDEX changesets_env ON changesets (environment_id, state);
CREATE UNIQUE INDEX changesets_one_draft ON changesets (environment_id, author_id) WHERE state = 'draft';

CREATE TABLE deployments (
    id              TEXT COLLATE "C" PRIMARY KEY,
    environment_id  TEXT COLLATE "C" NOT NULL REFERENCES environments (id) ON DELETE CASCADE,
    resource_id     TEXT COLLATE "C" NOT NULL,
    revision        BIGINT NOT NULL,
    state           TEXT COLLATE "C" NOT NULL,
    step            TEXT COLLATE "C" NOT NULL DEFAULT '',
    attempt         BIGINT NOT NULL DEFAULT 0,
    lease_owner     TEXT COLLATE "C" NOT NULL DEFAULT '',
    lease_until     BIGINT,
    snapshot        TEXT COLLATE "C",
    image_digest    TEXT COLLATE "C" NOT NULL DEFAULT '',
    message         TEXT COLLATE "C" NOT NULL DEFAULT '',
    triggered_by    TEXT COLLATE "C" NOT NULL DEFAULT '',
    rollback_of     TEXT COLLATE "C" NOT NULL DEFAULT '',
    created_at      BIGINT NOT NULL,
    updated_at      BIGINT NOT NULL,
    finished_at     BIGINT
);
CREATE INDEX deployments_resource ON deployments (environment_id, resource_id, id);
CREATE INDEX deployments_unfinished ON deployments (state) WHERE finished_at IS NULL;

CREATE TABLE deployment_transitions (
    id             BIGSERIAL PRIMARY KEY,
    deployment_id  TEXT COLLATE "C" NOT NULL REFERENCES deployments (id) ON DELETE CASCADE,
    from_state     TEXT COLLATE "C" NOT NULL,
    to_state       TEXT COLLATE "C" NOT NULL,
    step           TEXT COLLATE "C" NOT NULL DEFAULT '',
    message        TEXT COLLATE "C" NOT NULL DEFAULT '',
    actor_id       TEXT COLLATE "C" NOT NULL DEFAULT '',
    at             BIGINT NOT NULL
);
CREATE INDEX deployment_transitions_dep ON deployment_transitions (deployment_id, id);

CREATE TABLE component_instances (
    id              TEXT COLLATE "C" PRIMARY KEY,
    kind            TEXT COLLATE "C" NOT NULL,
    component       TEXT COLLATE "C" NOT NULL,
    version         TEXT COLLATE "C" NOT NULL DEFAULT '',
    name            TEXT COLLATE "C" NOT NULL,
    config          TEXT COLLATE "C",
    config_version  BIGINT NOT NULL DEFAULT 0,
    node_id         TEXT COLLATE "C" NOT NULL DEFAULT '',
    is_default      BIGINT NOT NULL DEFAULT 0,
    created_at      BIGINT NOT NULL,
    updated_at      BIGINT NOT NULL
);
CREATE INDEX component_instances_kind ON component_instances (kind, id);
CREATE UNIQUE INDEX component_instances_default ON component_instances (kind) WHERE is_default = 1;

CREATE TABLE component_grants (
    instance_id   TEXT COLLATE "C" NOT NULL REFERENCES component_instances (id) ON DELETE CASCADE,
    subject_kind  TEXT COLLATE "C" NOT NULL CHECK (subject_kind IN ('workspace', 'project', 'user')),
    subject_id    TEXT COLLATE "C" NOT NULL,
    created_at    BIGINT NOT NULL,
    PRIMARY KEY (instance_id, subject_kind, subject_id)
);

-- The outbox. AUTOINCREMENT so a seq is never reused, even after pruning the newest rows.
CREATE TABLE events (
    seq         BIGSERIAL PRIMARY KEY,
    topic       TEXT COLLATE "C" NOT NULL,
    kind        TEXT COLLATE "C" NOT NULL,
    subject_id  TEXT COLLATE "C" NOT NULL DEFAULT '',
    actor_id    TEXT COLLATE "C" NOT NULL DEFAULT '',
    time        BIGINT NOT NULL,
    payload     TEXT COLLATE "C"
);
CREATE INDEX events_topic ON events (topic, seq);
CREATE INDEX events_time ON events (time);

CREATE TABLE jobs (
    id                TEXT COLLATE "C" PRIMARY KEY,
    kind              TEXT COLLATE "C" NOT NULL,
    args              TEXT COLLATE "C",
    state             TEXT COLLATE "C" NOT NULL CHECK (state IN ('pending', 'running', 'succeeded', 'failed', 'cancelled')),
    priority          BIGINT NOT NULL DEFAULT 0,
    run_at            BIGINT NOT NULL,
    attempt           BIGINT NOT NULL DEFAULT 0,
    max_attempts      BIGINT NOT NULL CHECK (max_attempts >= 1),
    unique_key        TEXT COLLATE "C" NOT NULL DEFAULT '',
    lease_owner       TEXT COLLATE "C" NOT NULL DEFAULT '',
    lease_until       BIGINT,
    cancel_requested  BIGINT NOT NULL DEFAULT 0,
    last_error        TEXT COLLATE "C" NOT NULL DEFAULT '',
    created_at        BIGINT NOT NULL,
    updated_at        BIGINT NOT NULL,
    finished_at       BIGINT
);
CREATE INDEX jobs_runnable ON jobs (state, run_at) WHERE state IN ('pending', 'running');
CREATE INDEX jobs_kind ON jobs (kind, id);
CREATE INDEX jobs_finished ON jobs (finished_at) WHERE finished_at IS NOT NULL;
CREATE UNIQUE INDEX jobs_unique ON jobs (unique_key) WHERE unique_key <> '' AND state IN ('pending', 'running');

CREATE TABLE config_overrides (
    scope       TEXT COLLATE "C" NOT NULL,
    scope_id    TEXT COLLATE "C" NOT NULL DEFAULT '',
    key         TEXT COLLATE "C" NOT NULL,
    value       TEXT COLLATE "C" NOT NULL,
    updated_by  TEXT COLLATE "C" NOT NULL DEFAULT '',
    updated_at  BIGINT NOT NULL,
    PRIMARY KEY (scope, scope_id, key)
);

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


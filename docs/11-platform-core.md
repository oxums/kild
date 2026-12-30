# Platform core

The features every resource relies on, whatever components are mounted.

## Variables

### Model

- **Service variables** belong to one resource in one environment.
- **Shared variables** belong to an environment and are attached to services as references.
- **Reference syntax** follows Railway so templates port over: `${{ shared.KEY }}`, `${{ service.VAR }}`, `${{ VAR }}` for the same service. References can be mixed with plain text.
- **Platform-provided variables**: set by Kild on every build and deployment. The full list is in "Platform-provided variables" below.
- **Template functions**: `${{ secret(length, alphabet) }}` and `${{ randomInt(min, max) }}`. They run once when the template is deployed and the result is stored.
- **Sealed variables** are write-only. No API, UI or CLI call returns their value. They are not copied to PR or duplicated environments.
- **Scope flag**: each variable is available at build time, at run time, or both (the default). Build-time secrets are passed as secret mounts so they never land in image layers.

### Platform-provided variables (D25)

Kild adds these to every service, function, cron job and sandbox, with no setup. Each has a `KILD_` name and, where Railway has an equivalent, the `RAILWAY_` name as an alias so Railway apps and templates run unchanged.

**Identity** (build and run time)

| Variable | Railway alias | Value |
|---|---|---|
| `KILD` | | Always `1`. Lets code detect that it runs on Kild |
| `KILD_PROJECT_NAME`, `KILD_PROJECT_ID` | `RAILWAY_PROJECT_NAME`, `RAILWAY_PROJECT_ID` | The project the service belongs to |
| `KILD_ENVIRONMENT_NAME`, `KILD_ENVIRONMENT_ID` | `RAILWAY_ENVIRONMENT_NAME`, `RAILWAY_ENVIRONMENT_ID` | The environment of this service instance |
| `KILD_SERVICE_NAME`, `KILD_SERVICE_ID` | `RAILWAY_SERVICE_NAME`, `RAILWAY_SERVICE_ID` | The service |
| `KILD_ARCHITECTURE` | | `amd64`, `arm64` or `riscv64` |
| `KILD_VERSION` | | The Kild version running the instance |

**Networking** (build and run time)

| Variable | Railway alias | Value |
|---|---|---|
| `KILD_PUBLIC_DOMAIN` | `RAILWAY_PUBLIC_DOMAIN` | The service's primary public domain, automatic or custom. Absent when the service has none |
| `KILD_PRIVATE_DOMAIN` | `RAILWAY_PRIVATE_DOMAIN` | The private DNS name, `<service>.internal` |
| `KILD_TCP_PROXY_DOMAIN`, `KILD_TCP_PROXY_PORT` | `RAILWAY_TCP_PROXY_DOMAIN`, `RAILWAY_TCP_PROXY_PORT` | Public host and port of the service's TCP port, when it has one |
| `KILD_TCP_APPLICATION_PORT` | `RAILWAY_TCP_APPLICATION_PORT` | The internal port that TCP port forwards to |
| `PORT` | | The service's HTTP port, when the user has not set `PORT` |

**Deployment** (run time only)

| Variable | Railway alias | Value |
|---|---|---|
| `KILD_DEPLOYMENT_ID` | `RAILWAY_DEPLOYMENT_ID` | The deployment |
| `KILD_REPLICA_ID`, `KILD_REPLICA_INDEX` | `RAILWAY_REPLICA_ID` | This replica's id, and its number starting at 1 |
| `KILD_REPLICA_REGION` | `RAILWAY_REPLICA_REGION` | The region of the node the replica runs on. Not set when that node has none |
| `KILD_VOLUME_NAME`, `KILD_VOLUME_MOUNT_PATH` | `RAILWAY_VOLUME_NAME`, `RAILWAY_VOLUME_MOUNT_PATH` | The attached volume. With several volumes, the first one; all of them are listed in `KILD_VOLUMES` as JSON |

**Source** (build and run time, when the deployment came from git)

| Variable | Railway alias | Value |
|---|---|---|
| `KILD_GIT_COMMIT_SHA`, `KILD_GIT_COMMIT_MESSAGE`, `KILD_GIT_AUTHOR` | `RAILWAY_GIT_COMMIT_SHA`, `RAILWAY_GIT_COMMIT_MESSAGE`, `RAILWAY_GIT_AUTHOR` | The deployed commit |
| `KILD_GIT_BRANCH` | `RAILWAY_GIT_BRANCH` | The branch |
| `KILD_GIT_REPO_OWNER`, `KILD_GIT_REPO_NAME` | `RAILWAY_GIT_REPO_OWNER`, `RAILWAY_GIT_REPO_NAME` | The repository |
| `KILD_GIT_PR_NUMBER` | | Set in PR environments |

**Telemetry** (run time): `OTEL_EXPORTER_OTLP_ENDPOINT`, `OTEL_SERVICE_NAME` and `OTEL_RESOURCE_ATTRIBUTES`, described in [09-observability.md](09-observability.md).

Rules:

- **In the dashboard**: a collapsed section under the service's variables, "N variables added by Kild", listing each one with a one-line description, its current value and a **Reference** button. None of them is secret, so values are shown.
- **Referencing**: they work in references like any other variable, for example `${{ api.KILD_PRIVATE_DOMAIN }}` from another service. This is how one service finds another's address without anyone typing it.
- **Reserved prefix**: users cannot define a variable starting with `KILD_`. A user-defined `PORT` or `RAILWAY_*` variable wins over the one Kild would set.
- **Railway aliases** are on by default and can be switched off per project.
- **Builds**: build-time values are offered as build arguments. BuildKit only rebuilds for an argument the Dockerfile actually declares, so a new commit SHA does not throw away the cache for builds that never use it.
- **Frozen per deployment**, like every other variable. When a value changes (a domain is added, a service is renamed), dependents are marked stale and a redeploy is offered.

### Resolution engine

1. Parse each value into literals, references and function calls.
2. Build a dependency graph over (environment, resource, key). A cycle is rejected when the user saves, with the cycle path shown.
3. Lookup order: environment override, service, shared, platform-provided.
4. Resolve when a deployment is created and freeze the result on the deployment, so a rollback reproduces exactly.
5. When an upstream value changes, mark dependent services stale, stage a change and offer a redeploy. Never restart them silently.

A preview endpoint returns resolved values with sealed ones masked. The same graph powers autocomplete in the editor.

Catalog: `GET /v1/environments/{id}/variables/catalog` lists everything a value can reference (resources' variables, exports and platform values, shared variables, functions), for editors' autocomplete.

### Autofill

- **Suggested variables**: scan `.env.example`, other `.env.*` files, Compose files and common framework defaults in the repository, and offer one-click import.
- **Wiring**: a database template exports variables such as `DATABASE_URL`. When a service appears to need one, Kild offers to connect it. Until templates declare their exports, a temporary table keyed by image name (postgres, mysql/mariadb, redis/valkey, mongo) provides them.
- **Canvas edges** are a view of references. Drawing an edge opens the wiring dialog and writes the references; removing the last reference removes the edge.
- **Editors**: a table view and a raw `.env` or JSON editor, bulk paste, diff, reveal with confirmation.

`${{ }}` also appears in GitHub Actions files. Kild only resolves it in variable values, never in repository files.

## Environments and staged changes

- Each environment is a complete, isolated copy of the project's resources with its own variables and network.
- **Duplicate** creates a new environment whose contents arrive staged. **Sync** shows a diff between two environments (new, edited, removed) and stages the chosen parts.
- **PR environments**: see [07-build-and-source.md](07-build-and-source.md).
- **Protected environments**: only named roles may change variables, deploy manually or open a shell. Optionally, changes need approval.

**Staged changes** are central to the interface. Every edit lands in a changeset; staged items are highlighted on the canvas; a bar shows the count with "Review" and "Deploy". Review shows old and new values and lets individual changes be discarded. A commit message goes to the activity feed. "Apply without redeploying" is available. Networking changes are staged too, which Railway does not do.

## Infrastructure as code

- The source of truth is the environment document, a JSON document with a published JSON Schema.
- The default file is `.kild/project.yaml`, which maps one-to-one to that JSON. Editors get autocomplete from the schema.
- Environment-specific overrides live under `environments.<name>`, and `pr` applies to PR environments.

| Command | Behaviour |
|---|---|
| `kild plan` | Read-only diff. Exit code 2 when there are changes. `--json` and `--out` for CI |
| `kild apply` | Re-plans, refuses a stale plan, and needs `--confirm-destructive` to delete anything (D8) |
| `kild pull` | Exports the live environment to a file, with secrets as placeholders |

Two-way sync:

- A push to the tracked branch runs plan and apply.
- A UI edit becomes a changeset that can be exported or opened as a pull request against the file.
- Drift is the difference between the file at the branch head and the live revision, shown as a banner.
- An environment can be marked "managed by git", which makes the UI read-only for it.

Partial ownership lets several repositories each manage their own resources in one project. A TypeScript SDK that emits the same JSON follows later. Railway's `railway.json` and `railway.toml` are supported as an import format only.

## Authentication

Core, not a component.

- Local accounts with Argon2id password hashes, passkeys and one-time codes with recovery codes.
- Browser sessions are server-side: an opaque cookie with the session in the database, so sessions can be revoked at once.
- **First admin**: the installer prints a one-time setup link with a token. Whoever opens it first becomes the owner, and registration then closes. There is no "first to register wins" window.
- Invites are single-use, expiring links tied to a role.
- **Single sign-on**: any OpenID Connect provider with discovery, plus GitHub. Optional group-to-role mapping and an "SSO only" mode.

## Permissions

Plain tables and one function, `can(subject, action, resource)`, which is the only place a permission is decided and is called at the data-access layer. Most security advisories in comparable tools were missing per-team checks.

| Level | Roles |
|---|---|
| Instance | owner, admin, user |
| Workspace | admin, member, deployer, viewer |
| Project | owner, editor, deployer, viewer; overrides the workspace role |
| Environment | a `protected` flag with a list of who may act |

- **Component grants**: a table of (component instance, subject). No rows means everyone may use the instance; otherwise only the listed workspaces, projects or users. This is how "only some people may use the microVM backend" or "only this project uses the paid R2 account" is expressed. Admins also mark one instance per kind as the default.
- **Quotas** per instance, workspace, user and project: CPU, memory, disk, services, replicas, volumes, build minutes. The tightest limit wins. Checked when a deployment is admitted.
- Every user has a personal workspace. The brief's Admin and User map to the instance roles.

## Secrets at rest

- Envelope encryption: each project has a data key; the instance master key encrypts the data keys.
- The master key lives in a file outside the database, or comes from an environment variable or a systemd credential.
- Each ciphertext is bound to its project, environment and name, so values cannot be swapped between rows, and carries a key id so the master key can be rotated by rewrapping.
- The answers kept for a repeated request (`Idempotency-Key`) are encrypted with the instance's data key: many of them show a secret, once.
- Losing the master key loses every secret. The setup wizard requires downloading a recovery copy.
- The secret store is an internal interface with one local implementation. External stores (OpenBao or Vault, a cloud KMS) are the reason to promote it to a component kind later.
- **Redaction**: known secret values, and their JSON, Base64 and URL-encoded forms, are masked in log streams, build output, errors and notifications. In logs, and in what services send over OpenTelemetry, known are the values in the environment's variables now and those each running deployment was made with, until it ends (`core/api/telemetry.go`). A value over several lines is also masked line by line. Values shorter than `logs.share.redact.min_length` (4), `true` and `false` are skipped, and so are small numbers and plain addresses in a variable that only its name makes a secret (`TOKEN_EXPIRY=3600`, `AUTH_URL=https://example.com`). Secrets transformed in another way cannot be caught, and the docs say so.

## API

- REST with OpenAPI 3.1 generated from the Go handlers. The spec is the single source for the TypeScript client, the CLI, the MCP tools and the docs. CI fails if generated code drifts.
- Conventions: cursor pagination, an `Idempotency-Key` header on every POST, ETags with `If-Match` for optimistic concurrency, and RFC 9457 problem responses whose errors are readable by people and by agents.
- **One operation registry** drives the REST routes, the CLI commands, the MCP tools and the webhook event types. Components register their operations and schemas into it.

### Realtime

- `GET /v1/events?topics=…&cursor=…`: one multiplexed server-sent event stream backed by the event log. Sequence numbers let a client resume after a disconnect; if the gap is too old the server tells the client to refetch.
- Logs are separate streams with a `fromSeq` parameter, so they cannot starve status events.
- Terminals use WebSocket.

### Tokens

| Type | Use |
|---|---|
| Personal access token | Scoped, with an expiry |
| Project token | Bound to one environment; for CI |
| OAuth token | MCP clients and third-party apps |
| Federated token | Short-lived, exchanged for an OpenID Connect token from GitHub Actions or any issuer; trust rules match on claims |

Format `kild_<type>_<random>_<checksum>` so secret scanners can recognise it. Only a hash is stored. Created, last-used and address are recorded. Expiry is mandatory, with a maximum the admin sets.

P2 (D54): a project token may also bind a whole project, and a deploy token (`dep`) binds one environment and may only read and deploy. `POST /v1/me/tokens/{id}/rotate` swaps the secret with a grace period; owners get a `token.expiring` notification `tokens.expiry.warn_days` before expiry. Federation: `GET|POST /v1/projects/{id}/token-trusts` (+ `/{trustId}`, `/test` dry run) and the public RFC 8693 `POST /v1/tokens/exchange`; in CI, `kild auth exchange` or just `KILD_TRUST_ID` (see `examples/ci/github-actions-oidc.yml`).

### Outgoing webhooks

- Signed following the Standard Webhooks specification. Railway's are unsigned.
- Retries with backoff over about a day, a delivery log with redeliver and test buttons, and automatic pause after sustained failure.
- Discord and Slack formatting chosen automatically from the URL.
- Events: deployment state changes, crashes, alerts, volume usage, backups, component health.
- Built in P2 (`core/webhooks`): a dispatcher follows the event log with a persisted cursor and creates deliveries, their first job and the new cursor in one transaction (no loss, no double fan-out). Event types: `deployment.created|building|deploying|live|paused|failed|crashed|removed|cancelled` (from deployment states), `sleep.asleep.auto|manual` and `sleep.awake.auto|manual` (by itself or by hand, D461; a wake is not `deployment.live`, and subscriptions to the old `deployment.sleeping` read as `sleep.asleep.*`), `changeset.applied`, `environment.created|deleted`, `webhook.test`, plus every notification type (`notify.Events()`); subscriptions take exact types, `group.*` or `*`, optionally limited to environments. Retries follow Svix's schedule (`webhooks.retry.schedule`, default 5s, 5m, 30m, 2h, 5h, 10h, 10h); 429/503 `Retry-After` is honoured up to `webhooks.retry.after_cap`; 410 Gone pauses the endpoint; an endpoint failing every attempt for `webhooks.pause.after` (5 days) is paused and the project gets `webhook.paused`. Secrets are sealed per project; rotation keeps the previous secret signing for `webhooks.secret.rotation_overlap` (24h). API under `/v1/projects/{id}/webhooks`, `/v1/webhooks/…`, `/v1/webhook-deliveries/…`; CLI `kild webhooks` (with `verify` and a local `listen` receiver).

## CLI

One binary, the same as the server.

| Command | Purpose |
|---|---|
| `kild link [id] [url]`, `kild instances`, `kild default`, `kild remove` | Link instances (browser sign-in, D182); `kild <id> <command>` runs on one (D184) |
| `kild login`, `kild logout` | Sign in to a linked instance again; sign out |
| `kild attach`, `kild detach`, `kild up` | Attach a directory to a service; deploy it |
| `kild logs`, `kild status` | |
| `kild run -- <cmd>` | Run a local command with the service's variables |
| `kild shell`, `kild ssh` | Open a shell in a workload |
| `kild connect <database>` | Open a database client through a tunnel |
| `kild forward <service> <port>` | Port-forward a private service |
| `kild variables`, `kild volume`, `kild bucket`, `kild cron`, `kild sandbox` | |
| `kild plan`, `kild apply`, `kild pull` | Infrastructure as code |
| `kild mcp`, `kild setup agent`, `kild agent task` | AI surfaces |
| `kild conformance`, `kild doctor` | Component testing; host diagnostics |
| `kild admin export`, `kild admin import`, `kild admin update` | Instance management |

## Platform feature flags

Opt-in toggles for unfinished platform features, per instance, workspace or user (D6). A flag service for users' own apps is offered later as a template (flagd or Flipt) with the OpenFeature variables injected automatically.

Built in P3 (D100) for the instance and projects (workspace and user scopes are not built):

- Flags are declared in Go: `flags.Define("assistant", false, flags.Experimental, "AI assistant", "…")` makes the config entry `flags.assistant`; `flags.Adopt(sandbox.SetEnabled, flags.Beta)` lists an existing gate. Code asks `flags.Assistant.OnFor(resolver, projectID)`.
- The flag list in the API, CLI, dashboard and the settings docs is generated from those declarations, each with its stage (experimental, beta, stable).
- A project's override wins over the instance value; Reset makes it inherit again. A value fixed by an env var or the config file shows what fixes it and can't be changed through the API.
- `GET /v1/flags?projectId=`, `PUT /v1/flags/{key}`, `DELETE /v1/flags/{key}`; `kild flags`, `kild flags on|off|reset <key> [--project <id>]`; the Feature flags page (`/flags`, also in the command palette). Changes are audited and published live.

## Railway parity summary

| Feature | Where | Phase |
|---|---|---|
| Variables, references, sealed, suggested | This file | P1 |
| Staged changes | This file | P1 |
| Auto building, git integration, external registries | [07](07-build-and-source.md) | P1 |
| Healthchecks, restart policy, teardown, custom start command, resource limits | [03](03-architecture.md), [05](05-runtime-backends.md) | P1 |
| Private networks, automatic domains | [06](06-networking.md) | P1 |
| Deploy, build and HTTP logs, metrics | [09](09-observability.md) | P1 |
| Canvas with connections and groups | [12](12-ui-ux.md) | P1 |
| Environments, PR environments, watch paths, root directory, wait for CI | This file, [07](07-build-and-source.md) | P2 |
| Multi-user, roles, quotas | This file | P2 (model in P0) |
| Database templates, explorer, pooling, extensions | [08](08-data-and-storage.md) | P2 |
| Buckets, volumes, backups | [08](08-data-and-storage.md), [05](05-runtime-backends.md) | P2 |
| Serverless mode, cron jobs, pre-deploy command | [06](06-networking.md), [10](10-functions-sandboxes-ai.md) | P2 |
| TCP port assignment | [06](06-networking.md) | P2 |
| Web terminal and SSH | [06](06-networking.md) | P2 |
| API and tokens, webhooks | This file | P2 |
| Infrastructure as code | This file | P2 |
| Tracing and OpenTelemetry export | [09](09-observability.md) | P2 |
| Replicas | [03](03-architecture.md) | P2 single node, P4 across nodes |
| Templates | [08](08-data-and-storage.md) | P2 |
| Functions, sandboxes, agents | [10](10-functions-sandboxes-ai.md) | P3 |
| Platform feature flags | This file | P3 |
| Extensible components: drop-in packages, native libraries, support tiers | [04](04-component-system.md) | P3 |
| Database high availability | [08](08-data-and-storage.md) | P4 |
| Several instances on one page | [36](36-p4b-build.md) | P4 |
| Multi-region | [03](03-architecture.md), [06](06-networking.md) | P4 |
| Virtual machines | [05](05-runtime-backends.md) | P4 |

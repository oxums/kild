# Builds, build cache, registry and sources

## Flow

```mermaid
flowchart LR
    src["source (g/*)"] --> b["builder (b/*)"] --> reg[registry] --> c["backend (c/*)"]
    bc["build cache (bc/*)"] --> b
```

A builder's output is always an OCI image in a registry. Any backend on any node can then pull it. Builders do not "attach to a backend".

## Builders (`b/*`)

### Contract

| Call | Purpose |
|---|---|
| `Detect(source) → Plan` | Which builder fits, the detected language and version, start command, ports, steps, warnings. Shown to the user before the first build, with every field editable |
| `Build(request) → stream` | Structured log events per step, then a result |
| `Cancel` | |

- **Build request**: source (git URL, ref and commit, or an uploaded archive), root directory, config path, build arguments, secrets (always as secret mounts, never as build arguments), cache descriptors from the build cache component, platforms, resource limits.
- **Build result**: image reference and digest, platforms, size, detected start command, exposed ports, user, the plan, optional provenance and SBOM.

Watch paths are evaluated before the builder is called. The builder is only invoked when a build is actually needed.

### Components

| Component | What it does | Phase |
|---|---|---|
| `b/dockerfile` | Builds a Dockerfile with BuildKit | P1 |
| `b/railpack` | Zero-config builds. Railpack produces a BuildKit build graph; its `prepare` step is our `Detect` | P1 |
| `b/gh` | Uses what a GitHub Actions workflow built (below) | P2 |
| `b/nixpacks` | Legacy only. Selected when a `nixpacks.toml` exists or the user asks. Nixpacks is in maintenance mode | P3 |
| `b/cnb` | Cloud Native Buildpacks, for Heroku-style and Java users | Not scheduled |
| `b/static` | Not needed as a component: Railpack's static provider covers static sites | n/a |

Auto-detection order: a Dockerfile present means `b/dockerfile`; otherwise `b/railpack`. The user can always override.

`b/dockerfile`, `b/railpack` and `b/nixpacks` share one BuildKit daemon pool owned by the builder host. BuildKit runs as a daemon reached over its client API, which also makes remote build nodes straightforward later. The Railpack frontend version is pinned per Kild release for reproducible builds.

### `b/gh`: deploy what GitHub Actions built

The build happens in the user's GitHub workflow. Kild takes the artifact that workflow uploaded and runs an executable from it.

**Configuration (per resource)**

| Field | Meaning |
|---|---|
| `workflow` | Workflow file name or display name, for example `build.yml` |
| `artifact` | Name of the uploaded artifact. Optional when the run has exactly one. Supports `{arch}` for per-architecture artifacts |
| `executable` | Path of the executable inside the artifact |
| `args` | Optional arguments |
| `branch` | Branch to follow; defaults to the environment's branch |
| `baseImage` | Optional. By default Kild inspects the executable: statically linked gets a minimal static base, dynamically linked gets a slim glibc base |
| `port` | Optional; otherwise taken from `PORT` |

**What happens**

1. A push triggers the workflow on GitHub.
2. Kild learns the run finished by polling the run (every 10 s by default). Waking a waiting build early from the `workflow_run` webhook is not in P2; polling gives the same result a few seconds later.
3. If the run succeeded for the followed branch's head commit, Kild lists the run's artifacts and downloads the named one through the Actions API. The GitHub App needs `actions: read`.
4. It extracts the archive, marks the executable as executable (artifact archives do not keep file modes), and reads its ELF header for architecture and linkage. `{arch}` in the artifact name is filled with the service's architecture (D12), and an executable built for a different architecture fails the build with a clear message.
5. It assembles an OCI image directly: the artifact contents as one layer under `/app` on the base image, with the executable as the entrypoint. No Docker build and no BuildKit are involved, so this step takes seconds.
6. The image is pushed to the registry and deployed like any other.

**Consequences**

- A failed or cancelled run produces a Skipped deployment, so `b/gh` includes "wait for CI" by construction.
- Rollback never depends on GitHub: Kild keeps its own image, so artifact expiry on GitHub (90 days by default) does not matter.
- The deployment page links to the workflow run and shows its conclusion.
- `Detect` checks that the workflow exists, has an upload step and has a recent successful run, and proposes values for `artifact` and `executable` from that run. The proposals fill only what the service leaves empty (`core/build.PlanOptions`): `POST /v1/build/detect` returns them as `builderOptions` to save, and a build of a service without `ghWorkflow` or `ghExecutable` uses them and says so in its log.
- An artifact that is itself an image archive (the output of `docker save`) is loaded as the image as-is.
- Artifacts from fork pull requests are untrusted code and follow the fork policy in "PR environments" below.
- The same contract serves GitLab job artifacts and Forgejo Actions artifacts as `b/gl` and `b/fj` (below).

### `b/gl` and `b/fj`: deploy what GitLab CI or Forgejo Actions built

The same idea as `b/gh` for GitLab CI (`b/gl`, builder `gitlab`) and Forgejo or Gitea Actions (`b/fj`, builder `forgejo`, beta). Both run on one shared flow (`plugins/builder/internal/cibuild`, D299) over the shared artifact package (`plugins/builder/internal/artifact`, D216); each builder only speaks its forge's API.

**Configuration (per resource)**

| Field | `b/gl` | `b/fj` |
|---|---|---|
| Job or workflow | `glJob`: the CI job whose artifacts hold the app; `{arch}` allowed | `ghWorkflow`: the workflow file or name |
| Artifact | the job's artifacts archive | `ghArtifact`: the uploaded artifact's name; empty takes the run's only one |
| `ghExecutable`, `ghArgs`, `ghBaseImage` | as `b/gh` | as `b/gh` |

**Component settings (Setup › Components)**: `apiURL` (empty: `https://<repository host>/api/v4` or `/api/v1`), `token` (empty: the repository connection's token), `caCert` (PEM of a self-hosted server's certificate authority), `cancelOnAbort` (off), `streamLogs` and `logMaxKB`, `pollIntervalSeconds` and `pollMaxSeconds`, `runAppearSeconds`, `waitTimeoutSeconds`, `rateLimitMaxWaitSeconds`, `pipelinesConsidered`, `maxArtifactMB`, `maxExtractedMB`, `maxFiles`, the base images and the registry. `b/fj` also has `minVersion` (Forgejo, default 16.0) and `minGiteaVersion` (default 1.25). The instance setting `builders.fj.enabled` (off) gates `b/fj`; the feature flag `flags.forgebuild` (beta, on) gates both.

**Tokens, smallest that works**

| Forge | Read (default) | With `cancelOnAbort` |
|---|---|---|
| GitLab | project access token, `read_api`, role Reporter | `api`, role Developer |
| Forgejo, Gitea | `read:repository` | `write:repository` |

A refused token fails the build with the scope it needs and the page that makes one. An expired token says so (GitLab answers `401` for both).

**What happens**

1. The builder finds the run for the deployment's commit (or the branch's newest, when there is no commit): GitLab lists pipelines with `sha`, newest first, and takes the newest one whose job succeeded, else one still running; Forgejo and Gitea list Actions runs and filter on the commit and workflow.
2. A run still going is polled: every `pollIntervalSeconds`, half as long again each time nothing changes, up to `pollMaxSeconds`, back to the start on a change. A `429` waits for `Retry-After` or `RateLimit-Reset` (at most `rateLimitMaxWaitSeconds`); errors back off the same way and stop after `retryLimit` in a row. Each state change is one `[kild:ci]` log line (label, state, pipeline link, job link) that the deployment page shows as a card; the job's own log streams into the build log, resuming from what was already shown (GitLab: `Range` on the trace, else the bytes already seen are skipped).
3. A failed, cancelled or skipped run gives a Skipped deployment with the reason and the link. Artifacts that expired skip too, saying to run the pipeline again or keep artifacts longer (`artifacts:expire_in`).
4. The archive downloads with a size cap and, when the forge gives one, the announced size and digest checked; the token is only ever sent to the API's own host and scheme, never to the object storage a download redirects to, and an `https` URL is never followed to `http`.
5. From here it is `b/gh`: safe extraction, the ELF check, the image, the registry.

**Consequences**

- Aborting a deploy stops Kild's wait; with `cancelOnAbort` it also cancels the pipeline. A pipeline cancelled on the forge skips the deploy.
- Two deploys racing on one branch each read the run of their own commit, never each other's; neither cancels a pipeline unless `cancelOnAbort` is on.
- A job name that is not in the pipeline fails the build listing the jobs it has; a pipeline that succeeds but kept no artifacts fails saying to add `artifacts: paths:`. Builds run in the external CI, so the tool caches (`toolcache`) do not apply.
- `b/fj` asks `/api/v1/version` on connect: `X.Y.Z+gitea-A.B.C` is Forgejo, anything else Gitea. An older server is refused naming the minimum: Forgejo before 16.0 has no run artifact API (pull request #12140), Gitea before 1.25 has no `/actions/runs`. Gitea's run, artifact and job shapes differ from Forgejo's; both are read.
- The service settings show a setup card for the chosen forge: the token's scopes and the page that makes it, where it goes, and a CI file to start from.

## Build cache (`bc/*`)

A component kind of its own (D10). It decides where build caches live, how they are scoped, and how they are measured and cleaned.

### Contract

| Call | Purpose |
|---|---|
| `Resolve(scope) → descriptors` | The cache import and export settings the builder should use, plus a namespace for cache mounts |
| `Usage(scope)` | Bytes used, entry count, last hit |
| `Prune(policy)` | Enforce size and age limits |
| `Purge(scope)` | "Clear cache and rebuild" |

### Components

| Component | Where the cache lives | Notes | Phase |
|---|---|---|---|
| `bc/local` | BuildKit's local store on the build node | Fastest; default on a single node | P1 |
| `bc/registry` | Cache manifests in the embedded or an external registry | Shared across build nodes | P2 |
| `bc/s3` | A bucket, through any `s/*` instance | Cheap and durable; good with R2 | P2 |
| `bc/none` | Nowhere | For reproducibility checks and untrusted builds | P1 |

### Scoping

Scope keys form a fallback chain: `workspace / project / service / branch`, then the service's default branch, then the project. A new branch or PR build starts warm from the main branch's cache and writes to its own scope.

Caches are never shared across workspaces. That is the isolation line for a shared build daemon.

Package-manager cache mounts (npm, pip, cargo, Go modules) are persisted under the same scope, and so is every `RUN --mount=type=cache` of a Dockerfile: BuildKit finds such a folder by its name alone, so Kild puts the scope into the name (`BUILDKIT_CACHE_MOUNT_NS`), last, where no build argument can change it (D416).

### What users see

- Cache size per service and per project, against a quota.
- A hit ratio and time saved on each build's page.
- "Clear cache and rebuild" on any service.
- An admin policy: maximum size and age per scope, pruned by a scheduled job.

### Tool caches (P3b)

The contract gains blob `Get`, `Put` and `Stat`, and the core's cache gateway serves remote caches for build tools on top of them: Turborepo, Nx, Bazel, Gradle, Maven, sccache, ccache, Go, and moon. Settings are injected into builds automatically. The folders of tools without a remote cache (npm, Cargo, Hex and others) are filled where a build finds them empty and kept afterwards (D470), and the projects of a workspace share what is not made from their own code (D471). The full list and the rules are in [17-adopted-features.md](17-adopted-features.md).

### Architectures

A build targets its service's architecture (D12). BuildKit builds natively on a build node of that architecture when one exists, and otherwise cross-compiles or builds under emulation (`build.nodes.emulate`, on), with the emulators of the BuildKit release and nothing installed on the machine (D391, D411). Cache scopes include the architecture, so caches never mix.

## Registry

Core, behind an internal interface. An embedded OCI registry (Zot) stores built images and registry-backed caches.

- **Retention**: the last N images per service plus anything a live or rollback-eligible deployment references. Garbage collection runs online.
- **Pull-through cache** for Docker Hub and others, to stay under pull rate limits. One cache per upstream.
- **Multi-node**: other nodes pull from the main node's registry over the mesh.

## Deploy from an image

A first-class source, not a builder. Credentials are stored per registry (Docker Hub, GHCR, ECR with automatic token refresh, private registries). Every deployment records both the tag and the digest it resolved to. "Update available" means the tag now points to a new digest, found by polling, with registry webhooks as an optional accelerator. Auto-update policies: off, patch, minor, any.

## Source providers (`g/*`)

### Contract

Each provider:

1. turns its webhooks into common events (push, pull request opened, updated, closed, CI finished);
2. lists changed files between two commits;
3. issues short-lived clone credentials;
4. reports CI state for a commit;
5. reports back to the forge (commit status, deployment, PR comment with the preview URL);
6. optionally provides sign-in.

Cloning, path matching and deploy triggering are core code, so every provider behaves the same.

### Components

| Component | Notes | Phase |
|---|---|---|
| `g/github` | One GitHub App per instance, created with GitHub's manifest flow in one click. The same app provides "Sign in with GitHub". A manual form covers GitHub Enterprise Server | P1 |
| `g/upload` | Archive upload from the UI or `kild up` | P1 |
| `g/git` | Any git remote over SSH or HTTPS with a deploy key; polling only | P3 |
| `g/gitlab` | OAuth application or access token; pipeline events | P3 |
| `g/gitea` | Covers Forgejo; shares most parsing with GitHub | P3 |
| `g/bitbucket` | Scoped API tokens only | Not scheduled |

GitHub App permissions: contents read and write (write only for coding tasks committing their branch, D107; clones still use read-only tokens), metadata read, pull requests read and write, commit statuses read and write, deployments read and write, checks read, actions read, email read.

### The addresses forges are given (D141)

Two instance settings, each defaulting to `build.public_url`, else the address the browser used:

- `build.callback_url`, the callback address: the GitHub App's homepage, redirect URL (the manifest code), setup URL and sign-in callback, and the GitLab/Gitea OAuth redirect. It only has to open in the admin's browser.
- `build.webhook_url`, the webhook address: `/webhooks/<instance>` for every forge. It must be reachable from the internet; a local address gives a new App no webhook (polling only).

Both take an absolute `https://` address (`http://` only for a local test address); a path is kept, a query or fragment is refused. The Create GitHub App dialog picks them per App (the manifest operation takes `callbackUrl` and `webhookUrl`), suggests `build.public_url`, `server.public_url`, Kild's tunnel names (D138) and the browser's address, lists every URL GitHub will be given, and offers to save the choice as the settings. The manifest's `callback_urls` also carries single sign-on's own callback (`sso.redirect_base_url`, `server.public_url`) when it differs, since GitHub refuses a sign-in `redirect_uri` it wasn't given (at most 10).

When GitHub's redirect lands at the callback address and the browser has no Kild session there, the server sends it on (state kept) to the address the admin started from, so the session that started the flow finishes it; the same holds for the GitLab/Gitea OAuth callback.

An existing App: **Update URLs** sets its webhook URL through GitHub's API (`PATCH /app/hook/config` with the App JWT, content type `json`; the secret is kept). GitHub's API can't read or change the homepage, callback, setup and redirect URLs, so they are listed to paste on the App's settings page. `GET /app` gives the homepage (`external_url`) and the subscribed events: none means the webhook was inactive at creation, which only GitHub's page can turn on. Settings › Sources marks an App whose webhook or homepage differ. CLI: `kild sources urls [--apply]`.

### Webhooks without a public URL

Offered in this order:

1. A public route for `/webhooks/*` only, through `n/cf` or Tailscale Funnel. The dashboard stays private.
2. Polling the branch head and PR list with conditional requests. Always on as a safety net, because GitHub does not retry failed deliveries and GitLab disables a webhook after repeated failures.
3. An optional self-hosted relay. Off by default. Kild never requires a relay run by the project.

Webhook handling: verify the signature in constant time, deduplicate on the delivery id, answer at once and do the work in a job. Each hook shows a health badge.

### Cloning untrusted repositories

Kild shells out to the `git` program (it handles partial clones, submodules and LFS) with a hardened environment: no system or user config, hooks disabled, protocols restricted, an empty home directory. Shallow partial clones, or a cached bare mirror with worktrees. Submodules and LFS only when the user opts in. A fresh single-repository, read-only token is issued for each clone.

### Triggers and settings (per service, per environment)

Branch, auto-deploy on or off, watch paths (gitignore-style patterns), root directory, config file path, wait for CI on or off, skip markers in commit messages (`[skip deploy]`). Deploy a specific commit, and redeploy a past deployment without rebuilding.

If the changed-file list from the forge is truncated, the push was forced or the branch is new, Kild diffs on its cached clone. If that is impossible, every path counts as changed.

### Wait for CI

A deploy gate in the core that works with every builder. The deployment sits in Waiting until the commit's checks finish. Failed checks skip the deployment; skipped or neutral checks never block. The timeout defaults to two hours and is configurable. By default it waits for every check and status on the commit (D17). Each service can narrow that to "GitHub Actions only" (Railway's behaviour) or to a list of named checks.

### PR environments

- Created when a pull request opens, updated on each push, deleted when it is merged or closed.
- A copy of the base environment with a `pr` overlay. "Focused" mode deploys only the services whose watch paths match the changed files, plus what they reference.
- Each PR gets its own domains under a wildcard zone that shares no cookies with production.
- **Fork pull requests** never receive the base environment's secrets and never deploy automatically (D15). A maintainer approves each one, in the dashboard or on GitHub when "Approve from GitHub" is on; it then builds with `bc/none`, without secrets and without access to private networks. A new push to the fork needs a new approval.
- **Databases** start empty (D16). When the owner turns on branching for a database, the PR environment gets an instant copy-on-write clone instead. Fork pull requests never get a clone.
- Kild keeps one comment on the pull request, edited in place, with the status and preview URL of each service.
- Bot pull requests are opt-in.
- Sealed variables are not copied into PR environments.

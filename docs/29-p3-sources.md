# P3: more sources, Hugging Face storage, Nixpacks, imports, status page

What the P3 `sources` agent built. Decisions: D101 (GitLab, Gitea/Forgejo, OAuth), D102 (plain git, SSH deploy keys, Nixpacks), D103 (Hugging Face storage, imports), D104 (status page) in [01-decisions.md](01-decisions.md).

## GitLab

`g/gitlab` works with gitlab.com and self-hosted GitLab (`url`). Add it in Settings › GitLab, Gitea & git › Add source, then:

1. **Auth.** Paste a personal, group or project access token with `api` scope (`token`), or set up OAuth: create an application on GitLab (User settings › Applications, scopes `api read_user`, redirect URI `<build.public_url>/v1/sources/oauth/callback`), paste its id and secret, and press **Sign in**. The component keeps the rotating token pair and refreshes it `refreshMarginSeconds` before it expires.
2. **Webhook.** Copy the webhook address (`<public url>/webhooks/<instance id>`) into the project's Settings › Webhooks with push, tag push, merge request and pipeline events. Set a **signing token** (preferred: HMAC-signed, Standard Webhooks) or a secret token, and paste the same value into the instance.

Merge requests open, update and close PR environments like GitHub pull requests. Kild reports commit statuses (`statusContext`), GitLab deployments, and one PR comment it edits in place. CI state reads commit statuses (or pipelines with "Actions only"); `allow_failure` jobs, skipped and manual ones don't block.

## Gitea and Forgejo

`g/gitea` (default `https://gitea.com`) works with Gitea and Forgejo. Token: Settings › Applications › Generate token with `read:repository`, `write:repository` (statuses, comments) and `read:user`. OAuth: Settings › Applications › OAuth2 applications, same redirect URI. Webhook: the repository's Settings › Webhooks › Gitea (or Forgejo), content type JSON, the secret pasted into the instance, events push, create/delete, pull request and status. Deployment reports become commit statuses (Gitea has no deployments API).

## Coding tasks and pickers on every forge (D469)

`ListBranches` lists a repository's branches (all four; on GitHub a search finds the names that start with it, elsewhere those that contain it). `ProposeChange` opens pull requests on GitLab (`POST /repository/commits`, then a merge request) and on Gitea and Forgejo (`POST /contents`, then a pull request; Gitea 1.21 or newer) as on GitHub: one commit in one request, no push. `base_commit` is the commit the change was made from, and the commit goes on top of it, so what others pushed to the base branch meanwhile stays (GitLab `start_sha`, GitHub the parent and `base_tree`, Gitea a branch made at that commit first, deleted again when the commit fails). Gitea's API cannot set the executable bit, so the pull request's text names those files with the command; it cannot turn a link or a folder into a file either, and such a change is refused before anything is written. The dashboard reads `GET /v1/sources/repositories?projectId=` and `GET /v1/sources/{instance}/branches`; `sources.github.share` holds for every source, for coding tasks and for dev boxes; it is asked before a forge is, so a refusal does not say what is there.

`cloneToken` (optional, `g/gitlab` and `g/gitea`): a second, read-only token (`read_repository`, `read:repository`) for checkouts. Without it `IssueCloneCredentials` hands out the instance's own token, which can write, also to a dev box and a coding sandbox. Kild passes it for one command and for the clone's host only (`plugins/gitauth`: `http.<origin>/.extraHeader`), in builds, imports and checkouts alike.

## Plain git

`g/git` deploys from any git server: list the remotes (`repositories`), HTTPS with `username`/`password` (a token) or SSH with a deploy key. **Deploy key** in the section makes an ed25519 pair: add the public key to the repository as a read-only deploy key and paste the private key into `sshPrivateKey`. Host keys are learned on first contact and then enforced; paste `ssh-keyscan` output into `sshKnownHosts` to pin them up front. There are no webhooks: Kild polls with `git ls-remote` every `pollIntervalSeconds` (default 60). `file://` remotes are refused unless `allowFileRemotes` is on.

Missing `git` or `ssh` on the server is reported with the install command for the OS.

## Hugging Face

`s/hf` is a bucket that mirrors Hugging Face repositories: `hfRepos` lists `owner/model` and `datasets/owner/name`, `hfRevision` the branch, tag or commit, `hfInclude`/`hfExclude` globs which files. Files land as `<repo>/<path>`; unchanged files (same `hf-oid`) are skipped. It syncs every `hfSyncIntervalMinutes`, when a bucket is created and on `POST /hf/sync` (the component's route); `GET /hf/status` shows each repo's last sync. Gated or private repos need `hfToken` (huggingface.co/settings/tokens, read) and the repo's terms accepted on its page; the error says so. `hfMaxRepoGiB` refuses repos larger than you meant to mirror.

## Nixpacks

`b/nixpacks` is the legacy builder (Railpack is its successor). It is used for the builder setting `nixpacks`, or in `auto` for a repository with `nixpacks.toml` or `nixpacks.json`. It needs the `nixpacks` binary on the server; without it Health and every build say how to install it: `curl -sSL https://nixpacks.com/install.sh | bash` (Linux), `brew install nixpacks` (macOS). Build secrets are not passed (Nixpacks would write them into the generated Dockerfile); use variables at run time or the Dockerfile builder.

## Imports

Settings › Imports › **Import a project…** (or the API): choose the platform and the environment to stage into, fill in what the platform gives you, and **Preview**. The preview lists what will be staged, what was not carried over (why, and the fix) and notes; **Show the template** reveals the Compose + x-kild file it became. **Stage** adds everything to your draft; nothing deploys until you apply the changeset.

| From | Give | Becomes |
|---|---|---|
| Railway | A token (railway.com/account/tokens; used once, never stored) and the project id, optionally an environment name; or a `railway.json`/`railway.toml` | Each service (image or repository with its root directory, start command, replicas, health check path, cron schedule, pre-deploy command), its variables (`${{ Service.VAR }}` kept, `RAILWAY_*` → `KILD_*`), its railway.app domain as a generated Kild domain, its volumes. Railway databases become Kild's bundled databases. |
| Heroku | `app.json`, `Procfile`, config vars (`heroku config --json` or `KEY=value`), the repository | One service per process type (`web` gets a domain; `release` runs as web's pre-deploy command), env from app.json (`generator: secret` generated) with config vars over it, add-ons (Postgres, Redis, JawsDB, ClearDB, mLab) as bundled databases with their URL variables. |
| CapRover | A `captain-definition` (schemaVersion 2) or a one-click app (`captainVersion: 4`) | The image, Dockerfile lines or repository; one-click variables resolved (`$$cap_gen_random_hex(n)` made once so every service agrees), `srv-captain--<app>` hosts as private-network references, `containerHttpPort` as the domain's port. |

Never copied: database contents and volume files (the report gives the dump and restore steps), custom domains (add them after, so DNS can be checked), build commands, buildpacks, scripts, regions, host paths.

API: `POST /v1/environments/{id}/imports/preview` (`{from, railway|heroku|caprover}`), `POST /v1/environments/{id}/imports/stage` (the preview's `source`, `envFiles`, `config`, and `skip`). Settings: `imports.api.railway_url`, `imports.api.timeout`.

**Download failures** saves what was not carried over as a text to-do list (`core/imports/report.go` writes it for all: the dialog and the API over `POST /v1/imports/failures`, `kild import spin --failures <file>` directly). A staging that is refused is refused as a whole; its reason is in the file too. Reports never hold a variable's value.

Spin applications have an importer of their own (`POST /v1/imports/spin`): see "WASM functions" in [10-functions-sandboxes-ai.md](10-functions-sandboxes-ai.md).

## Status page

Settings › Status page. The **Status page** switch leads the section (`statuspage.page.enabled`); off, the page and `GET /v1/status-page` answer 404 for everyone and every other row is dimmed. On, the page is public at `statuspage.page.path` (default `/status`; `?format=json` for JSON). It shows the instance's components (`statuspage.page.show_components`), the services and databases of production environments (protected, or named in `statuspage.page.production_names`, default `production,prod`), and incidents. **Choose services…** opens a dialog (by project, then environment, production first; search, a switch per environment and service, context menus) that adds non-production environments or hides services; the choices are one `status.selection` record behind `GET`/`PUT /v1/status-page/services`. `statuspage.page.new_services` (on) shows services added later by themselves; turning it off keeps what is shown and hides only later ones. Only names and health are public, never URLs or domains.

Incidents: **New incident** opens one (title, status, impact, affected services, first update, when the next update is due) and **Maintenance** schedules a window (start, end, affected services); click one to post an update; right-click to resolve or complete it, or delete it (delete asks first). Choose services also picks which platform components are listed (D190). Resolved incidents stay for `statuspage.page.history_days`. The public page (D188, D189) shows a verdict banner, open incidents with their timeline, each service with 90 days of uptime bars and a percent, Platform components last in a folding group, upcoming maintenance, and past incidents by day. **Subscribe** on the page gives the Atom feed (`?format=atom`), the Slack `/feed subscribe` command and the JSON address. An open page checks for changes every `statuspage.page.refresh_seconds` and swaps only what changed, without reloading; it is cached for `statuspage.page.cache_ttl`, answers `If-None-Match` with 304 and serves the last good page if a rebuild fails.

API (admins): `GET/POST /v1/status-page/incidents`, `POST /v1/status-page/incidents/{id}/updates`, `DELETE /v1/status-page/incidents/{id}`.

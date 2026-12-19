# The project file (`.kild/project.yaml`)

Infrastructure as code for Kild (D8, [11-platform-core](11-platform-core.md) › Infrastructure as code). A project's environments live in one file in the repository; `kild plan` shows what applying it would change, `kild apply` makes the live environments match, `kild pull` writes the live state back into the file. Code: `core/iac` (format, plan, export), `core/api/ops_iac.go` (API), `cmd/kild/iac.go` (CLI). Examples: [`examples/`](../examples).

## Shape

```yaml
# yaml-language-server: $schema=https://kild.example.com/v1/schemas/project-file.json
version: 1
project: shop            # name or id; default: the linked project
workspace: ws_…          # optional, when project names clash across workspaces

# The base: applies to every environment.
resources:
  web:                   # the key is the private hostname: web.internal
    kind: service        # service, function, database, bucket, volume, sandbox, cron
    name: Web            # display name; default: the key
    spec:                # kind-specific, as in the environment document (docs/20)
      source: { repo: github.com/acme/shop, branch: main }
      config: { healthcheckPath: /health, replicas: 2 }
    variables:
      DATABASE_URL: ${{ db.DATABASE_URL }}            # a plain value
      VITE_API: { value: "https://…", scope: build }  # object form: scope build | run
      STRIPE_KEY: { secret: true, fromEnv: STRIPE_KEY }
      SESSION_SECRET: { secret: true, value: "${{ secret(48) }}" }
    sharedVariables: [LOG_LEVEL]
    volumes: [{ volume: data, mountPath: /data }]      # the volume's key
  data: { kind: volume, spec: { config: { sizeBytes: 5368709120 } }, volumeGroup: disks }
  db: { kind: database, spec: { source: { image: postgres:17 } } }
sharedVariables:
  LOG_LEVEL: info
volumeGroups:
  disks: { name: Disks, maxBytes: 21474836480 }        # keyed by a slug of its name
bindings: { runner: cmp_… }                            # component instance ids, as in the document
sharedFiles: { nginx.conf: { content: "…" } }

# The environments this file manages. Each is an RFC 7386 merge patch over the base.
environments:
  production: {}                       # inherits the base unchanged
  staging:
    resources:
      web: { spec: { config: { replicas: 1 } } }
      analytics: null                  # null removes a key: no analytics in staging
pr:                                    # PR environments (validated; see "Open" below)
  resources:
    web: { spec: { config: { sleepWhenIdle: true } } }
```

YAML is a one-to-one form of JSON; `.kild/project.json` works too (with an optional `"$schema"` key). Field names are the environment document's ([03-architecture](03-architecture.md), `core/domain/document.go`), with three exceptions so the file never holds server ids:

| In the document | In the file |
|---|---|
| `resources` keyed by `res_…` id | keyed by the resource's effective hostname (a DNS label, unique per environment) |
| volume attachment `volume: res_…` | the volume resource's key |
| `volumeGroups` keyed by `vgr_…`; a volume's `volumeGroup: vgr_…` | keyed by a slug of the group's name; the volume names that key |
| file mount `id: file_…` | no id: files are matched to the live ones by `path` |
| `hostname` | none: the key is the hostname (left automatic when the name derives it) |

References between resources in values (`${{ db.DATABASE_URL }}`) already use names or hostnames, so they need no rewriting. `spec` passes through unchanged (it holds no ids). Bindings hold component instance ids, which are instance-wide, not per environment.

## Secrets

Secret values are never in the file, and never in a plan or saved plan.

| Written | Meaning |
|---|---|
| `{ secret: true }` | Keep the stored sealed value. A plan error if there is none. What `kild pull` writes for every sealed variable. |
| `{ secret: true, fromEnv: NAME }` | The CLI reads `$NAME` on the machine running kild and sends it with the plan; the server compares it with the stored value and seals it when it differs. Not set but stored: kept, with a warning. |
| `{ secret: true, value: "${{ secret(32) }}" }` | Generated once when nothing is stored, then kept (Railway-template style). A literal value on a secret is refused. |

Sealed files (`sealed: true` on a file mount or shared file) work the same way with `fromEnv` for their content. A plain variable with a generator (`"${{ secret(8) }}"`) is refused: it would change on every apply.

## Planning and applying

- `kild plan [-f file] [--env NAME] [--out plan.json] [--json]`: read-only. Shows `+` add, `~` change (field by field, as JSON Pointers in file form) and `-` destroy per environment, then `Plan: 2 to add, 1 to change, 0 to destroy.` Exit code **0** no changes, **2** changes, **1** error (Terraform's `-detailed-exitcode`).
- `kild apply [plan.json | -f file] [--confirm-destructive] [--create-environments] [--create-project] [--deploy] [-m msg] [--yes]`: plans again, shows the plan and asks on a terminal. Without a terminal it needs `--yes`. Destroying resources needs `--confirm-destructive` **even with `--yes`** (D8). Missing environments are created only with `--create-environments` (or a yes on a terminal). A saved plan is applied as reviewed, without a question, and refused once stale.
- `kild pull [--env NAME] [-o file|-] [--force]`: exports the environments (those the file lists, else all) with the base environment (`iac.pull.base_environment`, default production) in full and the others as minimal merge patches. It refuses to overwrite a file whose changes are not applied (it plans it first); `--force` overwrites. The `pr:` block is carried over from the existing file. Output is deterministic: fixed field order, sorted keys, defaults omitted, so `kild plan` right after `kild pull` exits 0 and pulling twice gives the same bytes.

The file manages whole environments: a resource missing from an environment's merged body is destroyed on apply (with the flag). Environments the file does not list are never touched.

Semantics: keys are matched to the live resources by effective hostname; a new key is a new resource; a key whose `kind` changed is a replacement (destroy + add). Renaming a key is a destroy + add too: to rename a hostname without recreating, change it in the dashboard and pull.

## API

All need a token (`Authorization: Bearer kild_pat_…`, project tokens included) except the schema.

| Endpoint | |
|---|---|
| `GET /v1/schemas/project-file.json` | The JSON Schema (2020-12), generated from the Go types. Public. |
| `POST /v1/projects/{id}/iac/plan` | Body `{content, environments?, env?}` (`env`: the fromEnv values). Returns per-environment changes, `baseRevision` per environment, `destructive`, totals and `hash`. Needs read on each environment. An invalid file answers 422 `iac_invalid` with every problem's line in `errors[]`. |
| `POST /v1/projects/{id}/iac/apply` | The plan body plus `hash` (required), `baseRevisions`, `confirmDestructive`, `createEnvironments`, `message`, `deploy`. Re-plans in one transaction; 409 `plan_stale` when the result's hash differs (an environment moved, or the file or a fromEnv value changed); 428 `confirmation_required` for deletions without `confirmDestructive`; 422 `environment_missing`. Writes one revision per changed environment with the compare-and-swap `AppendRevision` path (the same as `PUT /v1/environments/{id}/document`). Needs edit on each environment, create on the project for new ones, deploy with `deploy`. |
| `GET /v1/projects/{id}/iac/pull?environment=…&format=yaml|json` | `{content, file, environments, base, schemaUrl}`. |

Apply writes revisions directly rather than through a changeset: the file is the reviewed change, a changeset would only add a draft that another person's draft could interleave with, and the compare-and-swap on each head plus the plan hash already refuse concurrent edits. The revision message defaults to "kild apply" and the activity feed records each environment's apply.

## Validation

`kild` parses and checks the file locally before calling the server, against the same schema; problems come with `file:line`. Server-side checks (keys, references to volumes and groups, secrets, the document's own rules, variable reference cycles) come back as 422 with lines too, looked up first in the environment's override block, then in the base.

## Settings

| Key | Default | |
|---|---|---|
| `iac.file.max_bytes` | 1 MiB | Largest file plan and apply accept (413 above). |
| `iac.pull.base_environment` | `production` | The environment `kild pull` writes as the base (workspace and project scope). |

CLI flags take defaults from the usual places (`KILD_<FLAG>`, then `cli.json` settings), e.g. `KILD_FILE=infra/project.yaml`. `KILD_CONFIRM_DESTRUCTIVE=1` confirms deletions like the flag does: set it only in pipelines that are meant to delete.

## Open

- The `pr:` block is validated by plan and apply but not stored yet: PR environments are still made as copies of their base (envs agent's `core/previews`). Recommended: store the merged pr patch per project (a project setting or a column) and have previews apply it after copying.
- Two-way sync (push to the tracked branch runs plan and apply, UI edits exported as pull requests, drift banner, "managed by git") and partial ownership are later work on top of these endpoints.
- `kild attach` adds `.kild/` to `.gitignore`, which also ignores this file; `kild pull` warns when git ignores it. Recommended: `kild attach` should ignore only `.kild/link.json`.
- Railway `railway.json`/`railway.toml` import is not done.

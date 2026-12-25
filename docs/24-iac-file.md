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

# The project's automations (D354), by name. They belong to the project, so overrides do not reach them.
automations:
  Fix a failed deployment:
    environment: staging               # where its coding tasks live, by name
    enabled: true                      # left out: as it is, and a new one is off
    triggers:
      - { type: event, events: [deployment.failed], environments: [production] }
      - { type: schedule, schedule: "0 9 * * 1", timezone: Europe/Rome }
      - { type: incoming }             # its secret is never here: kild automations secret
    prompt: Find out why it failed and open a fix.
    workspace: { repository: acme/shop, baseBranch: main }
    budgetUsd: 10                      # per month; left out: as it is
```

YAML is a one-to-one form of JSON; `.kild/project.json` works too (with an optional `"$schema"` key). Field names are the environment document's ([03-architecture](03-architecture.md), `core/domain/document.go`), with three exceptions so the file never holds server ids:

| In the document | In the file |
|---|---|
| `resources` keyed by `res_…` id | keyed by the resource's effective hostname (a DNS label, unique per environment) |
| volume attachment `volume: res_…` | the volume resource's key |
| `volumeGroups` keyed by `vgr_…`; a volume's `volumeGroup: vgr_…` | keyed by a slug of the group's name; the volume names that key |
| file mount `id: file_…` | no id: files are matched to the live ones by `path` |
| `hostname` | none: the key is the hostname (left automatic when the name derives it) |

References between resources in values (`${{ db.DATABASE_URL }}`) already use names or hostnames, so they need no rewriting. `spec` passes through (it holds no ids), only that an empty `source`, an empty `config` and an empty list directly in `config` count as not written: the dashboard leaves them behind, and they would be a change for ever. Every other empty value stays, because it can mean something: `access: {}` is open to everyone whatever the project's default is, and `analytics: { presets: [] }` is none of the default presets. Bindings hold component instance ids, which are instance-wide, not per environment.

A volume that says no `sizeBytes` keeps the size it has, or gets its size group's when it leaves that: volumes only grow.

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

`automations:` works the same way for the whole project: with the section, an automation it does not list is deleted on apply (with the flag); without it, none is touched. Renaming one is a delete and an add. A plan of only some of the file's environments (`--env`) leaves automations alone. They are applied after the environments, each on its own: when one is refused (someone changed it, or the right to its environment is gone) the rest stays applied and `kild apply` says which one and exits 1. Whoever applies a change is who the automation runs as from then on.

Semantics: keys are matched to the live resources by effective hostname; a new key is a new resource; a key whose `kind` changed is a replacement (destroy + add). Renaming a key is a destroy + add too: to rename a hostname without recreating, change it in the dashboard and pull.

**Functions.** What a function's runner writes when it is saved (tier, image or Dockerfile, port) is not the file's to say. `core/iac/function.go` carries it over from the live document, so it is never a change, and pull leaves it out. A new function, or one whose `spec.function` or runner changed, is given to its runner before the transaction (`core/api/ops_iac_functions.go`): plan reports what the runner refuses with the line, and apply writes the runner's plan with the revision. The Terraform endpoints do the same. A function with an image, a repository or a Dockerfile of its own runs like a service and is left alone. Without any runner the function is saved and the plan warns.

## TypeScript

`.kild/project.ts` (D352) is a third way to write the file. It is a program: `kild` runs it with the Node.js (22.18 or newer; 23.6 in the 23 line), Bun (1.1) or Deno (2.0) of the machine it runs on and gets the same document a YAML file gives, so plan, apply, saved plans and every check above are the same. The server never runs it. Code: `core/iac/ts` (types, helpers, rendering), `cmd/kild/iac_ts.go` and `iac_eval.mjs` (running it). Examples: [`examples/typescript`](../examples/typescript).

```ts
import { database, defineProject, image, secret, service } from "./kild.gen.ts";

export default defineProject({ project: "shop", environments: ["production", "staging"] }, (env) => {
  const db = database("postgres", { template: "postgres" });
  const web = service("web", {
    source: image("ghcr.io/acme/web:1.4"),
    config: { replicas: env.pick({ production: 3, default: 1 }) },
    variables: { DATABASE_URL: db.ref("DATABASE_URL"), SESSION_KEY: secret("${{ secret(64) }}") },
  });
  return [db, web];
});
```

- **The function runs once per environment** and returns that environment's resources, or `{ resources, sharedVariables, bindings, volumeGroups, sharedFiles }`. Automations are an option of `defineProject`, `automations: { "Fix a failed deployment": { … } }`, with the YAML fields. It may be `async`. A false value in the list leaves a resource out. With `pr: true` it runs once more with `env.isPR`. `env` has `name`, `isProduction`, `isPR`, `command`, `is(...names)` and `pick({ name: value, default: value })`.
- **The evaluated document** is a file with an empty base and one complete body per environment, which the server reads like any other. Asking for `--env staging` still runs every environment: the file's list decides what is managed.
- **One helper per kind**: `service`, `database`, `bucket`, `volume`, `sandbox`, `cron`, `queue`, `kv`, `vm`, `fn` (a function) and `staticSite` (a static site). They take the YAML fields, with `source` and `config` beside them instead of under `spec`. `image`, `repo`, `secret` and `fromEnv` write the forms above. `database(key, { template })` fills in a database template's image, variables and volumes.
- **`kild.gen.ts`** holds the helpers and the types of your server: every setting with its description, default and range, and as completions the component instances the project may use and the database templates. `kild types` writes it, and `tsconfig.json` and `package.json` beside it when they are missing. Commit it. When it is missing, `kild plan` writes it; when it was edited or the server's settings or templates changed, `kild plan` says so and goes on. In a folder that is not linked, `kild types --project shop` adds the project's components. Its first lines say what it was made from.
- **The CLI writes that file itself** from data the server sends (`?format=json`), so text from a server can only become a string or a comment, never code that runs on a developer's machine.
- **The same input must give the same result.** Plan and apply run the file twice, the second time with the clock moved by 400 days, and refuse a value that changed. Network answers and files that change later are not noticed.
- **Secrets.** The value of an environment variable in the document is refused when the file read it and the variable's name, the field's name or the value itself looks like a secret (a URL with a password, a long run of mixed letters and digits), or when it is long, the file did not read it, and its name says secret or a `fromEnv` names it. This is a safety net, not a proof: a short secret under an ordinary name passes, so use `fromEnv`. (Bun does not let `Bun.env` be watched: what is read there counts as not read. Use `process.env`.) Errors name the variable, never the value; values the file read are replaced by `$NAME` in the runtime's own messages.
- **What it can see.** It is the user's own program with the user's rights. It gets the user's environment without anything that starts with `KILD_`, runs in the project's folder and is stopped with everything it started at the time limit and on Ctrl+C. What it prints is shown under the plan, on standard error.
- **`kild pull --ts`** writes the live project as this file: one constant per resource, `env.pick` where environments differ. It replaces only a file it wrote itself and nobody changed; for any other it needs `--force`, or `-o -` to compare. It runs the file that is there first, for its environments and `pr` block. **`kild init [--ts]`** writes a first file for a project that has nothing yet.
- `project.ts` beside `project.yaml` is an error that names both; `-f` picks one.
- An environment named `default`, or `pr` together with a `pr` block, cannot be written in TypeScript: `env.pick` uses those words.
- A saved plan (`--out`) holds the evaluated document, so applying it runs nothing and needs no JavaScript runtime.

## API

All need a token (`Authorization: Bearer kild_pat_…`, project tokens included) except the schema.

| Endpoint | |
|---|---|
| `GET /v1/schemas/project-file.json` | The JSON Schema (2020-12), generated from the Go types. Public. |
| `GET /v1/schemas/project-file.ts?project=…&format=ts\|json` | `kild.gen.ts` for this server, with `project` also that project's component instances. `json` is the data it is made from, which the CLI uses. |
| `POST /v1/projects/{id}/iac/plan` | Body `{content, environments?, env?}` (`env`: the fromEnv values). Returns per-environment changes, `baseRevision` per environment, `destructive`, totals and `hash`. Needs read on each environment. An invalid file answers 422 `iac_invalid` with every problem's line in `errors[]`. |
| `POST /v1/projects/{id}/iac/apply` | The plan body plus `hash` (required), `baseRevisions`, `confirmDestructive`, `createEnvironments`, `message`, `deploy`. Re-plans in one transaction; 409 `plan_stale` when the result's hash differs (an environment moved, or the file or a fromEnv value changed); 428 `confirmation_required` for deletions without `confirmDestructive`; 422 `environment_missing`. Writes one revision per changed environment with the compare-and-swap `AppendRevision` path (the same as `PUT /v1/environments/{id}/document`). Needs edit on each environment, create on the project for new ones, deploy with `deploy`. An environment whose changes need approval takes them only from somebody who may approve (manage); for anybody else 409 `approval_required`, and nothing in the file is applied. A new domain or public port that another service on the server has answers 409 `domain_taken` or `port_taken`, as for a staged change; one may move between two environments of the file. |
| `GET /v1/projects/{id}/iac/pull?environment=…&format=yaml|json` | `{content, file, environments, base, schemaUrl}`. |

Apply writes revisions directly rather than through a changeset: the file is the reviewed change, a changeset would only add a draft that another person's draft could interleave with, and the compare-and-swap on each head plus the plan hash already refuse concurrent edits. The revision message defaults to "kild apply" and the activity feed records each environment's apply.

## One resource at a time

The file owns a whole environment. A tool that owns single resources (the Terraform provider, D376) uses these instead. Code: `core/iac/one.go`, `core/api/ops_iac_resource.go`.

| | |
|---|---|
| `GET /v1/environments/{id}/iac/resources` | Every resource and shared variable as the file writes them, in one answer |
| `GET`, `PUT`, `PATCH`, `DELETE …/iac/resources/{key}` | One resource. `PUT` says all of it, `PATCH` is a merge patch in the file's form, with `key` to rename and `domains` by host |
| `GET`, `PUT`, `DELETE …/iac/shared-variables/{name}` | One shared variable |
| `GET …/iac/managed`, `DELETE …/iac/managed/{resourceId}` | What such a tool manages, for the note in the settings, and taking the note away |

- **The same gates.** A change goes through the validation, permissions, protection, approvals, freeze windows and revisions of every other change. Each makes one revision. `dryRun` does all of it in a transaction that is not kept.
- **Only the target changes.** The rest of the document is taken from the head, not from its file form, so what the file cannot say (start order, rotation, reload commands) survives.
- **Many at once.** Terraform changes ten things at a time. A change that meets another revision is worked out again on the new head (`iac.resource.retries`, `iac.resource.retry_wait`), and drafts in the dashboard are left as they are.
- **Approval.** The change waits in a change request, and the answer is 409 `approval_required` with the address of the environment. All such changes of one person in an environment share one request, apart from that person's own draft. One that is added asks for the approvals again. The same request sent again does not ask twice; after the approval it finds its change made. An approver sends the `version` of the request they looked at (`GET /v1/change-requests/{id}`), and 409 `request_changed` says that the changes are others by now.
- **Deleting** something with data needs `confirmDestructive`. A volume in use is never deleted.
- **What the apply will refuse.** A plan names a domain or a public port that another service has already, under `warnings`, for whoever may change the environment.
- **Repeats.** The same `PUT` again answers `change: none` and makes no revision, also when Kild filled something in (a generated name, a public port, a cleaned path). An `Idempotency-Key` works on `PUT`, `PATCH` and `DELETE` here too.

`GET /v1/projects/{id}/iac/pull?format=terraform` (`kild pull --terraform`, "Export as code…" in the dashboard) writes the project for the provider, with an `import` block for everything. `kild_project` is the project and its first environment, so an export without that environment has neither.

## Validation

`kild` parses and checks the file locally before calling the server, against the same schema; problems come with `file:line`. Server-side checks (keys, references to volumes and groups, secrets, the document's own rules, variable reference cycles) come back as 422 with lines too, looked up first in the environment's override block, then in the base.

## Settings

| Key | Default | |
|---|---|---|
| `iac.file.max_bytes` | 1 MiB | Largest file plan and apply accept (413 above). |
| `iac.resource.retries` | 10 | How often a change of one resource is tried again when the environment changed meanwhile. |
| `iac.resource.retry_wait` | 50 ms | The first wait between those tries; it grows by as much with each, with some chance in it. |
| `iac.pull.base_environment` | `production` | The environment `kild pull` writes as the base (workspace and project scope). |

Settings of the CLI for a TypeScript file, in `cli.json` under `settings` or as `KILD_IAC_TS_…` variables:

| Key | Default | |
|---|---|---|
| `iac.ts.runtime` | `auto` | `node`, `bun`, `deno`, or the path of one. `auto` takes the first that is new enough. |
| `iac.ts.timeout` | `30s` | Longest time for one run of the file. |
| `iac.ts.max_output` | `16MiB` | Largest evaluated document, and most of what it prints that is shown. |
| `iac.ts.check_determinism` | `true` | Run it twice and refuse a value that changed. |
| `iac.ts.check_secrets` | `true` | Refuse a result that holds a secret from the environment. |
| `iac.ts.types_check` | `warn` | `kild.gen.ts` edited or from other settings or templates: `warn`, `error` (for CI) or `off`. |

CLI flags take defaults from the usual places (`KILD_<FLAG>`, then `cli.json` settings), e.g. `KILD_FILE=infra/project.yaml`. `KILD_CONFIRM_DESTRUCTIVE=1` confirms deletions like the flag does: set it only in pipelines that are meant to delete.

## Open

- The `pr:` block is validated by plan and apply but not stored yet: PR environments are still made as copies of their base (envs agent's `core/previews`). Recommended: store the merged pr patch per project (a project setting or a column) and have previews apply it after copying.
- Two-way sync (push to the tracked branch runs plan and apply, UI edits exported as pull requests, drift banner, "managed by git") and partial ownership are later work on top of these endpoints.
- `kild attach` adds `.kild/` to `.gitignore`, which also ignores this file; `kild pull` warns when git ignores it. Recommended: `kild attach` should ignore only `.kild/link.json`.
- Railway `railway.json`/`railway.toml` import is not done.

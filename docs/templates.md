# Template format (version 1)

A Kild template is a standard [Compose file](https://compose-spec.io/) with `x-kild` extension blocks (D23, [08-data-and-storage.md](08-data-and-storage.md)). Any Compose file is therefore already a template, and pasting one into the Add picker imports it through the same code (`core/templates`). The bundled gallery is the repo's `templates/` directory, embedded in the binary.

Designs it follows: the Compose specification (services, volumes, interpolation, `x-` extension fields), Railway templates (`${{ secret() }}`, reference variables `${{ Service.VAR }}`, databases exporting `DATABASE_URL`, its Postgres/MySQL/Redis/Mongo variable names), Render Blueprints (`fromDatabase` wiring, `generateValue`) and the Coolify/Dokploy catalogues (metadata next to a Compose body).

## Example

```yaml
services:
  postgres:
    image: postgres:${VERSION}
    environment:
      POSTGRES_PASSWORD: ${{ secret(32) }}
      PGDATA: /var/lib/postgresql/data/pgdata
    volumes: ["data:/var/lib/postgresql/data"]
    x-kild:
      name: Postgres
      kind: database
      icon: { kind: svgl, value: postgresql }
      engine: postgres
      port: 5432
      pooler: pgbouncer
      connect: [DATABASE_URL]
      exports:
        DATABASE_URL: postgresql://postgres:${{ POSTGRES_PASSWORD }}@${{ KILD_PRIVATE_DOMAIN }}:5432/postgres
      extensions:
        - { name: vector, title: pgvector, image: "pgvector/pgvector:pg$${MAJOR}" }
      backup:
        dump: [sh, -c, 'pg_dump --format=custom -U postgres postgres']
        restore: [sh, -c, 'pg_restore --clean --if-exists -U postgres -d postgres']
volumes:
  data:
    x-kild: { size: 5GiB, backup: true }
x-kild:
  version: 1
  id: postgres
  title: PostgreSQL
  description: The relational database.
  category: database
  tags: [sql]
  icon: { kind: svgl, value: postgresql }
  quickAdd: true
  order: 1
  inputs:
    - { name: VERSION, title: Version, setting: ui.add.versions.postgres, default: "17" }
```

## Two kinds of variables

| Syntax | Resolved | Use |
|---|---|---|
| `${NAME}`, `${NAME:-default}`, `${NAME:?error}`, `${NAME:+alt}`, `$$` | When the template is rendered, from the inputs, then a `.env` given with the import | Choices made once: versions, sizes, names |
| `${{ … }}` | At deploy time, by Kild's variable engine ([11-platform-core.md](11-platform-core.md)) | `${{ secret(32) }}` (generated once when staged), `${{ VAR }}`, `${{ Service.VAR }}`, `${{ KILD_PRIVATE_DOMAIN }}` |

`${NAME}` inside `${{ … }}` is expanded first, so `${{ ${UPSTREAM}.DATABASE_URL }}` names a service chosen by an input. Interpolation applies to values only, as in Compose.

## Top-level `x-kild`

| Key | Meaning |
|---|---|
| `version` | Format version, `1`. Missing means plain Compose (an import). Newer than the binary: refused with "update Kild". |
| `id`, `title`, `description`, `category` (`database`, `starter`, `tool`), `tags`, `icon`, `docs` | Gallery metadata. `id` defaults to the file name. |
| `quickAdd`, `order` | Listed under the Add menu's Database entry; sort key. |
| `inputs` | `{name, title, description, default, options, setting, required}`. `options` is a closed list unless `setting` names a config entry holding `"a, b, c"` (then the options are suggestions and the first is the default). |

## Per-service `x-kild`

| Key | Meaning |
|---|---|
| `name` | Resource name (default: the service key). A clash gets `-2`, `-3`… |
| `kind` | `service` (default) or `database`. |
| `icon` | `{kind: emoji\|lucide\|svgl, value, color}`. |
| `exports` | Variables other services reference as `${{ Name.KEY }}`. They are stored as variables on the resource (as Railway does), so they can be edited. |
| `connect` | Exports a service gets when it is connected (quick add's "Connect to", `POST /v1/environments/{id}/connect`). |
| `engine` | `postgres`, `mysql`, `redis` or `mongo`: turns on the explorer. |
| `port` | The port clients use on the private network. |
| `pooler` | Template id of its connection pooler (`pgbouncer`). |
| `extensions` | Postgres extensions the image lacks and an image that has them; `$${MAJOR}` is filled with the running major version. |
| `backup` | `{dump, restore}` commands run inside the container (`core/backup` reads them through `GET /v1/resources/{id}/database`). |
| `images` | Other image repositories that are the same engine: an imported Compose service running one of them adopts this template. |

Top-level volumes take `x-kild: {size, backup}`.

## What Compose fields become

| Compose | Kild |
|---|---|
| `image` | The source image. |
| `build` | A service without a source yet (note: give it a repository). |
| `environment` (map or list), `env_file` | Variables; `environment` wins over `env_file`. `env_file` contents are sent with the import. |
| `ports`, `expose` | `PORT` = the first container port (services). A published port adds a note to add a domain. |
| `volumes` (named or anonymous) | A volume resource per named volume, attached at the target. A volume used by a second service is attached only to the first (one writer). A bind mount whose file is known (Coolify `content:`, a Dokploy mount, or a file sent with the import under its path or name) becomes a file mount; other bind mounts are not carried over (note). |
| `command`, `entrypoint` | The start command (it replaces the image's entrypoint; an entrypoint override goes first). |
| `restart` | `no` → never, `always`/`unless-stopped` → always, `on-failure[:n]` → on-failure with n retries. |
| `deploy.replicas`, `deploy.resources.limits.{cpus,memory}` | Replicas, CPU and memory limits. |
| `depends_on` | Layout order. Wires come from references. |
| Another service's name used as a host (`db`, `db:5432`, `user@db:5432`, `http://db/`) | `${{ db.KILD_PRIVATE_DOMAIN }}`, which also draws the wire. A bare name is rewritten only in host-like variables (`*HOST*`, `*URL*`, `*ADDR*`…). |
| A database image without `x-kild` (`postgres:16`, `redis:7`…) | Adopts the bundled template: missing variables (a generated password), exports, explorer metadata and a data volume. |
| `networks`, `labels`, `healthcheck`, others | Not carried over; listed in the notes. |

## API

| Operation | |
|---|---|
| `GET /v1/templates`, `GET /v1/templates/{id}` | The gallery (inputs with options resolved from config), one template with its source. |
| `POST /v1/environments/{id}/templates/render` | Preview: the plan and notes. Changes nothing. |
| `POST /v1/environments/{id}/templates/deploy` | Stage a bundled template (`templateId`) or any Compose file (`source`), with `values`, `envFiles`, `skip`, `name`, `position`, `connectTo`, `format` (`auto`, `compose`, `coolify`, `dokploy`) and `dokployConfig`. Adding a database is refused (403 `quota_exceeded`) when the project is over its database storage quota. |
| `POST /v1/environments/{id}/variables/import` | Stage a `.env` file onto a resource or as shared variables. |
| `POST /v1/environments/{id}/connect` | Stage the reference variables that connect a service to a database. |

Settings: `templates.volume.size`, `templates.gallery.enabled`, `templates.versions.{valkey,clickhouse,libsql}`, `db.pooler.image_tag` (PgBouncer, pinned by digest), the `ui.add.versions.*` entries the database inputs name, and `ui.add.compose_max_services` (also enforced by the server).

## Bundled templates

Databases: Postgres (with PgBouncer as its `pooler`), MySQL, MariaDB, MongoDB, Redis, Valkey, ClickHouse, libSQL and SQLite. ClickHouse, libSQL and SQLite have no explorer engine yet, so they have no explorer and no size measurement. SQLite runs `sqlite-web` over a volume, behind a generated password, and exports `SQLITE_PATH`. Apps: Ghost, MinIO, n8n, pgweb, Umami and Uptime Kuma.

## Importing Coolify and Dokploy templates

`format: auto` (the default) reads a Coolify template when the file uses `SERVICE_*` magic variables or Coolify's header comments, and a Dokploy blueprint when `dokployConfig` is set. CLI: `kild import compose <file|folder>` (a folder takes `docker-compose.yml` and a `template.toml` beside it), `kild import coolify <file>`, `kild import dokploy <folder> [--dokploy-config template.toml]`. In the web app, drop the `template.toml` into Environment files.

| Coolify | Kild |
|---|---|
| `# documentation`, `# slogan`, `# tags` | `docs` (tracking parameters removed), `description`, `tags`. |
| `SERVICE_USER_*`, `SERVICE_PASSWORD_*`, `SERVICE_PASSWORD_64_*`, `SERVICE_BASE64_*`, `SERVICE_REALBASE64_*`, `SERVICE_HEX_*`… | An input whose default is generated once, so every service that names it gets the same value. |
| `SERVICE_URL_<SVC>[_PORT]`, `SERVICE_FQDN_<SVC>[_PORT]` | `https://${{ svc.KILD_PUBLIC_DOMAIN }}` / `${{ svc.KILD_PUBLIC_DOMAIN }}`, the port becomes `PORT` (note: give it a public domain). |
| `exclude_from_hc` | Dropped (note). |

| Dokploy `template.toml` | Kild |
|---|---|
| `[variables]` with `${domain}`, `${password[:n]}`, `${base64[:n]}`, `${hash[:n]}`, `${uuid}`, `${randomPort}`, `${email}`, `${username}`, `${timestamp…}`, `${jwt…}` | Resolved at import. A variable used as a domain host becomes `${{ svc.KILD_PUBLIC_DOMAIN }}`. |
| `[config] env` (table or `K=V` list) | The `.env` that feeds `${VAR}`; your own `.env` wins. |
| `[[config.domains]]` | The service's `PORT`; a `path` adds a note. |
| `[[config.mounts]]` | File mounts for the `../files/<filePath>` binds. |

## Database storage quota

Every `db.size.interval` (default 15m, 0 turns it off) Kild measures each running database it has an explorer engine for (Postgres, MySQL/MariaDB, Redis memory, MongoDB) and adds the sizes up per project and workspace against `quota.project.database_bytes` and `quota.workspace.database_bytes`. At `db.quota.warn_percent` (default 80) it sends `database.quota_warning`; at 100% it sends `database.quota_exceeded`, and explorer writes and new template databases are refused with a 403 `quota_exceeded` that names the setting. Statements that free space (`DELETE`, `DROP`, `TRUNCATE`; Redis `DEL`, `UNLINK`, `FLUSHDB`; Mongo `delete`, `drop`) still run. With `db.quota.read_only` on (default off), Postgres and MySQL databases of a full project are also switched to read-only, and switched back once the project is under its quota. `GET` on a database returns `sizeBytes` and `sizeMeasuredAt`.

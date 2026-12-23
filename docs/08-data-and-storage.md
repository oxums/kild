# Data and storage

Volumes are covered in [05-runtime-backends.md](05-runtime-backends.md).

## Buckets (`s/*`)

Kild runs one thin, multi-tenant S3 gateway in front of every storage component. The gateway handles request signing, per-bucket access keys, quotas, usage metrics, presigned URLs and the file browser in the UI. Components implement only a small blob interface: put, get with ranges, head, list, delete, multipart.

A component may also offer **pass-through**: when the provider supports scoped keys, the workload receives the provider's own endpoint and credentials and traffic skips the gateway.

| Component | Notes | Phase |
|---|---|---|
| `s/local` | The gateway writing to a directory. No extra daemon | P2 |
| `s/s3` | Any S3-compatible store | P2 |
| `s/r2` | Cloudflare R2; bucket-scoped tokens; region `auto` | P2 |
| `s/hf` | Hugging Face storage buckets through their S3 endpoint. Path-style addressing, no object metadata, no versioning | P3 |

An admin who wants a full S3 server locally can attach RustFS or Garage as a sidecar of an `s/s3` instance. Kild does not depend on MinIO.

A bucket resource injects `BUCKET`, `ENDPOINT`, `REGION`, `ACCESS_KEY_ID` and `SECRET_ACCESS_KEY`, plus AWS-style aliases, with presets for common SDKs. Credentials can be rotated. Deleted buckets are recoverable for a grace period.

The gateway must handle the chunked upload framing recent AWS SDKs send by default.

## Backups

Core, behind an internal interface.

| What | How | Phase |
|---|---|---|
| Volumes | Snapshot first if the driver supports it, then send to a bucket with restic. Without snapshots, a consistent copy needs the service stopped or a database-aware hook | P2 |
| Databases | Logical dumps for every engine. Point-in-time recovery for Postgres through continuous WAL archiving to a bucket or a folder, with a base backup a day (`core/pitr`, D351) | Dumps P2, PITR P4 |
| The Kild instance | The system database export plus encrypted secrets. Restorable onto a fresh host with one command | P2 |

- **Schedules** with retention per tier (daily, weekly, monthly) and manual backups.
- **Destinations**: any bucket component, and a local directory.
- **Restore** is staged like any other change. It can target a different environment, which Railway cannot do.
- **Restore tests**: a scheduled job restores the latest backup into a throwaway workload and checks it starts.
- **Encryption** is on by default. Backups never contain the instance master key; the setup wizard makes the admin download a recovery copy of the key, because a backup is useless without it.
- File-level backup of a running database directory gives corrupt backups. The UI refuses it and offers the database-aware path.

## System database

See D3 in [01-decisions.md](01-decisions.md). The engine is set in `config.toml`. Changing engine is an export and an import.

| Engine | Status | Notes | Phase |
|---|---|---|---|
| SQLite | Default | WAL mode, one writer connection, immediate transactions, a busy timeout. Continuous replication to a bucket through Litestream as a sidecar | P0 |
| Postgres | Full | For larger installs and a highly available control plane later | P2 |
| MariaDB | Full | For hosts that already run it | P2 |
| CouchDB | Experimental | Best effort, with a published list of what does not work | P4b |

- **Store interface.** The core never writes SQL outside the store package. It calls operations such as "claim this domain for this service" or "append a revision if the head is still X". This is what makes a non-SQL engine possible at all.
- **One store test suite.** Every engine runs it in CI. The three SQL engines must pass all of it. The tests CouchDB cannot pass are, literally, its published list of limits.
- **SQL engines**: one schema, defined in the core. Queries are written per dialect and generated with `sqlc`; migrations are plain SQL files per dialect run with `goose`. JSON is stored as text and never queried inside, which keeps the three dialects close.
- **Jobs**: a leased-row job table. Postgres and MariaDB lease with `SKIP LOCKED`; SQLite relies on its single writer.
- Migrations follow expand-then-contract so the previous binary still runs against the new schema, which is what makes rollback after a failed upgrade possible.
- **Export and import**: one NDJSON file per table plus a manifest with the schema version. Tables are ordered by dependency. Secrets stay as ciphertext with a key id. This is both the migration path between engines and the instance backup format.

### CouchDB (experimental)

CouchDB has no transactions across documents and no unique constraints, so it gets its own implementation of the store interface:

- **Uniqueness** by document id: the claim for a domain is a document whose id is the domain name, so a second claim conflicts.
- **Compare-and-swap** by document revision, which fits the environment revision chain directly.
- **The event log** is read from the changes feed.
- **Operations that touch several records** become a sequence of single-document writes plus a repair pass. A crash in the middle leaves work for the reconciler instead of rolling back.
- **Schema changes** are upgrade functions applied when a document is read.

Expected limits, to be confirmed by the test suite: quotas and counters are only eventually exact; list screens with free filtering and sorting are slower; a failed upgrade cannot always be rolled back. It is not recommended for production, and the setup wizard says so.

What does not live here: metrics, logs and traces (telemetry store), images and build artifacts (registry), build caches.

## Database resources and templates

User-facing databases are templates, not special cases (D23). A database is an ordinary resource created from a template; the core has no database-specific resource type.

**Quick add.** The canvas "Add" menu and the command palette have a "Database" entry listing the database templates, first-class engines first. One click creates it with defaults: a name, generated credentials, a volume, backups on. A "customise" link opens the normal template form for anyone who wants to change something first.

### Template format

Standard Compose with an `x-kild` extension block:

```yaml
services:
  postgres:
    image: postgres:17
    volumes: ["data:/var/lib/postgresql/data"]
x-kild:
  secrets:
    POSTGRES_PASSWORD: { generate: { length: 32 } }
  exports:
    DATABASE_URL: "postgresql://postgres:${POSTGRES_PASSWORD}@${service.host}:5432/postgres"
    DATABASE_UNPOOLED_URL: "..."
  volumes: { data: { backup: true } }
  health: { command: ["pg_isready"] }
  backup: { dump: ["pg_dumpall"], restore: ["psql"] }
  capabilities: { explorer: postgres, pooler: pgbouncer, ha: patroni, extensions: [pgvector, postgis, pg_cron] }
```

Compose as the base means the large existing catalogues can be imported. Importers for the Coolify and Dokploy template collections (both permissively licensed) fill the gallery quickly; first-party database templates are hand-written. Catalogues without a licence are not imported.

### First-class engines

Postgres, MySQL, MariaDB, Redis, Valkey and Dragonfly, MongoDB (with FerretDB offered as the open-source alternative), CouchDB, ScyllaDB, Qdrant, ClickHouse, SQLite and libSQL. Each declares capabilities so the UI shows only what applies.

### Explorer

One built-in table browser and SQL console, written once against a small "data access" capability that templates declare. The server opens the database connection on the private network; the browser never connects to a database.

- Postgres and MySQL: tables, rows, columns, a query console.
- Redis (and Dragonfly): key browser. MongoDB: document browser.
- CouchDB and Qdrant: databases or collections, a document browser and an HTTP console (one `METHOD /path` request plus a JSON body per run). ScyllaDB has no explorer (no CQL driver in the server); `kild shell` and `cqlsh` reach it.
- Read-only role by default, statement timeouts, an audit entry for every statement that writes.

Third-party explorers (pgweb, CloudBeaver) are available as sidecar templates for people who want them.

### Pooling, extensions, high availability

- **Pooling**: a PgBouncer toggle. It always exposes both a pooled and an unpooled URL, because transaction pooling breaks `LISTEN/NOTIFY`, advisory locks and some prepared statements.
- **Extensions**: an install panel for Postgres, backed by image variants.
- **High availability** (P4, built 2026-12-22, D360): Postgres through Patroni, etcd and a proxy, with **Make highly available** on the database's Data tab or `kild db ha`. It takes a backup first and restarts the database once, on its own volume and under its own address, so no variable changes. What the machines can offer is said before and shown ever after: with three it fails over by itself; with two you press **Promote**; with one it is "process-level": it survives a crashed process, not a dead machine. Its members, voters and proxies are ordinary services on the canvas, in one group that can be folded (`ui.canvas.group_parts`). Switching over is planned and loses nothing. Synchronous commits are a choice: without them a failover may lose what a replica did not have yet (`pgha.max_lag_on_failover`, and what was written since it was measured). Continuous recovery, scheduled backups, restores, password rotation and pooling go on. A major upgrade needs a single Postgres first. The way back is open for 7 days (`pgha.revert.window`). Other engines get templates with replicas, without a conversion. Guide: `site/src/content/docs/guides/postgres-high-availability.mdx`.
- **Major version upgrades**: a guided flow that snapshots first and can revert.

### Image and type

A database's Settings open with an **Image** section (D113, `core/api/ops_db_image.go`, `web/src/data/ImageSection.tsx`): the repository and tag it runs, the images it can switch to, a field for any image, and **Change type…**. Rows have a context menu (stage the switch, copy the reference).

- **Same engine.** The list is the template's own image, its `images` (pgvector, PostGIS, TimescaleDB, Railway's postgres-ssl), each with what it adds (`imageNotes`, extension titles) and a tag that keeps the running major version, and the engine's other products: Redis, Valkey and Dragonfly; MySQL and MariaDB. Each shows its risk: *Keeps data*, *New major*, *Other product* or *Unknown*. Switching stages the image in the draft; the resource keeps its id, name, variables and backups. Another product also takes that product's start command, ready check, superuser login and template metadata (so backups use its tools), and where it reads a variable under another name, that name is added as a reference to the old one (`MARIADB_ROOT_PASSWORD: ${{ MYSQL_ROOT_PASSWORD }}`), because the data was initialised with the old value.
- **Risky switches** (another major version, another product, an image Kild doesn't know) ask first, say why (Postgres refuses another major's files; MariaDB can't open a MySQL 8 data directory; Valkey can't load Redis 7.4+ snapshots), and offer **Back up now**. Kild's backups are a dump made with the engine's own tool, so they restore across versions and products. With **Start on an empty volume** (on by default for major and product switches, `ui.data.fresh_volume_on_risky`) the database gets a new volume of the same size at the same path and the old one stays in the environment, detached, with its data: deploy, then restore the backup into it. Switching back to the old image and reattaching the old volume is the rollback.
- **Change type** (Postgres → MySQL) can't carry data. It asks for the name typed, lists the references to this database that the new type doesn't export (they stop resolving), and stages a replacement through the template path: a fresh database of the new type in the same place and under the same name (so `${{ name.KEY }}` keeps resolving where the new type has KEY), the old database and its pooler deleted, its volumes kept detached with the data, and services that started after it starting after the new one. Deploying asks once more, as for any delete.

API: `GET /v1/resources/{id}/database/images`, `POST /v1/resources/{id}/database/image` (`image`, `freshVolume`, `confirm`), `POST /v1/resources/{id}/database/replace` (`templateId`, `values`, `name`, `confirm`). Without `confirm` (the database's name) a risky switch or a type change answers 428 `confirmation_required` with the explanation; another engine's image is refused with 422 `engine_mismatch`, the same engine's template as a type with 422 `same_engine`.

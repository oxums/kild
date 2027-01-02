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
| `inputs` | The values asked for when adding it: see Inputs below. The original form `{name, title, description, default, options, setting, required}` still works. |
| `buckets` | Kild buckets the stack needs: see Buckets below. |
| `generate` | Values made when the template is staged that depend on each other (a JWT signed with a generated secret, an RSA key set): see Generated values below. |

## Per-service `x-kild`

| Key | Meaning |
|---|---|
| `name` | Resource name (default: the service key). A clash gets `-2`, `-3`… |
| `kind` | `service` (default) or `database`. |
| `icon` | `{kind: emoji\|lucide\|svgl, value, color}`. |
| `exports` | Variables other services reference as `${{ Name.KEY }}`. They are stored as variables on the resource (as Railway does), so they can be edited. |
| `connect` | Exports a service gets when it is connected (quick add's "Connect to", `POST /v1/environments/{id}/connect`). |
| `engine` | `postgres`, `mysql`, `redis`, `mongo`, `couchdb` or `qdrant`: turns on the explorer. |
| `port` | The port clients use on the private network. |
| `pooler` | Template id of its connection pooler (`pgbouncer`). |
| `extensions` | Postgres extensions the image lacks and an image that has them; `$${MAJOR}` is filled with the running major version. |
| `backup` | `{dump, restore}` commands run inside the container (`core/backup` reads them through `GET /v1/resources/{id}/database`). |
| `images` | Other image repositories that are the same engine: an imported Compose service running one of them adopts this template. |
| `imageNotes` | What each image repository adds, by repository (the template's own too): shown when switching a database's image (docs/08-data-and-storage.md "Image and type"). |
| `domains` | Public domains and TCP/UDP ports created with it (see Domains). |
| `when` | Keep the service only while this condition holds (see Conditions). |
| `superuser` | How to get into the app the first time: a setup link or the admin login (see Superuser setup). |
| `group` | The canvas group the resource joins (its label). |
| `gpu` | GPUs of each replica (D381): `{count, vendor, model, when}`; `count` is 1 if left out, `vendor` is `nvidia`, `amd` or `intel`. It is refused in a project that may not use GPUs. What a Compose file asks for (`gpus`, a reserved device with the capability `gpu`, `runtime: nvidia`, `/dev/kfd`) becomes the same setting, and there such a project gets the service without one, with a note. |
| `config` | Service settings the template sets (D290), plain values only, from this list: `healthcheckPath`, `healthcheckTimeout`, `livenessChecks`, `livenessInterval`, `livenessThreshold`, `drainingSeconds`, `autoDeploy`, `waitForCi`, `watchPaths`, `builder`, `staticDir`, `skipBuilds`, `buildCache`, `volumeOwner`, `architecture`, `ingressLimit`, `egressLimit`, `workflows`, `imageUpdates`, `imageUpdateTrack`, `imageUpdatePattern`, `imageUpdateSkip`, `imageUpdateSoak`, `imageUpdateRollback`. Any other key fails to load. A database that adopts a bundled template keeps its own `group`, `config`, `domains` and `superuser`. |

Top-level volumes take `x-kild: {size, backup}`.

## Inputs

`x-kild.inputs` is a list of values the person adding the template chooses; `${NAME}` uses one anywhere in the file. The old form `{name, title, description, default, options, setting, required}` still works unchanged.

| Key | Meaning |
|---|---|
| `name` | `UPPER_SNAKE` name used as `${NAME}`. |
| `title`, `description`, `placeholder` | Label, help line under the field, placeholder. |
| `type` | `string` (default), `boolean` (a switch; `true`/`false`), `number`, `secret` (masked field), `enum` (a list). Without a type, an input with `options`, `source` or `setting` is an `enum`. |
| `default` | The value when nothing is chosen. May use earlier inputs: `default: "${NAME}-data"` (a computed default). `latest` on a sourced input is its first option. A boolean defaults to `false`. |
| `options` | Plain strings or `{value, label}` objects (`- { value: PAPER, label: Paper }`); the label is shown, the value used. A closed list, unless `setting` or `source` is set. |
| `setting` | A config entry holding `"a, b, c"`: its options, first is the default (database versions). |
| `source`, `fallback` | Options fetched over HTTPS (see Sources and security). |
| `required` | Must be filled in; a required boolean must be on (an EULA). |
| `link` | A page to read before answering, shown next to the field ("Read it"). |
| `group` | Inputs with the same group are shown together under it; a group named `Advanced` starts folded. |
| `pattern` | A regular expression (Go RE2) the whole value must match. |
| `min`, `max`, `unit` | A number's range (a slider when both are set) and its unit (`GiB`, `players`). |
| `when` | A condition (below): the input is shown and checked only while it holds. |

The server checks every value when rendering (`expand` in `core/templates`) and the form checks the same way as you type (`web/src/templates/logic.ts`): a hidden input is skipped, a required boolean says "must be turned on to continue", a number names its range and unit.

`x-kild.when` on a service keeps the service only while a condition holds (an optional worker or a map renderer); removing every service is an error.

## Conditions

`when` (on an input, a service, a domain or a source) and `${COND ? a : b}` use one small language, modelled on GitHub Actions' `if:` and Helm's `if`, kept inside a YAML string so the file stays valid Compose:

| Form | Example |
|---|---|
| Truthy | `${EXPOSE}`: anything but `""`, `false`, `0`, `no`, `off`, `null` |
| Compare | `${TYPE} == PAPER`, `!=`, `<`, `<=`, `>`, `>=` (numbers as numbers, then versions: `1.9 < 1.20`, `26.4-rc-1 < 26.4`) |
| Combine | `!${A} && (${B} \|\| ${C} == "x y")`; quote values with spaces |
| Bare name | `SERVER_TYPE == PAPER`: a bare input name left of a comparison (or alone) is that input |
| Conditional value | `EULA: "${EULA ? TRUE : FALSE}"`, `${TYPE == FABRIC ? fabric : 'paper mc'}`; no `: b` gives `""` |

Write a conditional value in quotes when it contains `: ` (YAML would read a mapping). Operands are interpolated one by one, so a value holding an operator never changes the expression. A condition that can't be parsed is refused when the template loads.

## Sources and security

An input can fetch its options from a JSON API when the form opens, and again when an input its source uses changes (Minecraft versions per server software):

```yaml
- name: MC_VERSION
  type: enum
  default: latest
  source:
    - when: SERVER_TYPE == VANILLA
      url: https://piston-meta.mojang.com/mc/game/version_manifest_v2.json
      path: versions        # dot-separated keys; * takes every value of an object or array (versions.*)
      value: id             # in a list of objects, the field that is the value (label: the shown one)
      filter: { type: release }
      match: '^\d+(\.\d+)+$'
      depends: [SERVER_TYPE]
      sort: semver-desc     # semver-asc, alpha, alpha-desc, none
      limit: 30
  fallback: [{ value: LATEST, label: Latest release }]
```

`source` is one object or a list; the first whose `when` holds is used. `${INPUT}` in `url` is filled with that input's value, URL-escaped. `POST /v1/templates/options` (`{templateId|source, input, values}`) returns `{options, labels, fallback, reason, url, fetchedAt}`; the Add picker shows a "Fetching the list…" line while it runs and a notice with the reason when the fallback is shown.

The server fetches, never the browser. Following the OWASP SSRF Prevention Cheat Sheet:

- HTTPS only (`templates.sources.allow_http`, off), no credentials in the URL, no proxy.
- Bundled templates may fetch any public host; a template you import may fetch only hosts listed in `templates.sources.allowed_hosts` (comma-separated, `*.example.com` allowed; empty by default).
- The address is checked after DNS resolution, in the dialer: loopback, private, link-local (169.254.169.254), CGNAT, multicast and other special ranges are refused (`templates.sources.allow_private`, off). Each redirect (at most 3) is checked again.
- `templates.sources.timeout` (5s), `max_bytes` (4 MiB), `cache_ttl` (30m), `error_ttl` (1m, failures), `max_options` (200) and `user_agent` are settings. Each error names the setting to change.
- When a source can't be used (offline, refused, a bad answer) the input offers its `fallback` list, with the reason. A bundled template must have one (the catalog refuses it otherwise).

## Domains

`x-kild.domains` on a service lists the public addresses it gets when added:

```yaml
x-kild:
  domains:
    - port: 2368                               # a generated https domain routed to port 2368
    - kind: tcp
      port: 25565                              # a TCP proxy: tcp.<base>:<public port>
    - { port: 9000, when: "${EXPOSE_CONSOLE}" }
```

| Key | Meaning |
|---|---|
| `kind` | `http` (default; `https` is the same) gets a generated domain `<name>-<suffix>.<ui.forms.domains.base>`; `tcp` or `udp` gets a public port on `tcp.<base>`/`udp.<base>` from `ui.forms.domains.tcp_port_min…max`. |
| `port` | The container port. `http` defaults to the service's first port. |
| `publicPort` | TCP/UDP only: this public port instead of a free one from the pool (D82). For apps that tell clients their own port (WebRTC media), set it to the container port. Staging refuses a port that is taken, naming who has it. |
| `when` | Created only while the condition holds. |

They are created through the same path as the Domains settings (`config.domains`, public ports from the pool), so `${{ KILD_PUBLIC_DOMAIN }}`, `${{ KILD_TCP_PROXY_DOMAIN }}` and `${{ KILD_TCP_PROXY_PORT }}` resolve on the first deploy. `PORT` is the first `http` domain's port; an `http` domain on another port gets it as its own target port (`targetPort`, D73), so one service can serve several web ports on several domains (MinIO: the S3 API on 9000, the console on 9001). The preview names the exact host ("Ghost gets https://ghost-x1y2.apps.example.com"); the suffix is derived from the environment and name, so the host staged is the host shown. More domains than `ui.forms.domains.max` (or TCP/UDP ports than `max_tcp`) is refused with the setting to raise. Databases can't have domains.

When `ui.forms.domains.base` is empty the template is still added: the domain is stored without a host and shows as pending in Settings › Networking with the setting to set, then Generate fills it in.

## Buckets

A stack that stores files uses a Kild bucket instead of shipping MinIO (D79). Each key under top-level `x-kild.buckets` becomes a bucket staged with the services:

```yaml
x-kild:
  buckets:
    files:
      name: Files          # the bucket's name on the canvas (default: the key); numbered if taken
      publicRead: false    # anonymous GET of objects
      maxSize: 5GiB        # quota, optional
      when: ${STORAGE == "s3"}   # optional condition
```

Services reference it like a service: `${{ files.ENDPOINT }}`, `${{ files.BUCKET }}`, `${{ files.REGION }}`, `${{ files.ACCESS_KEY_ID }}`, `${{ files.SECRET_ACCESS_KEY }}`. A bucket key can't be a service key. The credentials are written when the bucket is created, after the services' first deployment began, so services that reference a new bucket are redeployed once its credentials exist. The endpoint is `s3.gateway.endpoint` (default the public URL's host on port 7690); on a local install set it to an address containers reach.

## Generated values

`${{ secret(32) }}` makes one value at a time. When values must agree with each other, `x-kild.generate` makes them once when the template is staged, in order, and each is used as `${NAME}` like an input (D81):

```yaml
x-kild:
  generate:
    - { name: JWT_SECRET, secret: 40 }                        # alphabet: optional
    - name: ANON_KEY
      jwt: { key: JWT_SECRET, claims: { role: anon, iss: supabase }, ttl: 87600h }
    - { name: JWKS_KEY, jwks: RS256 }                         # a key set with one new RSA private key
    - { name: JWKS_PUBLIC_KEY, publicOf: JWKS_KEY }           # the same set without the private fields
```

| Kind | Makes |
|---|---|
| `secret: N` | N random characters (8–4096) from `alphabet`, default letters and digits. |
| `jwt: {key, claims, ttl}` | An HS256 JWT signed with the earlier secret `key`: `claims` plus `iat` (now) and, with `ttl` (a Go duration), `exp`. |
| `jwks: RS256` | An RFC 7517 JSON Web Key Set with one 2048-bit RSA key (`kid`, `alg: RS256`, `use: sig`). |
| `publicOf: NAME` | The public half of an earlier `jwks`. |

A name can't be an input's. Values are made again on every render, so the preview shows different ones than the deploy stages; once staged they are ordinary variables. Supabase (its anon and service-role keys) and LobeHub (`JWKS_KEY`) use it.

## Superuser setup

Many apps need a first admin: a setup page anyone can claim until someone does (Ghost, n8n, Strapi), a default login (Umami), credentials from variables (MinIO, a database), or a one-time link the app prints when it starts (PocketBase). `x-kild.superuser` on a service says where to find it; it is stored as the service's `config.superuserSetup` (D77), so it can be edited in Settings › Superuser setup and added to any service, template or not. The service panel's Deployments tab shows it as a card: **Open** for a link, the user and a masked password with copy buttons for a login, and **Run** for a command. Do not write in `hint` that the login is only the first one: the card leaves such sentences out, and the user guide says it once for all apps.

```yaml
x-kild:
  superuser:
    title: PocketBase superuser
    kind: credentials            # url: a setup link; credentials: a user and password
    hint: Sign in to the dashboard at /_/.
    when: ${SUPERUSER}           # optional, templates only: a condition on the inputs
    from:                        # tried in order; the first that answers wins
      - env: { user: PB_SUPERUSER_EMAIL, password: PB_SUPERUSER_PASSWORD }
      - logs: { stream: runtime, regex: '(?P<url>https?://\S+/_/#/pbinstall/\S+)', rewrite: public }
      - command:
          title: Create a new superuser
          run: [sh, -c, '/pb/pocketbase superuser upsert … && echo "user: … password: …"']
          regex: 'user: (?P<user>\S+)\s+password: (?P<password>\S+)'
      - value: { url: /login, user: admin, password: umami }
```

| Source | Reads |
|---|---|
| `env` | The service's variables named for `user`, `password` and `url`, resolved as the next deployment gets them (references included). Every one it names must be set. A sealed variable is never shown. Loading the template checks the names are in the service's environment or exports. |
| `logs` | The first line of the **current** deployment's `runtime` (stdout and stderr, the default) or `build` logs that `regex` matches, oldest first. Kild matches the raw lines as they arrive, before log redaction masks tokens, and keeps the values in memory; after a Kild restart it searches the newest `superuser.logs.max_lines` stored lines within `superuser.logs.lookback` (a match that redaction masked says to restart the service so the app prints it again). |
| `command` | `run` (Compose's exec form) in the first running replica, only when someone clicks Run; its output (stdout and stderr, the first `superuser.command.max_bytes`) is matched with `regex`. Stopped after `superuser.command.timeout`; what it printed so far is still matched. |
| `value` | Fixed text: an app's documented default login, or a setup path. |

`regex` is RE2 (Go). Named groups `user`, `password` and `url` fill those fields; otherwise `group` (a number or a name; default 1, or the whole match when there are no groups) fills `url` for `kind: url` and `password` for `kind: credentials`. `rewrite: public` replaces a matched link's scheme, host and port with the service's first public domain (apps print the address they bind, `http://0.0.0.0:8080/…`); with no public domain the link uses the private address and the card says how to add a domain. A link that starts with `/` is always on the public domain. In a template, Compose interpolation applies here too: write `$$` for a `$` in `regex` (an end anchor) or `run` (a shell variable).

A template that can't work is refused when it loads, naming the template and the field (`template x.yaml: services.app.x-kild.superuser.from[0].logs.regex "(oops": missing closing )…`); the API refuses the same for `config.superuserSetup`.

Who sees it: people who can edit the environment; every reveal and run is audited ([13-security.md](13-security.md#superuser-setup)). `GET /v1/resources/{id}/superuser` answers what was found (`has`, each source's status and the reason when nothing was); `?reveal=true` adds the values; `POST /v1/resources/{id}/superuser/run` (`{index}`) runs a command source. CLI: `kild superuser [service]`, `kild superuser [service] --run`.

Bundled templates that have one: PocketBase (variables, then the installer link from the runtime logs, then a command that creates a superuser), Ghost (`/ghost/#/setup`), n8n (`/`), Uptime Kuma (`/setup`), Umami (its default `admin`/`umami`), MinIO and Cap (variables), NocoDB (`/#/signup`), Twenty and It's a Plan (`/`: the first account is the admin), Odoo (`ODOO_ADMIN_EMAIL`, `ODOO_ADMIN_PASSWORD`), Strapi and Instatic (`/admin`), LibreChat (`/register`), Typebot (`/signin`), Cal.com (`/auth/setup`), Minecraft (the RCON password, when RCON is on), pgweb, WordPress (`/wp-admin/install.php`), Gitea and Forgejo (`/user/sign_up`: the first account is the admin), GitLab (`root` and `GITLAB_ROOT_PASSWORD`), code-server, Grafana, MediaWiki, Meilisearch, RabbitMQ, Elasticsearch, Zero, Hermes Agent, Supabase (Studio's basic-auth login) and LiveKit (variables), MeTube (the Caddy basic-auth login, when on), Convex (a command that prints the admin key), LobeHub (`/signup`), Appwrite (`/`: the first account owns the console), Immich (`/auth/register`), Gotify, YOURLS, Gotenberg (when public), Glance, RustFS, copyparty, Open WebUI, SFTPGo, ArchiveBox, Medusa, neko, KasmVNC and Fluxer's setup token (variables), ConvertX (`/setup`), Gogs (`/user/sign_up`), Penpot (`/#/auth/register`), AFFiNE (`/admin/setup`), Jellyfin (the setup wizard), Kener (`/account/signin`), PostHog (`/signup`), Plausible (`/register`), Activepieces (`/sign-up`), Windmill (its default login), Logto (the Admin Console), World Monitor (the operator key) and RSSHub (the access key), and the databases with a root password (Postgres, MySQL, MariaDB, MongoDB, CouchDB, ClickHouse, Redis, Valkey, Dragonfly).

## Building from a git repository

`build.context` may be a git URL, as in the Compose spec: the service builds from that repository with Kild's build pipeline instead of an image.

```yaml
services:
  api:
    build:
      context: https://github.com/org/repo.git#main:services/api   # ref and folder are optional
      dockerfile: docker/Prod.Dockerfile                          # relative to the folder
      args: { NODE_VERSION: "22" }
  web:
    build: https://github.com/org/web.git#v1.4.0                  # the short form
```

| Part | Becomes |
|---|---|
| The repository (`https://…/x.git`, a GitHub/GitLab/Bitbucket/Codeberg URL, `git@host:org/x.git`, `ssh://`, `git://`, `github.com/org/x`) | `source.repo` = `host/org/x` |
| `#ref` | `source.branch`. A version-like ref (`v1.4.0`, `1.2`) is read as `refs/tags/<ref>`; a commit hash and a full `refs/…` are kept as they are. |
| `:folder` | `rootDirectory` |
| `dockerfile` | `dockerfilePath` (with `builder: dockerfile`) when it isn't `Dockerfile`; otherwise the builder uses a Dockerfile if there is one, else Railpack. |
| `dockerfile_inline` | `dockerfileInline` (with `builder: dockerfile`): the Dockerfile's text, built instead of the repository's (D72). Giving both `dockerfile` and `dockerfile_inline` is an error, as in Compose. |
| `args` | Variables of the service (Kild passes a service's variables to its build). |

A public repository needs no setup: with no source provider knowing it, the builder clones it anonymously over HTTPS. A private one needs a source provider that can read it: connect GitHub (Settings › Components › `g/github`) and install the Kild GitHub App on the repository; credentials written in the URL are dropped. A local context (`.`, `./app`) still adds the service without a source (note), and a remote tarball isn't supported.

`dockerfile_inline` also works without a repository: a service with only `build: { dockerfile_inline: … }` builds with an empty context, for a Dockerfile that downloads what it needs (`pocketbase` below). Compose interpolates the text like any other value, so write `$$` for a `$` the Dockerfile keeps (`$${PB_VERSION#v}`, `$$PATH`); `${INPUT}` puts an input's value in. The text is limited by `deploy.build.dockerfile_inline_max_bytes`; the service's Build settings show it for editing.

## What Compose fields become

| Compose | Kild |
|---|---|
| `image` | The source image. |
| `build` | A git URL context builds from that repository (see Building from a git repository). A local context: a service without a source yet (note: give it a repository). |
| `environment` (map or list), `env_file` | Variables; `environment` wins over `env_file`. `env_file` contents are sent with the import. |
| `ports`, `expose` | `PORT` = the first `http` domain's port, else the first container port (services); other `http` domains keep their own port as `targetPort`. A published port on a service without `x-kild.domains` adds a note to add a domain. |
| `volumes` (named or anonymous) | A volume resource per named volume, attached at the target. A volume used by a second service is attached only to the first (one writer). A bind mount whose file is known (Coolify `content:`, a Dokploy mount, or a file sent with the import under its path or name) becomes a file mount; other bind mounts are not carried over (note). |
| `command`, `entrypoint` | The start command (it replaces the image's entrypoint; an entrypoint override goes first). |
| `user` | The user the container runs as (`runAsUser`). |
| `restart` | `no` → never, `always`/`unless-stopped` → always, `on-failure[:n]` → on-failure with n retries. |
| `deploy.replicas`, `deploy.resources.limits.{cpus,memory}` | Replicas, CPU and memory limits. |
| `depends_on` | Layout order, and the start order (the resource's `dependsOn`): `service_healthy` → healthy, `service_completed_successfully` → completed, `service_started` and the list form → started. Wires come from references. |
| `healthcheck.test` | The health command (`healthcheckCommand`), run in the container until it passes: `[CMD, …]` (shell-quoted), `[CMD-SHELL, "…"]` or a string; `[NONE]`/`disable: true` turns it off. A bundled database template's healthcheck is adopted with its image. |
| Another service's name used as a host (`db`, `db:5432`, `user@db:5432`, `http://db/`) | `${{ db.KILD_PRIVATE_DOMAIN }}`, which also draws the wire. A bare name is rewritten only in host-like variables (`*HOST*`, `*URL*`, `*ADDR*`…). |
| A database image without `x-kild` (`postgres:16`, `redis:7`, `clickhouse/clickhouse-server`…) | Adopts the bundled template (every bundled database, with an explorer engine or not; a service that declares `kind: database` itself is kept as written): missing variables (a generated password), exports, explorer metadata and a data volume. |
| `networks`, `labels`, others | Not carried over; listed in the notes. |

## API

| Operation | |
|---|---|
| `GET /v1/templates`, `GET /v1/templates/{id}` | The gallery (inputs with options resolved from config), one template with its source. |
| `POST /v1/environments/{id}/templates/render` | Preview: the plan (with each service's `domains` and their hosts, `git` sources, start `conditions`) and notes. Changes nothing. |
| `POST /v1/templates/options` | A sourced input's options for the values chosen so far (or the fallback with the reason). |
| `POST /v1/environments/{id}/templates/deploy` | Stage a bundled template (`templateId`) or any Compose file (`source`), with `values`, `envFiles`, `skip`, `name`, `position`, `connectTo`, `format` (`auto`, `compose`, `coolify`, `dokploy`) and `dokployConfig`. Adding a database is refused (403 `quota_exceeded`) when the project is over its database storage quota. |
| `POST /v1/environments/{id}/variables/import` | Stage a `.env` file onto a resource or as shared variables. |
| `POST /v1/environments/{id}/connect` | Stage the reference variables that connect a service to a database. |
| `GET /v1/resources/{id}/database/images`, `POST /v1/resources/{id}/database/image`, `POST /v1/resources/{id}/database/replace` | A database's image switches within its engine and type changes (D113): the images come from the database templates' `images`, `imageNotes` and engines, a type change renders the new template in the database's place. |
| `GET /v1/resources/{id}/superuser`, `POST /v1/resources/{id}/superuser/run` | A service's superuser setup link or login (see Superuser setup). |
| `GET /v1/templates/hub` | The hub: the bundled index (`templates/index.json`) plus the private templates of your workspaces (`?workspace=` for one). A template that doesn't load is listed with `broken: {what, why, fix}`. |
| `GET /v1/workspaces/{id}/templates`, `GET` / `DELETE /v1/workspaces/{id}/templates/{tid}`, `POST /v1/workspaces/{id}/templates` | A workspace's own templates (see Workspace templates). |
| `GET /v1/templates/workspaces` | The workspaces you may keep templates in: `canEdit` and `maxBytes` of each. |
| `POST /v1/environments/{id}/template/export` | Make a template from the environment (see Save as template). Changes nothing. |

Settings: `templates.sources.*` (see Sources and security), `ui.templates.options_stale` (how long the form reuses fetched options), `templates.volume.size`, `templates.gallery.enabled`, `templates.versions.{valkey,clickhouse,libsql}`, `db.pooler.image_tag` (PgBouncer, pinned by digest), the `ui.add.versions.*` entries the database inputs name, `ui.add.compose_max_services` (also enforced by the server), and `superuser.logs.max_lines`, `superuser.logs.lookback`, `superuser.command.timeout`, `superuser.command.max_bytes`, `superuser.rate.count`, `superuser.rate.window` (Superuser setup), `templates.private.max`, `templates.private.max_bytes`, `templates.export.pin` and `flags.templates` (workspace templates and export), and `ui.templates.hub_card_width`, `ui.templates.hub_close_matches`, `ui.templates.report_url`, `ui.templates.export_preview_debounce` (the hub and the export wizard).

## The hub

`/templates` lists every bundled template and your workspaces' own: search (fuzzy, over title, description, tags, service names and images), category and tag filters, and deep links (`/templates/<id>`, with the filters in the query). The hub reads one index, `templates/index.json`, made by `kild gen-templates-index` as part of `just gen` and checked by `TestTemplateIndexCurrent` (D287): after changing a template, run `just gen`, or `KILD_UPDATE_TEMPLATES_INDEX=1 go test ./core/templates -run TestTemplateIndexCurrent`. Every bundled template needs `x-kild.title` and `x-kild.category`.

## Workspace templates

A workspace keeps its own templates (D288): Save as template, Duplicate as my template in the hub, Add from file in Settings › Templates, or `POST /v1/workspaces/{id}/templates` with `{source, slug?, title?, onTaken?}`. At most `templates.private.max` (100) per workspace and `templates.private.max_bytes` (256 KiB) each; the file must load. An id equal to a bundled one gets a `my-` prefix, a taken one `-2`, unless `onTaken` is `refuse` (409 `template_exists`) or `replace` (changes the one there). They are loaded again whenever they are listed, so one that a newer Kild reads more strictly shows as broken with the reason instead of failing.

## Save as template

The environment's context menu (Save as template…), `kild templates export`, or `POST /v1/environments/{id}/template/export` turn the deployed environment into a template (D289): pick the resources, decide each secret, pin the images, then copy, download or save it.

- **Secrets are never copied unless you say so.** Sealed values become required inputs (or `${{ secret(32) }}`), even when keep is asked. A value a bundled template generated is generated again. A secret-looking name or a random-looking value defaults to generate (random) or an input; keep writes it as is.
- **Wires and volumes travel, data doesn't.** References between exported resources keep working; one to a resource left out becomes a required input. Volumes keep their size and mount, not their files.
- **What belongs to this environment stays.** Custom domains, tunnel exposures, public ports, ids, access policies and registry logins are left out; generated domains come back with a new host.
- **Not included** lists what a template can't hold, with why and what to do: uploads (push the code to git), functions, sandboxes, crons, static sites, queues, key-value stores, binary files.
- Images keep their tag, or with pin digest (`templates.export.pin`) the digest of their last deployment.

```
kild templates export --env production --service web --service Postgres --secret res_123/STRIPE_KEY=input -o shop.yaml
kild templates export --save --title "Shop"
```

## Bundled templates

Databases: Postgres (with PgBouncer as its `pooler`), MySQL, MariaDB, MongoDB, Redis, Valkey, Dragonfly, CouchDB, ScyllaDB, Qdrant, ClickHouse, libSQL and SQLite. Dragonfly speaks the Redis protocol and uses the Redis explorer; CouchDB and Qdrant get an HTTP explorer; ScyllaDB, ClickHouse, libSQL and SQLite have no explorer engine yet, so they have no explorer and no size measurement (Qdrant has an explorer but no size measurement). Every one of them is backed up: Dragonfly as an RDB snapshot, CouchDB as a tar of its shard files, Qdrant as a full storage snapshot and ScyllaDB as its schema plus one CSV per table. SQLite runs `sqlite-web` over a volume, behind a generated password, and exports `SQLITE_PATH`. Apps: Ghost, MinIO (`pgsty/minio`, since MinIO publishes no free images; its console gets the domain; Kild routes one web port per service, so the S3 API stays private), n8n, pgweb (behind `PGWEB_AUTH_USER`/`PGWEB_AUTH_PASS`), Umami and Uptime Kuma, each with a generated domain; Minecraft, PocketBase and Strapi.

- `minecraft`: `itzg/minecraft-server` with a TCP proxy for 25565 (players connect to the `MINECRAFT_ADDRESS` it exports, `${{ KILD_TCP_PROXY_DOMAIN }}:${{ KILD_TCP_PROXY_PORT }}`). The EULA is a required switch with its link; the version list is fetched live per server software (Mojang's manifest, PaperMC Fill v3, Purpur and Fabric meta) with "Latest release" as the fallback; memory, difficulty, game mode, seed, players, whitelist and optional private-only RCON; the world volume is backed up.
- `pumpkin`: PumpkinMC (`ghcr.io/pumpkin-mc/pumpkin`), a Minecraft Java server in Rust without a JVM, with the same TCP proxy and `MINECRAFT_ADDRESS`. It follows the moving `latest` tag and updates itself (`imageUpdates: auto`, a switch in the form). Pumpkin has no environment variables, so each start writes the variables into their keys of `/pumpkin/pumpkin.toml` and keeps the rest of the file; delete a variable to manage its key in the file. Operators, the whitelist and the difficulty go through the server's console, a pipe at `/tmp/pumpkin/console` (`echo "op Notch" > /tmp/pumpkin/console` in the Terminal). No RCON or EULA (Pumpkin has neither), no Bedrock. The amd64 image needs an x86-64-v3 CPU.
- `ghost`: Ghost 6 with MySQL 8.4. It waits for MySQL to be healthy (the MySQL template's `mysqladmin ping` health command) and gets a generated domain, so `url` is never just `https://`; MySQL 8's default `caching_sha2_password` works with Ghost's `mysql2` driver.
- `pocketbase`: built with no repository from the Dockerfile in PocketBase's production guide (Alpine plus the release zip), inlined, for the build's platform. The `PB_VERSION` input lists releases from PocketBase's release server (the guide's download host), falling back to the guide's version; a version only on GitHub's releases is fetched from there. It serves on 8080 and keeps its data in `/pb/pb_data` (backed up). Change the version later in the Build settings' Dockerfile.
- `strapi`: Strapi publishes no image (a Strapi app is your project), so it builds from your repository (input), with PostgreSQL 17 and every key Strapi's Docker guide lists generated once. It builds with that guide's production Dockerfile, inlined, so the repository needs none; it needs npm's `package-lock.json` and `pg` (uploads are kept in `/opt/app/public/uploads`).

App stacks (each service that people open gets a generated domain on its first deploy through `x-kild.domains`; databases inside a stack adopt the bundled database templates):

- `typebot`: Typebot builder and viewer (each with a domain), PostgreSQL, MinIO (`pgsty/minio`, a maintained build: browsers upload with presigned URLs and read `public/` anonymously) with a public domain, and a one-shot bucket job. Needs SMTP (sign-in is by emailed link) and an admin email.
- `librechat`: LibreChat, MongoDB, Meilisearch (search) and the RAG API on pgvector (chat with files). Provider keys default to `user_provided`.
- `instatic`: Instatic CMS on SQLite; one volume holds the database and uploads.
- `itsaplan`: It's a Plan web, api and worker behind a Caddy proxy that serves the api at `/api` on the same host, with PostgreSQL and a Kild bucket for attachments. The Telegram bot is left out.
- `twenty`: Twenty CRM server and worker, PostgreSQL, Redis (`noeviction`) and a Kild bucket for files.
- `cap`: Cap CAPTCHA with Valkey.
- `nocodb`: NocoDB with PostgreSQL and Redis; it runs its job queue itself.
- `odoo`: Odoo with PostgreSQL; the first start creates the database and sets the admin login to the email given.
- `calcom`: Cal.com (Cal.diy) with PostgreSQL; optional SMTP.
- `spacetimedb`: SpacetimeDB standalone, data and signing keys on one volume.
- `imagor`: imagor image server with signed URLs; stateless.
- `wordpress`: WordPress (`wordpress:7-apache`) with MySQL 8.4; every key and salt generated; PHP memory limit as an input.
- `gitea`: Gitea 28 with PostgreSQL 17; installer locked (configured from variables), Actions on, optional SSH through a TCP proxy (`GIT_SSH_ADDRESS`).
- `forgejo`: Forgejo 17 with PostgreSQL (default), MySQL or MariaDB (an enum input; `when` keeps only the chosen one); like Gitea otherwise.
- `gitlab`: GitLab CE Omnibus behind Kild's TLS (`external_url` on the generated domain, nginx on 80, trusted proxies), generated root password, optional SSH, a memory limit input (at least 4 GiB) and a low-memory mode (fewer Puma and Sidekiq workers, no Prometheus).
- `code-server`: VS Code in the browser with a generated password; the home directory is a volume.
- `grafana`: Grafana 13 with a generated admin password, sign-up off and plugins to preinstall.
- `mediawiki`: MediaWiki 1.43 LTS with MariaDB 11.8, installed on first start by the maintenance CLI (site name, language, admin), uploads on; LocalSettings.php kept in a volume.
- `metube`: MeTube (yt-dlp web UI), optionally behind a Caddy basic-auth proxy (on by default: MeTube has no login).
- `searxng`: SearXNG with Valkey (limiter and cache), a generated secret, image proxy on.
- `privatebin`: PrivateBin (nginx-fpm-alpine), file storage in a volume.
- `meilisearch`: Meilisearch in production mode with a generated master key; public domain optional.
- `rabbitmq`: RabbitMQ 4 with the management UI (optional domain), generated admin password, `AMQP_URL` exported.
- `elasticsearch`: Elasticsearch 9 single node, security on (generated `elastic` password), heap and memory limit inputs; private by default. The host needs `vm.max_map_count=262144`.
- `github-runner`: a self-hosted GitHub Actions runner (`ghcr.io/actions/actions-runner`) registered once with a registration token for a repository or organization URL; the registration persists in a volume. No Docker socket, so container jobs and service containers are unavailable.
- `livekit`: LiveKit server (WebRTC SFU) with a generated API key and secret, its WebRTC UDP port (and optional TCP fallback) on fixed public ports (`publicPort`, D82), since the server advertises them. No TURN server: clients behind strict firewalls that block UDP and the TCP port can't connect.
- `zero`: Rocicorp Zero (zero-cache) with PostgreSQL started with `wal_level=logical`.
- `convex`: Convex backend, dashboard and a Caddy proxy for HTTP actions (each with a domain), on PostgreSQL; the admin key comes from the superuser command.
- `hermes-agent`: Nous Research's Hermes Agent gateway with its Webapp (config.yaml gets the `webapp` block on start), sign-in by generated basic-auth login, optional provider keys and API server.
- `lobechat`: LobeHub (LobeChat server edition) on ParadeDB (pg_search), Redis and a public-read Kild bucket; `JWKS_KEY` generated (`x-kild.generate`, D81). No agent gateway or SearXNG.
- `supabase`: Supabase from its official compose: Studio, Auth, PostgREST, Realtime, Storage (on a Kild bucket) with imgproxy, postgres-meta, edge functions (a small image with a main router) and `supabase/postgres`, behind a Caddy gateway with the official routes and apikey check. JWT secret and the anon and service_role keys are generated (D81). Analytics, Vector and Supavisor are left out.
- `appwrite`: Appwrite 2.8 console, API, realtime, one worker for all queues and the scheduler, on MariaDB 10.11, Redis, ClickHouse and a Kild bucket, behind a Caddy proxy with the official routes. Functions, sites and builds (they need the Docker socket) are left out.
- `immich`: Immich server and machine learning with Immich's Postgres 14 build (VectorChord, `dynamic_shared_memory_type=mmap` instead of `shm_size`) and Valkey; the library is one backed-up volume sized by an input; models unload when idle (`ML_MODEL_TTL`). No hardware transcoding or GPU, no external libraries (host mounts).
- `excalidraw`: Excalidraw with its own collaboration server (excalidraw-room, own domain); the web service rewrites the compiled-in collaboration URL at start. Both images publish only `latest`, pinned by digest; share links still use excalidraw.com's encrypted storage.
- `gotify`: Gotify 3.2 push server on SQLite; generated admin login (`GOTIFY_DEFAULTUSER_*`, applied on first start only), sign-ups off by default.
- `wastebin`: wastebin 3.9 pastebin on SQLite; signing key and password salt generated, so deletes survive restarts; runs as root (`user: "0:0"`), since the scratch image's user can't write a fresh volume.
- `yourls`: YOURLS 1.10 (official `-apache` image) with MySQL 8.4; generated admin password and cookie key, plugins in a volume. Click Install once at `/admin/`.
- `posthog`: PostHog from its official hobby compose (web, Celery and Temporal workers, plugins, capture, ingestion, session replay, feature flags, PersonHog) on PostgreSQL 15, ClickHouse (built with the repository's config), Redpanda, ZooKeeper, Redis and Valkey, behind a Caddy proxy with the hobby routes; two Kild buckets replace SeaweedFS. LLM analytics, logs and traces, error tracking, live events and browserless (PNG exports) are left out to stay under the service limit. Plan on 4 vCPU and 16 GB.
- `gotenberg`: Gotenberg 9 (Chromium and LibreOffice PDF API), private by default (`GOTENBERG_URL` exported); an optional public domain turns on basic auth with a generated login.
- `convertx`: ConvertX file converter; `JWT_SECRET` generated, sign-ups off (the first account is made at `/setup`), auto-delete and parallel-conversion inputs.
- `glance`: Glance dashboard configured from a variable (`GLANCE_PAGES`, the official starter pages; edit and redeploy), sign-in on by default with a generated password, weather location and units as inputs.
- `gogs`: Gogs 0.14 with PostgreSQL 17; `app.ini` written from `GOGS_APP_INI` on start (install page locked, secret generated), optional SSH through a TCP proxy (`GIT_SSH_ADDRESS`).
- `penpot`: Penpot 2.20 (frontend, backend, exporter, admin console, MCP) with PostgreSQL 17, Valkey and a Kild bucket for assets; secret key generated; sign-ups switch; optional SMTP (without it, emails go to the backend's logs and verification is off).
- `open-webui`: Open WebUI 0.14 with its data in one volume; admin created on first start (`ADMIN_EMAIL`, generated password); OpenAI-compatible URL and key as inputs; optional Ollama (off by default), on a GPU or the processor, that pulls a chosen model on first start.
- `ollama`, `vllm`, `llama-cpp`: model servers, each on one GPU of NVIDIA, AMD or Intel (the image follows the maker), Ollama and llama.cpp on the processor too. The model is an input and is downloaded on the first start into a volume without backups; the last two answer only once it is loaded, so their health check waits an hour. None has a password, so all stay private. "Use as Kild's assistant" on them fills in a provider (guides/gpus).
- `rustfs`: RustFS 1.0 (S3-compatible) on one volume; the S3 API (9000) and the console (9001, optional) each get a domain; root keys generated; `S3_*` exported.
- `copyparty`: copyparty 1.20 (`copyparty/ac`, thumbnails and FFmpeg); config written from variables on each start, a generated admin login, visitor access as an input (none by default), WebDAV over HTTPS, optional SFTP through a TCP proxy (`SFTP_ADDRESS`). No FTP, SMB or multicast.
- `send`: Send 3.5 (timvisee's Firefox Send fork) with Redis 8; uploads in a volume, cleaned hourly; upload size, expiry and download-count choices as inputs.
- `affine`: AFFiNE server and its migration job on PostgreSQL with pgvector and Redis; the server creates and keeps its signing key in its own config volume; full-text indexer off, as in the official file; optional SMTP.
- `jellyfin`: Jellyfin with config (backed up), cache and media volumes (the media size is an input); the setup wizard creates the admin. No hardware transcoding (no /dev/dri), no LAN discovery or DLNA; media is not backed up by default.
- `kener`: Kener 4 status page on SQLite with Redis for its queue; generated `KENER_SECRET_KEY`, `ORIGIN` on the generated domain; optional SMTP alerts.
- `sftpgo`: SFTPGo 2.8 with SFTP on a TCP proxy (`SFTP_ADDRESS`), web admin and client on a generated domain, optional WebDAV on a second domain, a generated admin login. No FTP; the defender is off (SFTP clients arrive through the proxy).
- `archivebox`: ArchiveBox 0.9 with built-in Sonic search (or ripgrep or SQLite) and optional headless Chromium (`--disable-dev-shm-usage`), a generated admin login, snapshot visibility and public submissions as inputs; archived pages replay without their JavaScript (one domain).
- `medusa`: Medusa built from your project's repository (`REPO`) with a production Dockerfile inlined (pnpm, yarn or npm by lockfile; the backend at the root or in `apps/backend`), PostgreSQL 17 and Redis; migrations and the admin user (`ADMIN_EMAIL`, generated password) on every start. No storefront.
- `plausible`: Plausible CE 3.2 with PostgreSQL 17 and its own ClickHouse (CE's low-resource and logging config written at start); sign-ups invite-only after the first account, optional MaxMind GeoLite2 and SMTP, `PLAUSIBLE_SCRIPT_URL` exported.
- `activepieces`: Activepieces (app and worker in one container, flow concurrency input) on pgvector/PostgreSQL 17 and Redis; code steps in V8 isolates (`SANDBOX_CODE_ONLY`) by default, since process sandboxes need CAP_SYS_ADMIN; optional SMTP.
- `neko`: neko 3 shared virtual browser (Firefox by default, Chromium, Chrome, Brave, Tor and others as an input) with generated admin and guest passwords, WebRTC on one fixed public UDP port (`publicPort`, UDPMUX), optional TCP fallback and public IP override. No TURN server.
- `rsshub`: RSSHub with an optional Redis cache (on by default) and optional browserless Chromium for browser routes, an optional `ACCESS_KEY`; `RSSHUB_URL` exported.
- `windmill`: Windmill with PostgreSQL 18: server, default workers (count and memory are inputs), a native worker, optional language servers behind a Caddy gateway with the official `/ws*` routes. No privileged workers or Docker socket, so jobs aren't PID-isolated and `# docker` jobs don't run.
- `logto`: Logto with PostgreSQL 17; the endpoint (3001) and the Admin Console (3002, through a small Caddy proxy so `ADMIN_ENDPOINT` can name its host) each get a domain; seed and alterations run on start.
- `fluxer`: Fluxer (chat with servers, DMs, voice and video) in its single official container with its own database and search, voice on fixed public ports 7881/tcp and 7882/udp (`publicPort`), a generated setup token, optional SMTP.
- `worldmonitor`: World Monitor (dashboard, AIS relay, Redis REST proxy, Redis) with seeders built from the release tag; shared secrets generated, an operator key for the API and MCP server, optional data-source and LLM keys. The dashboard is public by design.
- `kasmvnc`: a Linux desktop or single app (Ubuntu, Debian or Fedora desktop; Chrome, Firefox, Brave, VS Code, LibreOffice) from Kasm's images over KasmVNC, behind a Caddy proxy to its TLS-only port, generated login and home directory on a volume. No `shm_size`, so browsers inside may crash tabs on heavy pages.

## Importing Coolify and Dokploy templates

`format: auto` (the default) reads a Coolify template when the file uses `SERVICE_*` magic variables or Coolify's header comments, and a Dokploy blueprint when `dokployConfig` is set. CLI: `kild import compose <file|folder>` (a folder takes `docker-compose.yml` and a `template.toml` beside it), `kild import coolify <file>`, `kild import dokploy <folder> [--dokploy-config template.toml]`. In the web app, drop the `template.toml` into Environment files.

| Coolify | Kild |
|---|---|
| `# documentation`, `# slogan`, `# tags` | `docs` (tracking parameters removed), `description`, `tags`. |
| `SERVICE_USER_*`, `SERVICE_PASSWORD_*`, `SERVICE_PASSWORD_64_*`, `SERVICE_BASE64_*`, `SERVICE_REALBASE64_*`, `SERVICE_HEX_*`… | An input whose default is generated once, so every service that names it gets the same value. |
| `SERVICE_URL_<SVC>[_PORT]`, `SERVICE_FQDN_<SVC>[_PORT]` | `https://${{ svc.KILD_PUBLIC_DOMAIN }}` / `${{ svc.KILD_PUBLIC_DOMAIN }}`; with a port, the service gets an `x-kild.domains` entry on it (without one, a note to add a domain). |
| `exclude_from_hc` | Dropped (note). |

| Dokploy `template.toml` | Kild |
|---|---|
| `[variables]` with `${domain}`, `${password[:n]}`, `${base64[:n]}`, `${hash[:n]}`, `${uuid}`, `${randomPort}`, `${email}`, `${username}`, `${timestamp…}`, `${jwt…}` | Resolved at import. A variable used as a domain host becomes `${{ svc.KILD_PUBLIC_DOMAIN }}`. |
| `[config] env` (table or `K=V` list) | The `.env` that feeds `${VAR}`; your own `.env` wins. |
| `[[config.domains]]` | An `x-kild.domains` entry on its port (the service's `PORT`); a `path` adds a note. |
| `[[config.mounts]]` | File mounts for the `../files/<filePath>` binds. |

## Database storage quota

Every `db.size.interval` (default 15m, 0 turns it off) Kild measures each running database it has an explorer engine for (Postgres, MySQL/MariaDB, Redis and Dragonfly memory, MongoDB, CouchDB) and adds the sizes up per project and workspace against `quota.project.database_bytes` and `quota.workspace.database_bytes`. At `db.quota.warn_percent` (default 80) it sends `database.quota_warning`; at 100% it sends `database.quota_exceeded`, and explorer writes and new template databases are refused with a 403 `quota_exceeded` that names the setting. Statements that free space (`DELETE`, `DROP`, `TRUNCATE`; Redis `DEL`, `UNLINK`, `FLUSHDB`; Mongo `delete`, `drop`; CouchDB and Qdrant `DELETE`, `_purge`, `points/delete`) still run. With `db.quota.read_only` on (default off), Postgres and MySQL databases of a full project are also switched to read-only, and switched back once the project is under its quota. `GET` on a database returns `sizeBytes` and `sizeMeasuredAt`.

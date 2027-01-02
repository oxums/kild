// The in-browser template backend (?mock=1), faithful enough to
// core/api/ops_templates.go for the picker, the gallery, Compose and .env
// import and connect to feel real: bundled templates (a condensed copy of the
// repo's templates/*.yaml), renders that avoid name clashes and keep
// ${{ secret(n) }} in previews, and staging through the mock API's own
// create/update so the canvas shows the new nodes and wires.
//
// Try the failure paths: a Compose file with no services:, a required input
// left empty (pgweb's Postgres service), or a .env line without "=".
import { buildsOf, runsHere } from "./images";
import { ApiError } from "@/api/api";
import type { Changeset, Icon, ID, Resource } from "@/api/types";
import { parseCompose, splitImage } from "@/canvas/detect";
import { parseDotenv } from "@/panel/dotenv";
import { getSetting } from "@/settings/store";
import type { SettingKey } from "@/settings/defs.gen";
import { generateDomain } from "@/forms/widgets/Domains";
import { holds, interpolate } from "@/templates/cond";
import { connectKey, connectName, csv, effectiveValues, validateInputs } from "@/templates/logic";
import type { TemplatesApi } from "@/templates/api";
import type { ConnectedVar, DeployTemplateInput, DomainSpec, PlanDomain, PlanResource, StagedTemplate, TemplateInput, TemplatePlan, TemplateView } from "@/templates/types";
import { mockServer, startMock } from "./index";

interface Svc {
  key: string;
  name: string;
  kind: "service" | "database";
  icon?: Icon;
  image: string;
  env?: Record<string, string>;
  exports?: Record<string, string>;
  connect?: string[];
  engine?: string;
  port?: number;
  ports?: number[];
  command?: string;
  mounts?: { volume: string; path: string }[];
  dependsOn?: string[];
  /** Filled in from this bundled database template (as the server adopts by image). */
  adopt?: string;
  /** Public domains and TCP ports it gets (x-kild.domains). */
  domains?: DomainSpec[];
  /** Kept only while this condition holds (x-kild.when). */
  when?: string;
}

interface Tpl {
  view: Omit<TemplateView, "services" | "version"> & { version?: number };
  services: Svc[];
  /** Volume sizes in bytes by volume name. */
  sizes?: Record<string, number>;
}

const GiB = 2 ** 30;
const svg = (value: string): Icon => ({ kind: "svgl", value });
const emoji = (value: string): Icon => ({ kind: "emoji", value });
const ver = (setting: SettingKey, def: string): TemplateInput => ({ name: "VERSION", title: "Version", setting, default: def });
const db = (key: string, name: string, icon: Icon, image: string, engine: string, port: number, connect: string, env: Record<string, string>, exports: Record<string, string>, path: string): Svc => ({
  key,
  name,
  kind: "database",
  icon,
  image,
  engine,
  port,
  connect: [connect],
  env,
  exports,
  mounts: [{ volume: "data", path }],
});
const H = "${{ KILD_PRIVATE_DOMAIN }}";

const TEMPLATES: Tpl[] = [
  {
    view: { id: "postgres", title: "PostgreSQL", description: "The relational database. Connection URL, pooling, extensions and an explorer built in.", category: "database", tags: ["sql", "relational", "postgres", "pgvector"], icon: svg("postgresql"), docs: "https://www.postgresql.org/docs/", quickAdd: true, order: 1, inputs: [ver("ui.add.versions.postgres", "17")] },
    services: [
      db("postgres", "Postgres", svg("postgresql"), "postgres:${VERSION}", "postgres", 5432, "DATABASE_URL", { POSTGRES_USER: "postgres", POSTGRES_PASSWORD: "${{ secret(32) }}", POSTGRES_DB: "app", PGDATA: "/var/lib/postgresql/data/pgdata" }, {
        PGHOST: H,
        PGPORT: "5432",
        PGUSER: "${{ POSTGRES_USER }}",
        PGPASSWORD: "${{ POSTGRES_PASSWORD }}",
        PGDATABASE: "${{ POSTGRES_DB }}",
        DATABASE_URL: `postgresql://\${{ POSTGRES_USER }}:\${{ POSTGRES_PASSWORD }}@${H}:5432/\${{ POSTGRES_DB }}`,
      }, "/var/lib/postgresql/data"),
    ],
  },
  {
    view: { id: "redis", title: "Redis", description: "In-memory key-value store for caches, queues and sessions.", category: "database", tags: ["cache", "key-value", "queue", "nosql"], icon: svg("redis"), docs: "https://redis.io/docs/", quickAdd: true, order: 2, inputs: [ver("ui.add.versions.redis", "8")] },
    services: [
      {
        ...db("redis", "Redis", svg("redis"), "redis:${VERSION}", "redis", 6379, "REDIS_URL", { REDIS_PASSWORD: "${{ secret(32) }}" }, { REDISHOST: H, REDISPORT: "6379", REDISPASSWORD: "${{ REDIS_PASSWORD }}", REDIS_URL: `redis://default:\${{ REDIS_PASSWORD }}@${H}:6379` }, "/data"),
        command: 'redis-server --requirepass "$REDIS_PASSWORD" --save 60 1 --dir /data',
      },
    ],
  },
  {
    view: { id: "mysql", title: "MySQL", description: "The popular open-source relational database.", category: "database", tags: ["sql", "relational", "mysql"], icon: svg("mysql"), docs: "https://dev.mysql.com/doc/", quickAdd: true, order: 3, inputs: [ver("ui.add.versions.mysql", "8.4")] },
    services: [
      db("mysql", "MySQL", svg("mysql"), "mysql:${VERSION}", "mysql", 3306, "DATABASE_URL", { MYSQL_ROOT_PASSWORD: "${{ secret(32) }}", MYSQL_DATABASE: "app" }, {
        MYSQLHOST: H,
        MYSQLUSER: "root",
        MYSQLPASSWORD: "${{ MYSQL_ROOT_PASSWORD }}",
        MYSQLDATABASE: "${{ MYSQL_DATABASE }}",
        DATABASE_URL: `mysql://root:\${{ MYSQL_ROOT_PASSWORD }}@${H}:3306/\${{ MYSQL_DATABASE }}`,
      }, "/var/lib/mysql"),
    ],
  },
  {
    view: { id: "mariadb", title: "MariaDB", description: "The community-developed fork of MySQL.", category: "database", tags: ["sql", "relational", "mysql", "mariadb"], icon: svg("mariadb"), docs: "https://mariadb.com/kb/en/documentation/", quickAdd: true, order: 4, inputs: [ver("ui.add.versions.mariadb", "11.8")] },
    services: [
      db("mariadb", "MariaDB", svg("mariadb"), "mariadb:${VERSION}", "mysql", 3306, "DATABASE_URL", { MARIADB_ROOT_PASSWORD: "${{ secret(32) }}", MARIADB_DATABASE: "app" }, {
        MARIADBHOST: H,
        DATABASE_URL: `mysql://root:\${{ MARIADB_ROOT_PASSWORD }}@${H}:3306/\${{ MARIADB_DATABASE }}`,
      }, "/var/lib/mysql"),
    ],
  },
  {
    view: {
      id: "valkey",
      title: "Valkey",
      description: "Open-source (BSD) Redis fork; the same protocol and REDIS_URL.",
      category: "database",
      tags: ["cache", "key-value", "redis", "nosql"],
      icon: { kind: "lucide", value: "database-zap", color: "#6983ff" },
      docs: "https://valkey.io/docs/",
      quickAdd: true,
      order: 5,
      inputs: [{ name: "VERSION", title: "Version", options: ["8", "9", "7.2"], setting: "templates.versions.valkey", default: "8" }],
    },
    services: [
      db("valkey", "Valkey", { kind: "lucide", value: "database-zap", color: "#6983ff" }, "valkey/valkey:${VERSION}", "redis", 6379, "REDIS_URL", { REDIS_PASSWORD: "${{ secret(32) }}" }, { REDIS_URL: `redis://default:\${{ REDIS_PASSWORD }}@${H}:6379` }, "/data"),
    ],
  },
  {
    view: { id: "mongo", title: "MongoDB", description: "Document database. FerretDB is its open-source alternative.", category: "database", tags: ["document", "nosql", "mongo"], icon: svg("mongodb"), docs: "https://www.mongodb.com/docs/", quickAdd: true, order: 6, inputs: [ver("ui.add.versions.mongo", "9.0")] },
    services: [
      db("mongo", "MongoDB", svg("mongodb"), "mongo:${VERSION}", "mongo", 27017, "MONGO_URL", { MONGO_INITDB_ROOT_USERNAME: "mongo", MONGO_INITDB_ROOT_PASSWORD: "${{ secret(32) }}" }, {
        MONGO_URL: `mongodb://\${{ MONGO_INITDB_ROOT_USERNAME }}:\${{ MONGO_INITDB_ROOT_PASSWORD }}@${H}:27017`,
      }, "/data/db"),
    ],
  },
  {
    view: { id: "n8n", title: "n8n", description: "Workflow automation with PostgreSQL.", category: "starter", tags: ["automation", "workflows", "low-code"], icon: svg("n8n"), docs: "https://docs.n8n.io/hosting/", order: 10, inputs: [] },
    services: [
      {
        key: "n8n",
        name: "n8n",
        kind: "service",
        icon: svg("n8n"),
        image: "n8nio/n8n:latest",
        env: {
          DB_TYPE: "postgresdb",
          DB_POSTGRESDB_HOST: "${{ postgres.PGHOST }}",
          DB_POSTGRESDB_USER: "${{ postgres.PGUSER }}",
          DB_POSTGRESDB_PASSWORD: "${{ postgres.PGPASSWORD }}",
          N8N_ENCRYPTION_KEY: "${{ secret(32) }}",
          WEBHOOK_URL: "https://${{ KILD_PUBLIC_DOMAIN }}/",
        },
        ports: [5678],
        mounts: [{ volume: "n8n", path: "/home/node/.n8n" }],
        dependsOn: ["postgres"],
        domains: [{ kind: "http", port: 5678 }],
      },
      { key: "postgres", name: "postgres", kind: "service", image: "postgres:17", adopt: "postgres" },
    ],
  },
  {
    view: { id: "umami", title: "Umami", description: "Privacy-friendly web analytics with PostgreSQL.", category: "starter", tags: ["analytics", "privacy"], icon: emoji("📈"), docs: "https://umami.is/docs", order: 11, inputs: [] },
    services: [
      { key: "umami", name: "Umami", kind: "service", icon: emoji("📈"), image: "ghcr.io/umami-software/umami:postgresql-latest", env: { DATABASE_URL: "${{ postgres.DATABASE_URL }}", APP_SECRET: "${{ secret(32) }}" }, ports: [3000], dependsOn: ["postgres"], domains: [{ kind: "http", port: 3000 }] },
      { key: "postgres", name: "postgres", kind: "service", image: "postgres:17", adopt: "postgres" },
    ],
  },
  {
    view: { id: "ghost", title: "Ghost", description: "Publishing platform for blogs and newsletters, with MySQL.", category: "starter", tags: ["blog", "cms", "newsletter"], icon: emoji("👻"), docs: "https://ghost.org/docs/", order: 12, inputs: [{ name: "VERSION", title: "Version", type: "enum", options: ["6", "5"], labels: { "6": "Ghost 6", "5": "Ghost 5" }, default: "6" }] },
    services: [
      {
        key: "ghost",
        name: "Ghost",
        kind: "service",
        icon: emoji("👻"),
        image: "ghost:${VERSION}",
        env: { url: "https://${{ KILD_PUBLIC_DOMAIN }}", database__client: "mysql", database__connection__host: "${{ mysql.MYSQLHOST }}", database__connection__password: "${{ mysql.MYSQLPASSWORD }}" },
        ports: [2368],
        mounts: [{ volume: "content", path: "/var/lib/ghost/content" }],
        dependsOn: ["mysql"],
        domains: [{ kind: "http", port: 2368 }],
      },
      { key: "mysql", name: "mysql", kind: "service", image: "mysql:8.4", adopt: "mysql" },
    ],
  },
  {
    view: { id: "uptime-kuma", title: "Uptime Kuma", description: "Self-hosted uptime monitoring with a status page.", category: "starter", tags: ["monitoring", "status-page", "uptime"], icon: emoji("📶"), docs: "https://github.com/louislam/uptime-kuma/wiki", order: 13, inputs: [{ name: "VERSION", title: "Version", options: ["1", "2"], default: "1" }] },
    services: [{ key: "uptime-kuma", name: "Uptime Kuma", kind: "service", icon: emoji("📶"), image: "louislam/uptime-kuma:${VERSION}", ports: [3001], mounts: [{ volume: "data", path: "/app/data" }], domains: [{ kind: "http", port: 3001 }] }],
    sizes: { data: GiB },
  },
  {
    view: { id: "minio", title: "MinIO", description: "S3-compatible object storage: the S3 API and the web console each get a public domain.", category: "tool", tags: ["s3", "storage", "objects"], icon: svg("minio"), docs: "https://hub.docker.com/r/pgsty/minio", order: 20, inputs: [] },
    services: [
      {
        key: "minio",
        name: "MinIO",
        kind: "service",
        icon: svg("minio"),
        image: "pgsty/minio:RELEASE.2026-08-04T00-00-00Z",
        command: "minio server /data --console-address :9001",
        env: { MINIO_ROOT_USER: "minio", MINIO_ROOT_PASSWORD: "${{ secret(32) }}" },
        exports: { S3_ENDPOINT: `http://${H}:9000`, S3_ACCESS_KEY_ID: "${{ MINIO_ROOT_USER }}", S3_SECRET_ACCESS_KEY: "${{ MINIO_ROOT_PASSWORD }}" },
        connect: ["S3_ENDPOINT", "S3_ACCESS_KEY_ID", "S3_SECRET_ACCESS_KEY"],
        ports: [9000, 9001],
        mounts: [{ volume: "data", path: "/data" }],
        domains: [{ kind: "http", port: 9000 }, { kind: "http", port: 9001 }],
      },
    ],
  },
  {
    view: {
      id: "ollama",
      title: "Ollama",
      description: "Runs language models on your own machine, with an OpenAI-compatible API for the services beside it.",
      category: "tool",
      tags: ["ai", "llm", "gpu", "openai", "models"],
      icon: emoji("🦙"),
      docs: "https://docs.ollama.com/",
      order: 82,
      inputs: [
        { name: "GPU", title: "GPU", type: "enum", options: ["none", "nvidia", "amd", "intel"], labels: { none: "None", nvidia: "NVIDIA", amd: "AMD", intel: "Intel" }, default: "none", description: "It gets one for itself. Without one, small models (1B to 8B) answer slowly." },
        { name: "MODEL", title: "Model to pull", default: "qwen3:4b", description: "A name from https://ollama.com/library. It has to fit in the GPU's memory. Empty pulls nothing." },
      ],
    },
    services: [{ key: "ollama", name: "Ollama", kind: "service", icon: emoji("🦙"), image: "ollama/ollama:0.40.26", env: { OLLAMA_PULL: "${MODEL}" }, ports: [11434], mounts: [{ volume: "models", path: "/root/.ollama" }] }],
    sizes: { models: 50 * GiB },
  },
  {
    view: {
      id: "minecraft",
      title: "Minecraft",
      description: "A Minecraft Java server (itzg/minecraft-server): Paper, Purpur, Fabric or Vanilla, any version, with a public TCP port.",
      category: "starter",
      tags: ["game", "minecraft", "server"],
      icon: emoji("⛏️"),
      docs: "https://docker-minecraft-server.readthedocs.io/",
      order: 14,
      inputs: [
        { name: "EULA", title: "I accept the Minecraft EULA", type: "boolean", required: true, link: "https://aka.ms/MinecraftEULA", description: "Mojang requires it before the server starts." },
        { name: "SERVER_TYPE", title: "Server software", type: "enum", options: ["PAPER", "PURPUR", "FABRIC", "VANILLA"], labels: { PAPER: "Paper", PURPUR: "Purpur", FABRIC: "Fabric", VANILLA: "Vanilla" }, default: "PAPER" },
        {
          name: "MC_VERSION",
          title: "Version",
          type: "enum",
          default: "latest",
          description: "Live from the software's own version list.",
          sources: [
            { url: "https://fill.papermc.io/v3/projects/paper", path: "versions.*", depends: ["SERVER_TYPE"], when: "SERVER_TYPE == PAPER" },
            { url: "https://api.purpurmc.org/v2/purpur", path: "versions", depends: ["SERVER_TYPE"], when: "SERVER_TYPE == PURPUR" },
            { url: "https://meta.fabricmc.net/v2/versions/game", path: "", depends: ["SERVER_TYPE"], when: "SERVER_TYPE == FABRIC" },
            { url: "https://piston-meta.mojang.com/mc/game/version_manifest_v2.json", path: "versions", depends: ["SERVER_TYPE"], when: "SERVER_TYPE == VANILLA" },
          ],
          fallback: ["LATEST"],
          labels: { LATEST: "Latest release" },
        },
        { name: "MEMORY", title: "Memory", type: "number", min: 1, max: 32, unit: "GiB", default: "4", description: "The container's limit; the JVM takes 75% of it." },
        { name: "MOTD", title: "Message of the day", default: "A Kild Minecraft server" },
        { name: "DIFFICULTY", title: "Difficulty", type: "enum", group: "World", options: ["peaceful", "easy", "normal", "hard"], labels: { peaceful: "Peaceful", easy: "Easy", normal: "Normal", hard: "Hard" }, default: "easy" },
        { name: "GAMEMODE", title: "Game mode", type: "enum", group: "World", options: ["survival", "creative", "adventure", "spectator"], labels: { survival: "Survival", creative: "Creative", adventure: "Adventure", spectator: "Spectator" }, default: "survival" },
        { name: "SEED", title: "World seed", group: "World", placeholder: "Random" },
        { name: "MAX_PLAYERS", title: "Max players", type: "number", group: "Players", min: 1, max: 500, unit: "players", default: "20" },
        { name: "ONLINE_MODE", title: "Online mode", type: "boolean", group: "Players", default: "true", description: "Check accounts with Mojang (turn off only for offline LAN play)." },
        { name: "WHITELIST_ON", title: "Whitelist", type: "boolean", group: "Players", description: "Only listed players can join." },
        { name: "WHITELIST", title: "Allowed players", group: "Players", when: "${WHITELIST_ON}", pattern: "[A-Za-z0-9_, ]*", placeholder: "Notch, jeb_" },
        { name: "RCON", title: "RCON (private network only)", type: "boolean", group: "Advanced", description: "Remote console on port 25575, never public." },
      ],
    },
    services: [
      {
        key: "minecraft",
        name: "Minecraft",
        kind: "service",
        icon: emoji("⛏️"),
        image: "itzg/minecraft-server:latest",
        env: {
          EULA: "${EULA ? TRUE : FALSE}",
          TYPE: "${SERVER_TYPE}",
          VERSION: "${MC_VERSION}",
          DIFFICULTY: "${DIFFICULTY}",
          MODE: "${GAMEMODE}",
          MAX_PLAYERS: "${MAX_PLAYERS}",
          MOTD: "${MOTD}",
          ONLINE_MODE: "${ONLINE_MODE}",
          ENABLE_WHITELIST: "${WHITELIST_ON}",
          WHITELIST: "${WHITELIST}",
          ENABLE_RCON: "${RCON}",
          RCON_PASSWORD: "${{ secret(24) }}",
        },
        exports: { MINECRAFT_ADDRESS: "${{ KILD_TCP_PROXY_DOMAIN }}:${{ KILD_TCP_PROXY_PORT }}" },
        mounts: [{ volume: "data", path: "/data" }],
        domains: [{ kind: "tcp", port: 25565 }],
      },
    ],
    sizes: { data: 10 * GiB },
  },
  {
    view: {
      id: "pumpkin",
      title: "PumpkinMC server",
      description: "A fast, light Minecraft Java server written in Rust; it is early software, so keep backups of your world.",
      category: "starter",
      tags: ["game", "minecraft", "pumpkin", "rust"],
      icon: emoji("🎃"),
      docs: "https://docs.pumpkinmc.org/",
      order: 14,
      inputs: [
        { name: "VERSION", title: "Version", default: "latest", description: "latest is the newest release, nightly the newest build." },
        { name: "AUTO_UPDATE", title: "Update automatically", type: "boolean", default: "true", description: "Restarts the server on a new build when one is out." },
        { name: "MEMORY", title: "Memory", type: "number", min: 1, max: 32, unit: "GiB", default: "2" },
        { name: "MOTD", title: "Message of the day", default: "A Kild Pumpkin server" },
        { name: "DIFFICULTY", title: "Difficulty", type: "enum", group: "World", options: ["peaceful", "easy", "normal", "hard"], labels: { peaceful: "Peaceful", easy: "Easy", normal: "Normal", hard: "Hard" }, default: "normal" },
        { name: "GAMEMODE", title: "Game mode", type: "enum", group: "World", options: ["Survival", "Creative", "Adventure", "Spectator"], default: "Survival" },
        { name: "SEED", title: "World seed", group: "World", placeholder: "Random" },
        { name: "VIEW_DISTANCE", title: "View distance", type: "number", group: "World", min: 2, max: 32, unit: "chunks", default: "10" },
        { name: "MAX_PLAYERS", title: "Max players", type: "number", group: "Players", min: 1, max: 1000, unit: "players", default: "20" },
        { name: "ONLINE_MODE", title: "Check accounts with Mojang", type: "boolean", group: "Players", default: "true" },
        { name: "WHITELIST_ON", title: "Whitelist", type: "boolean", group: "Players", description: "Only listed players can join." },
        { name: "WHITELIST", title: "Whitelisted players", group: "Players", when: "${WHITELIST_ON}", pattern: "[A-Za-z0-9_, ]*", placeholder: "Notch, jeb_" },
        { name: "OPS", title: "Operators", group: "Players", pattern: "[A-Za-z0-9_, ]*", placeholder: "Notch" },
        { name: "TELEMETRY", title: "Send anonymous usage data", type: "boolean", group: "Advanced", default: "false" },
      ],
    },
    services: [
      {
        key: "pumpkin",
        name: "Pumpkin",
        kind: "service",
        icon: emoji("🎃"),
        image: "ghcr.io/pumpkin-mc/pumpkin:${VERSION}",
        env: {
          MOTD: "${MOTD}",
          DIFFICULTY: "${DIFFICULTY}",
          GAMEMODE: "${GAMEMODE}",
          SEED: "${SEED}",
          VIEW_DISTANCE: "${VIEW_DISTANCE}",
          MAX_PLAYERS: "${MAX_PLAYERS}",
          ONLINE_MODE: "${ONLINE_MODE}",
          ENABLE_WHITELIST: "${WHITELIST_ON}",
          WHITELIST: "${WHITELIST}",
          OPS: "${OPS}",
          TELEMETRY: "${TELEMETRY}",
        },
        exports: { MINECRAFT_ADDRESS: "${{ KILD_TCP_PROXY_DOMAIN }}:${{ KILD_TCP_PROXY_PORT }}" },
        mounts: [{ volume: "data", path: "/pumpkin" }],
        domains: [{ kind: "tcp", port: 25565 }],
      },
    ],
    sizes: { data: 10 * GiB },
  },
  {
    view: {
      id: "pgweb",
      title: "pgweb",
      description: "A web-based Postgres explorer next to your database (Kild's own explorer is built in).",
      category: "tool",
      tags: ["postgres", "explorer", "admin"],
      icon: { kind: "lucide", value: "table-2", color: "#336791" },
      docs: "https://github.com/sosedoff/pgweb",
      order: 51,
      inputs: [{ name: "DATABASE", title: "Postgres service", required: true, description: "The Postgres resource to open." }],
    },
    services: [
      { key: "pgweb", name: "${DATABASE}-pgweb", kind: "service", icon: { kind: "lucide", value: "table-2", color: "#336791" }, image: "sosedoff/pgweb:latest", env: { PGWEB_DATABASE_URL: "${{ ${DATABASE}.DATABASE_URL }}?sslmode=disable", PGWEB_AUTH_USER: "admin", PGWEB_AUTH_PASS: "${{ secret(24) }}" }, ports: [8081], domains: [{ kind: "http", port: 8081 }] },
    ],
  },
];

const byId = new Map(TEMPLATES.map((t) => [t.view.id, t]));
/** Images that are a bundled database (Compose imports adopt it, like templates.Catalog.Adopt). */
const ADOPT: Record<string, string> = { postgres: "postgres", "pgvector/pgvector": "postgres", "postgis/postgis": "postgres", redis: "redis", mysql: "mysql", mariadb: "mariadb", "valkey/valkey": "valkey", mongo: "mongo" };

const fail = (status: number, code: string, what: string, detail: string) => new ApiError(status, what, detail, code);
const clone = <T>(v: T): T => JSON.parse(JSON.stringify(v)) as T;

/** An input's options: its setting's list when it names a known one (versions), else its own. */
function optionsOf(i: TemplateInput): string[] | undefined {
  if (i.setting?.startsWith("ui.")) {
    const raw = getSetting(i.setting as SettingKey);
    if (typeof raw === "string" && csv(raw).length) return csv(raw);
  }
  return i.options;
}

function view(t: Tpl): TemplateView {
  const inputs = t.view.inputs.map((i) => {
    const options = optionsOf(i);
    return { ...i, options, default: options?.length && !options.includes(i.default ?? "") ? options[0] : i.default };
  });
  const defaults = Object.fromEntries(inputs.map((i) => [i.name, i.default ?? ""]));
  const services = t.services.flatMap((s) => {
    const a = s.adopt ? byId.get(s.adopt)?.services[0] : undefined;
    return [{ key: s.key, name: a?.name ?? s.name, kind: a?.kind ?? s.kind, icon: a?.icon ?? s.icon, image: s.image && interp(s.image, defaults), ...(s.when && { when: s.when }), ...(s.domains && { domains: s.domains }) }];
  });
  const vols = t.services.flatMap((s) => adopted(s).mounts ?? []).map((m) => ({ key: `volume:${m.volume}`, name: m.volume, kind: "volume" as const }));
  const lacks = services.map((s) => (s.image && !s.when ? buildsOf(s.image) : undefined)).findIndex((has) => has && !runsHere(has));
  const image = lacks < 0 ? "" : services[lacks]!.image!;
  const unavailable = image ? `Cannot run on the machines there are: \`${image}\` has no riscv64 build. It needs a node with x86-64 or ARM64.` : undefined;
  return clone({ version: 1, ...t.view, inputs, services: [...services, ...vols], ...(unavailable && { unavailable }) });
}

// ---------------------------------------------------------------- render

const interp = (s: string, vals: Record<string, string>) => s.replace(/\$\{(?!\{)(\w+)(?::?-([^}]*))?\}/g, (_, n: string, d?: string) => vals[n] ?? d ?? "");

function freeName(base: string, taken: string[]): string {
  const t = new Set(taken.map((n) => n.toLowerCase()));
  if (!t.has(base.toLowerCase())) return base;
  for (let i = 2; ; i++) if (!t.has(`${base}-${i}`.toLowerCase())) return `${base}-${i}`;
}
const slug = (s: string) => s.toLowerCase().replace(/[^a-z0-9]+/g, "-").replace(/^-|-$/g, "");

/** Fills an adopted service from its bundled database (its password, exports, volume). */
function adopted(s: Svc): Svc {
  const a = s.adopt ? byId.get(s.adopt)?.services[0] : undefined;
  if (!a) return s;
  return { ...a, key: s.key, name: a.name, image: s.image, env: { ...a.env, ...s.env }, mounts: s.mounts ?? a.mounts, dependsOn: s.dependsOn };
}

/** Hosts for a plan's domains, like core/api planDomains: stable per environment and name, pending without a domain base. */
function planDomains(envId: ID, name: string, ds: DomainSpec[]): PlanDomain[] {
  const base = getSetting("ui.forms.domains.base").trim().replace(/^\.+|\.+$/g, "");
  let seed = 0;
  for (const c of `${envId}/${name}`) seed = (seed * 31 + c.charCodeAt(0)) >>> 0;
  const rand = () => ((seed = (seed * 1103515245 + 12345) >>> 0) % 1000) / 1000;
  return ds.map((d) => {
    if (!base)
      return { ...d, pending: `This server has no generated-domain base, so it can't get a public address yet. Set ui.forms.domains.base (Settings › Networking) to a domain whose wildcard DNS record points here, then ${d.kind === "http" ? `press Generate domain in ${name}'s Settings › Networking.` : `deploy ${name} again.`}` };
    return d.kind === "http" ? { ...d, host: generateDomain(name, base, getSetting("ui.forms.domains.suffix_length"), rand) } : { ...d, host: `${d.kind}.${base}` };
  });
}

function renderServices(t: Tpl | null, services: Svc[], input: DeployTemplateInput, taken: string[], notes: string[], envId: ID = ""): TemplatePlan {
  const chosen = services.filter((s) => !input.skip?.includes(s.key)).map(adopted);
  if (!chosen.length) throw fail(422, "template_invalid", "The template can't be rendered", "Every service is left out: keep at least one.");
  const used = [...taken];
  const names = new Map<string, string>();
  chosen.forEach((s, i) => {
    const n = freeName(i === 0 && input.name?.trim() ? input.name.trim() : s.name, used);
    names.set(s.key, n);
    used.push(n);
  });
  const out: PlanResource[] = [];
  const vols: PlanResource[] = [];
  for (const s of chosen) {
    const name = names.get(s.key)!;
    const vars: Record<string, string> = { ...s.env };
    for (const [k, v] of Object.entries(s.exports ?? {})) vars[k] ??= v;
    // ${{ key.X }} naming a template service points at its resource name (core/templates rewrite).
    for (const [k, v] of Object.entries(vars)) vars[k] = v.replace(/\$\{\{\s*([\w-]+)\./g, (m, ns: string) => (names.has(ns) ? `\${{ ${names.get(ns)}.` : m));
    const web = s.domains?.find((d) => d.kind === "http");
    if (s.kind === "service" && (web || s.ports?.length)) vars.PORT ??= String(web?.port ?? s.ports![0]);
    if (s.kind === "service" && s.ports?.length && !s.domains?.length) notes.push(`${name} listens on ${s.ports[0]}: add a public domain in Settings › Networking to reach it`);
    const r: PlanResource = { key: s.key, name, kind: s.kind, icon: s.icon, image: s.image, variables: Object.keys(vars).length ? vars : undefined, dependsOn: s.dependsOn?.filter((d) => names.has(d)) };
    if (s.domains?.length) r.domains = planDomains(envId, name, s.domains);
    if (s.command) r.config = { startCommand: s.command };
    for (const m of s.mounts ?? []) {
      const key = `volume:${m.volume}${t ? "" : s.key}`;
      const vname = freeName(`${slug(name)}-${slug(m.volume)}`, used);
      used.push(vname);
      vols.push({ key, name: vname, kind: "volume", icon: { kind: "lucide", value: "hard-drive" }, config: { sizeBytes: t?.sizes?.[m.volume] ?? 5 * GiB }, dependsOn: [s.key] });
      (r.mounts ??= []).push({ volume: key, path: m.path });
    }
    if (s.engine || s.connect || t) r.meta = { id: s.adopt ?? t?.view.id ?? "compose", version: t ? 1 : 0, service: s.key, engine: s.engine, port: s.port, connect: s.connect };
    out.push(r);
  }
  return { templateId: t?.view.id ?? "compose", version: t ? 1 : 0, resources: [...out, ...vols], notes };
}

function renderTemplate(t: Tpl, input: DeployTemplateInput, taken: string[], envId: ID): TemplatePlan {
  const v = view(t);
  const live = mockVersions(input.values?.SERVER_TYPE ?? "PAPER");
  const fetched = live ? Object.fromEntries(v.inputs.filter((i) => i.sources?.length).map((i) => [i.name, { options: live }])) : undefined;
  const bad = Object.values(validateInputs(v, input.values ?? {}, fetched));
  if (bad.length) throw fail(422, "template_invalid", "The template can't be rendered", bad[0]!);
  const vals = effectiveValues(v, input.values ?? {}, fetched);
  const at = (x: string) => interpolate(x, (n) => vals[n]);
  const services = t.services
    .filter((s) => holds(s.when, vals))
    .map((s): Svc => ({
      ...s,
      name: at(s.name),
      image: at(s.image),
      env: s.env && Object.fromEntries(Object.entries(s.env).map(([k, x]) => [k, at(x)])),
      domains: s.domains?.filter((d) => holds(d.when, vals)),
    }));
  return renderServices(t, services, input, taken, [], envId);
}

/** Versions the mock "fetches" per server software; undefined: that source is down (Purpur), to show the fallback. */
function mockVersions(type: string): string[] | undefined {
  switch (type) {
    case "PAPER":
      return ["1.21.4", "1.21.3", "1.21.1", "1.20.6", "1.20.4", "1.19.4", "1.18.2"];
    case "FABRIC":
      return ["1.21.4", "1.21.3", "1.21.2", "1.21.1", "1.21", "1.20.6"];
    case "VANILLA":
      return ["1.21.4", "1.21.3", "1.21.2", "1.21.1", "1.21", "1.20.6", "1.20.5", "1.20.4"];
  }
  return undefined;
}

/** A pasted Compose file: interpolated with its .env, read service by service, databases adopted by image. */
function renderCompose(input: DeployTemplateInput, taken: string[]): TemplatePlan {
  const dot = input.envFiles?.[".env"] ? parseDotenv(input.envFiles[".env"]) : { vars: {}, errors: [] };
  if (dot.errors.length) throw fail(422, "template_invalid", "The template can't be rendered", `.env line ${dot.errors[0]!.line}: ${dot.errors[0]!.message}`);
  const c = parseCompose(interp(input.source ?? "", dot.vars));
  if (!c.services.length) throw fail(422, "template_invalid", "That file can't be imported", `${c.error ?? "No services"}: a template needs a services: section with at least one service.`);
  const max = getSetting("ui.add.compose_max_services");
  const n = c.services.length - (input.skip?.length ?? 0);
  if (n > max) throw fail(422, "too_many_services", "Too many services", `That's ${n} services; one import adds at most ${max} (ui.add.compose_max_services). Leave some out with skip, or raise the limit.`);
  const notes: string[] = [];
  const extra = Object.entries(input.envFiles ?? {}).filter(([k]) => k !== ".env");
  const services = c.services.map((s): Svc => {
    const repo = s.image ? splitImage(s.image).path.replace(/^library\//, "") : "";
    const adopt = ADOPT[repo];
    if (adopt) notes.push(`${s.name} runs ${byId.get(adopt)!.view.title}: Kild adds its generated password, connection variables and explorer`);
    let env = s.env;
    if (s.ignored.includes("env_file")) {
      if (extra.length) for (const [, text] of extra) env = { ...parseDotenv(text).vars, ...env };
      else notes.push(`${s.name} reads an env_file, which wasn't included: add its variables in the Variables tab`);
    }
    const ignored = s.ignored.filter((k) => k !== "env_file" && k !== "volumes" && k !== "ports");
    if (ignored.length) notes.push(`${s.name}: not carried over: ${ignored.join(", ")}`);
    if (!s.image) notes.push(`${s.name} builds from ${s.build ?? "."}: give it a repository after adding`);
    return { key: s.name, name: s.name, kind: "service", image: s.image ?? "", env, dependsOn: s.dependsOn, adopt };
  });
  return renderServices(null, services, input, taken, notes);
}

// ---------------------------------------------------------------- stage

const alnum = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789";
const secret = (n: number) => Array.from(crypto.getRandomValues(new Uint8Array(n)), (b) => alnum[b % alnum.length]).join("");
const generate = (v: string) => v.replace(/\$\{\{\s*secret\((\d*)[^)]*\)\s*\}\}/g, (_, n: string) => secret(Number(n) || 32));

export function mockTemplates(): TemplatesApi {
  const server = mockServer();
  if (!server) throw new Error("mock server not running");
  const api = startMock().api;
  const taken = (envId: ID) => server.draftResources(envId).map((r) => r.name);
  const res = (envId: ID, id: ID) => server.draftResources(envId).find((r) => r.id === id);
  const enabled = () => true;
  const render = (envId: ID, input: DeployTemplateInput) => {
    if (input.templateId && input.source) throw fail(422, "invalid", "Give templateId or source, not both", "Send one of them.");
    if (input.templateId) {
      const t = byId.get(input.templateId);
      if (!t) throw fail(404, "not_found", `Template ${input.templateId} not found`, "GET /v1/templates lists them.");
      return renderTemplate(t, input, taken(envId), envId);
    }
    if (input.source?.trim()) return renderCompose(input, taken(envId));
    throw fail(422, "invalid", "Nothing to render", "Give templateId (a bundled template) or source (a Compose file).");
  };
  const sleep = () => new Promise((r) => setTimeout(r, getSetting("ui.mock.latency_min")));

  const connectVars = async (envId: ID, from: Resource, to: Resource): Promise<ConnectedVar[]> => {
    const cat = await api.variableCatalog(envId);
    const src = cat.resources.find((r) => r.id === from.id);
    const key = connectKey(src);
    if (!key || !src)
      throw fail(422, "nothing_to_connect", "Nothing to connect to", `${from.name} exports no connection variable (like DATABASE_URL). Add one to its variables, or reference any of them by hand: \${{ ${from.name}.NAME }}.`);
    const mine = Object.fromEntries(server.draftVariables(to.id).filter((v) => !v.platform).map((v) => [v.name, v.value]));
    return [{ name: connectName(src.ref, key, mine), value: `\${{ ${src.ref}.${key} }}` }];
  };

  return {
    list: async (q = {}) => {
      await sleep();
      if (!enabled()) return [];
      const words = (q.q ?? "").toLowerCase().split(/\s+/).filter(Boolean);
      return TEMPLATES.filter((t) => (!q.category || t.view.category === q.category) && (!q.quickAdd || t.view.quickAdd))
        .filter((t) => words.every((w) => `${t.view.id} ${t.view.title} ${t.view.description} ${(t.view.tags ?? []).join(" ")}`.toLowerCase().includes(w)))
        .map(view);
    },
    get: async (id) => {
      const t = byId.get(id);
      if (!t) throw fail(404, "not_found", `Template ${id} not found`, "GET /v1/templates lists them.");
      return { ...view(t), source: `# ${t.view.title} (mock: the server returns the template file here)\n` };
    },
    render: async (envId, input) => {
      await sleep();
      return render(envId, input);
    },
    deploy: async (envId, input): Promise<StagedTemplate> => {
      const plan = render(envId, input);
      if (input.connectTo && !res(envId, input.connectTo)) throw fail(404, "not_found", `connectTo ${input.connectTo} not found`, "Pick a service of this environment.");
      const ids: Record<string, ID> = {};
      let cs: Changeset | null = null;
      const services = plan.resources.filter((r) => r.kind !== "volume");
      services.forEach((r, i) => {
        if (!input.positions?.[r.key] && input.position) (input.positions ??= {})[r.key] = { x: input.position.x + i * (getSetting("ui.canvas.node.width") + getSetting("ui.canvas.layout.gap_x")), y: input.position.y };
      });
      for (const r of plan.resources) {
        // Like core/api domainConfig: a web domain on another port than PORT keeps it as its targetPort (D73).
        const svcPort = Number(r.variables?.PORT) || r.domains?.find((d) => d.kind === "http")?.port;
        const domains = r.domains?.map((d, i) => ({ kind: d.kind === "http" ? "generated" : d.kind, host: d.host ?? "", port: d.port, ...(d.kind === "http" && d.port !== svcPort && { targetPort: d.port }), ...(d.kind !== "http" && { publicPort: (d.publicPort = 20000 + ((r.name.length * 7919 + i * 104729) % 10000)) }) }));
        const config = domains ? { ...r.config, domains } : r.config;
        cs = await api.stageCreate({ environmentId: envId, name: r.name, kind: r.kind, icon: r.icon ?? { kind: "lucide", value: "box" }, source: r.image ? { image: r.image } : undefined, config, position: input.positions?.[r.key] ?? { x: 0, y: 0 } });
        ids[r.key] = cs.changes.filter((c) => c.op === "create" && c.resourceName === r.name).at(-1)!.resourceId;
      }
      for (const r of services) {
        const variables = r.variables && Object.fromEntries(Object.entries(r.variables).map(([k, v]) => [k, generate(v)]));
        const volumes = r.mounts?.map((m) => ({ volume: ids[m.volume]!, mountPath: m.path }));
        if (variables || volumes) cs = await api.stageUpdate(envId, ids[r.key]!, { ...(variables && { variables }), ...(volumes && { volumes }) });
      }
      let connected: ConnectedVar[] | undefined;
      if (input.connectTo && services[0]) {
        connected = await connectVars(envId, res(envId, ids[services[0].key]!)!, res(envId, input.connectTo)!);
        cs = await api.stageUpdate(envId, input.connectTo, { variables: Object.fromEntries(connected.map((v) => [v.name, v.value])) });
      }
      return { plan, ids, connected, changeset: cs };
    },
    options: async (input) => {
      await new Promise((r) => setTimeout(r, getSetting("ui.mock.latency_max")));
      const t = input.templateId ? byId.get(input.templateId) : undefined;
      const i = t?.view.inputs.find((x) => x.name === input.input);
      if (!t || !i) throw fail(404, "not_found", `Input ${input.input} not found`, "GET /v1/templates/{id} lists a template's inputs.");
      if (!i.sources?.length) return { options: i.options ?? [], labels: i.labels };
      const type = input.values?.SERVER_TYPE ?? "PAPER";
      const list = mockVersions(type);
      const src = i.sources.find((s) => holds(s.when, { SERVER_TYPE: type }));
      if (!list)
        return {
          options: i.fallback ?? [],
          labels: i.labels,
          fallback: true,
          url: src?.url,
          reason: `${src ? new URL(src.url).host : "The source"} didn't answer within 5s (templates.sources.timeout). It may be down or this server may be offline; pick Latest release, or type a version after adding.`,
        };
      return { options: list, url: src?.url, fetchedAt: new Date().toISOString() };
    },
    importEnv: async (envId, input) => {
      const { vars, errors } = parseDotenv(input.content);
      if (errors.length) throw fail(422, "dotenv_invalid", "That .env file can't be read", `Line ${errors[0]!.line}: ${errors[0]!.message}. Fix that line and import again.`);
      const names = Object.keys(vars);
      if (!names.length) throw fail(422, "dotenv_empty", "No variables in that file", "A .env file has one NAME=value per line.");
      const shared = !input.resourceId;
      if (input.resourceId && !res(envId, input.resourceId)) throw fail(404, "not_found", "That service is gone", "It was deleted or discarded; close this and pick another.");
      const have = new Set(shared ? (server.state.shared?.[envId] ?? []).map((v) => v.name) : server.draftVariables(input.resourceId!).filter((v) => !v.platform && !v.shared).map((v) => v.name));
      const out = { added: [] as string[], updated: [] as string[], skipped: [] as string[], changeset: undefined as Changeset | null | undefined };
      const seal = new Set(input.sealed ?? []);
      const plain: Record<string, string> = {};
      const sealed: Record<string, string> = {};
      for (const n of names) {
        if (have.has(n) && !input.overwrite) {
          out.skipped.push(n);
          continue;
        }
        (have.has(n) ? out.updated : out.added).push(n);
        (seal.has(n) ? sealed : plain)[n] = vars[n]!;
      }
      if (!out.added.length && !out.updated.length) return out;
      if (shared) {
        // shortcut: the mock writes shared variables at once; the server stages them like any change.
        const list = (server.state.shared ??= {})[envId] ?? [];
        server.state.shared[envId] = [...list.filter((v) => !(v.name in plain) && !(v.name in sealed)), ...Object.entries({ ...plain, ...sealed }).map(([name, value]) => ({ name, value: seal.has(name) ? undefined : value, sealed: seal.has(name), shared: true, scope: "both" as const }))];
        server.persist();
        return out;
      }
      out.changeset = await api.stageUpdate(envId, input.resourceId!, { ...(Object.keys(plain).length && { variables: plain }), ...(Object.keys(sealed).length && { sealedVariables: sealed }) });
      return out;
    },
    connect: async (envId, input) => {
      const from = res(envId, input.from);
      const to = res(envId, input.to);
      if (!from || !to) throw fail(404, "not_found", "Not found", "Both resources must exist in this environment (your draft included).");
      if (from.id === to.id) throw fail(422, "invalid", "A resource can't connect to itself", "Pick another service.");
      const vs = input.variables ? Object.entries(input.variables).map(([name, key]) => ({ name, value: `\${{ ${from.name}.${key} }}` })) : await connectVars(envId, from, to);
      const cs = await api.stageUpdate(envId, to.id, { variables: Object.fromEntries(vs.map((v) => [v.name, v.value])) });
      return { variables: vs, changeset: cs };
    },
  };
}

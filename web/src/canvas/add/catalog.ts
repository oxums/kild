// What the Add picker offers: the service types (step 1), database engines and
// starter templates. Order follows Railway's "New" menu (repo, database,
// template, image, function, volume, empty), with Kild's extra sources beside them.
import { Box, Container, Database, FileCode2, FolderUp, GitBranch, GitFork, Globe, HardDrive, LayoutTemplate, Monitor, SquareFunction, type LucideIcon } from "lucide-react";
import type { Icon } from "@/api/types";
import type { SettingKey } from "@/settings/defs.gen";

export type AddTypeId = "repo" | "git" | "folder" | "image" | "database" | "compose" | "template" | "function" | "empty" | "volume" | "static" | "vm";

export interface AddType {
  id: AddTypeId;
  label: string;
  hint: string;
  glyph: LucideIcon;
  /** SVGL logo drawn instead of the glyph in the list. */
  brand?: string;
  keywords: string[];
  /** Not available yet: the reason, naming the phase (D31). */
  disabled?: string;
}

export const addTypes: AddType[] = [
  { id: "repo", label: "GitHub repository", hint: "Build and deploy a repo", glyph: GitBranch, brand: "github", keywords: ["github", "repo", "git", "source", "code", "app", "web"] },
  { id: "database", label: "Database", hint: "PostgreSQL, Redis, MySQL, MongoDB, Qdrant and more", glyph: Database, keywords: ["db", "sql", "nosql", "cache", "store", "vector", "couchdb", "dragonfly", "scylla", "qdrant"] },
  { id: "template", label: "Template", hint: "A ready-made stack of services", glyph: LayoutTemplate, keywords: ["starter", "stack", "one-click", "app"] },
  { id: "image", label: "Docker image", hint: "Docker Hub, GHCR or any registry", glyph: Container, brand: "docker", keywords: ["docker", "image", "container", "registry", "ghcr", "hub", "oci"] },
  { id: "git", label: "Git repository", hint: "GitLab, Gitea, Forgejo or any Git URL", glyph: GitFork, keywords: ["gitlab", "gitea", "forgejo", "bitbucket", "codeberg", "git", "url", "ssh"] },
  { id: "folder", label: "Folder", hint: "Upload a project from your computer", glyph: FolderUp, keywords: ["upload", "folder", "local", "files", "kild up", "directory", "drop"] },
  { id: "compose", label: "Compose or docker run", hint: "Paste a docker-compose.yml or a docker run command", glyph: FileCode2, keywords: ["compose", "docker-compose", "yaml", "docker run", "import", "stack"] },
  { id: "static", label: "Static site", hint: "HTML, Vite, Astro… built from a repo or dropped as a folder", glyph: Globe, keywords: ["static", "site", "html", "vite", "astro", "jamstack", "spa", "pages", "netlify", "website", "docs", "hugo", "dist"] },
  { id: "function", label: "Function", hint: "Code that runs on a request, a schedule or a queue", glyph: SquareFunction, keywords: ["function", "serverless", "lambda", "worker", "cron", "queue", "deno", "workerd", "edge", "wasm", "webassembly"] },
  { id: "volume", label: "Volume", hint: "Persistent disk attached to a service", glyph: HardDrive, keywords: ["volume", "disk", "storage", "persist", "mount"] },
  { id: "vm", label: "Virtual machine", hint: "Debian, Ubuntu, Fedora… a whole system with its own disk", glyph: Monitor, keywords: ["vm", "machine", "server", "vps", "linux", "debian", "ubuntu", "fedora", "alpine", "incus", "kvm", "ssh", "os"] },
  { id: "empty", label: "Empty service", hint: "Name it now, set its source later", glyph: Box, keywords: ["empty", "blank", "service", "placeholder"] },
];

export const typeOf = (id: AddTypeId) => addTypes.find((t) => t.id === id)!;

export type EngineId = "postgres" | "redis" | "mysql" | "mariadb" | "mongo" | "couchdb" | "dragonfly" | "scylladb" | "qdrant";

export interface Engine {
  id: EngineId;
  label: string;
  /** Docker Hub image the version is appended to. */
  image: string;
  icon: Icon;
  versions: Extract<SettingKey, `ui.add.versions.${string}`>;
}

export const engines: Engine[] = [
  { id: "postgres", label: "PostgreSQL", image: "postgres", icon: { kind: "svgl", value: "postgresql" }, versions: "ui.add.versions.postgres" },
  { id: "redis", label: "Redis", image: "redis", icon: { kind: "svgl", value: "redis" }, versions: "ui.add.versions.redis" },
  { id: "mysql", label: "MySQL", image: "mysql", icon: { kind: "svgl", value: "mysql" }, versions: "ui.add.versions.mysql" },
  { id: "mariadb", label: "MariaDB", image: "mariadb", icon: { kind: "svgl", value: "mariadb" }, versions: "ui.add.versions.mariadb" },
  { id: "mongo", label: "MongoDB", image: "mongo", icon: { kind: "svgl", value: "mongodb" }, versions: "ui.add.versions.mongo" },
  { id: "couchdb", label: "CouchDB", image: "couchdb", icon: { kind: "svgl", value: "couchdb" }, versions: "ui.add.versions.couchdb" },
  { id: "dragonfly", label: "Dragonfly", image: "dragonflydb/dragonfly", icon: { kind: "svgl", value: "dragonfly" }, versions: "ui.add.versions.dragonfly" },
  { id: "scylladb", label: "ScyllaDB", image: "scylladb/scylla", icon: { kind: "svgl", value: "scylladb" }, versions: "ui.add.versions.scylladb" },
  { id: "qdrant", label: "Qdrant", image: "qdrant/qdrant", icon: { kind: "svgl", value: "qdrant" }, versions: "ui.add.versions.qdrant" },
];

/** "17, 16" → ["17", "16"]. */
export const versionList = (setting: string) =>
  setting
    .split(",")
    .map((v) => v.trim())
    .filter(Boolean);

export interface Template {
  id: string;
  label: string;
  hint: string;
  icon: Icon;
  /** Compose YAML: templates are Compose (docs/08-data-and-storage.md, "Template format"). */
  compose: string;
}

// Superseded by the server gallery (web/src/templates); kept only for panel/icons.test.ts's logo check.
export const templates: Template[] = [
  {
    id: "n8n",
    label: "n8n",
    hint: "Workflow automation with PostgreSQL",
    icon: { kind: "svgl", value: "n8n" },
    compose: `services:
  n8n:
    image: n8nio/n8n:latest
    environment:
      DB_TYPE: postgresdb
      DB_POSTGRESDB_HOST: postgres.internal
    depends_on: [postgres]
  postgres:
    image: postgres:17
`,
  },
  {
    id: "umami",
    label: "Umami",
    hint: "Privacy-friendly web analytics with PostgreSQL",
    icon: { kind: "emoji", value: "📈" },
    compose: `services:
  umami:
    image: ghcr.io/umami-software/umami:postgresql-latest
    depends_on: [postgres]
  postgres:
    image: postgres:17
`,
  },
  {
    id: "ghost",
    label: "Ghost",
    hint: "Publishing platform with MySQL",
    icon: { kind: "emoji", value: "👻" },
    compose: `services:
  ghost:
    image: ghost:5
    environment:
      database__client: mysql
      database__connection__host: mysql.internal
    depends_on: [mysql]
  mysql:
    image: mysql:8.4
`,
  },
  {
    id: "uptime-kuma",
    label: "Uptime Kuma",
    hint: "Self-hosted uptime monitoring",
    icon: { kind: "emoji", value: "📶" },
    compose: `services:
  uptime-kuma:
    image: louislam/uptime-kuma:1
`,
  },
  {
    id: "minio",
    label: "MinIO",
    hint: "S3-compatible object storage",
    icon: { kind: "svgl", value: "minio" },
    compose: `services:
  minio:
    image: minio/minio:latest
`,
  },
];

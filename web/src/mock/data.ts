// Seed data for the in-browser mock, matching docs/ui/canvas.png: an
// example-project whose production has Redis (running, with a volume) and a
// Web app that is building, a staging environment with more services and
// wires, and deployments in every state.
import type {
  Author,
  Changeset,
  ComponentInstance,
  ComponentTransition,
  Deployment,
  Environment,
  JsonSchema,
  Project,
  Resource,
  User,
  Variable,
} from "@/api/types";
import { slugLabel } from "@/lib/dns";
import { seedFiles, type MockShared } from "./files";
import mirrored from "./schemas.gen.json";
import { vmDeployments, vmSeeds } from "@/vm/mock-seed";

const AUTHOR_COLORS = ["#4ADE80", "#FF9F43", "#A78BFA", "#4CC2FF", "#F472B6", "#2DD4BF", "#FFC94D", "#FF6B6B"];

/** A user as a draft's author, like core/api: initials and a colour stable per user id. */
export function authorOf(u: User): Author {
  let h = 0;
  for (let i = 0; i < u.id.length; i++) h = (h * 31 + u.id.charCodeAt(i)) | 0;
  const initials = u.name.split(/\s+/).slice(0, 2).map((w) => w[0]?.toUpperCase() ?? "").join("");
  return { id: u.id, name: u.name, initials, color: AUTHOR_COLORS[Math.abs(h) % AUTHOR_COLORS.length]!, ...(u.avatarUrl && { avatarUrl: u.avatarUrl }) };
}

export interface MockState {
  version: 3;
  signedIn: boolean;
  setupComplete: boolean;
  user: User;
  /** Everyone else on the instance (for presence: their drafts). */
  teammates: User[];
  workspaceId: string;
  projects: Project[];
  environments: Environment[];
  /** Applied (head) resources per environment, with live status. */
  resources: Record<string, Resource[]>;
  /** Applied variables per resource. */
  variables: Record<string, Variable[]>;
  /** Shared variables per environment (optional: older saved sessions lack it). */
  shared?: Record<string, Variable[]>;
  changesets: Record<string, Changeset | null>;
  /** Teammates' drafts per environment (the server sends these as live changeset.updated events). */
  otherDrafts: Record<string, Changeset[]>;
  deployments: Deployment[];
  components: ComponentInstance[];
  /** Newest first. */
  transitions: Record<string, ComponentTransition[]>;
  /** Secret component fields, kept out of `config`. */
  secrets: Record<string, Record<string, string>>;
  /** User setting overrides. */
  settings: Record<string, unknown>;
  /** The master key as a recovery code (13×4 base32), made at setup; rotation replaces it. */
  recoveryCode?: string;
  /** The owner hasn't confirmed saving the recovery key yet (the setup step shows until then). */
  recoveryKeyPending?: boolean;
  /** Observed traffic per environment (D42): "a|b" (a < b) → last seen, ms. Pairs older than ui.mock.traffic_ttl drop out. */
  traffic?: Record<string, Record<string, number>>;
  /** Size groups per environment (D48); applied at once, not staged. Optional: older saved sessions lack it. */
  sizeGroups?: Record<string, { id: string; name: string; maxBytes: number }[]>;
  /** Shared files per environment (D24), applied at once like size groups. Optional: older saved sessions lack it. */
  sharedFiles?: Record<string, Record<string, MockShared>>;
  seq: number;
  nextId: number;
}

const MB = 1024 * 1024;
const GB = 1024 * MB;
const min = 60_000;
const hour = 60 * min;
const day = 24 * hour;

const ILLEGAL = "Replica 1 exited with code 132 again after 3 restarts in a row, so the restart policy gave up (restartMaxRetries). Check the logs, fix the cause and redeploy.";

/** Lines of deployments that ended before the page was opened, by service. */
export const seedLogs: Record<string, { stream: string; text: string; deploymentId: string }[]> = {
  res_pumpkin: [
    "INFO  pumpkin: starting server 1.21 on 0.0.0.0:25565",
    "INFO  pumpkin::world: loading 441 chunks",
    "INFO  pumpkin::simd: using the AVX2 fast path",
    "Illegal instruction (core dumped)",
  ].map((text, i) => ({ stream: i < 3 ? "stdout" : "stderr", text, deploymentId: "dep_pumpkin_1" })),
};

const mockDomains = (name: string, host: string) => [
  { kind: "generated", host: `${slugLabel(name)}-k3f9.kild.localhost` },
  { kind: "custom", host },
  ...(host.split(".").length === 2 ? [{ kind: "custom", host: `www.${host}` }] : []),
];

/** A running app nothing listens in yet, and one that never listens, as core/deploy/listen.go and route_status.go say it (D400). */
/** core/placement nowhere with core/gpu Short.Brief, for the service that waits for a GPU (D381). */
export const NO_GPU_FREE = "No machine can run it now, so it waits and starts by itself once one can. server: 1 RTX 4090 needed, and it has 0 of 2 free (used by Ollama and a dev box).";
const STARTING = "nothing listens on port 25565 yet. This is usual while an app loads; it turns to Running by itself";
const SILENT =
  "nothing listens on port 9987, 5m after it started. Its last output: “Listening on 127.0.0.1:9987”. Make the app listen on port 9987 on 0.0.0.0 (all interfaces), not 127.0.0.1, or change the port in Settings → Networking. If it only loads for longer, raise Health check timeout in Settings → Deploy. It turns to Running by itself once it listens.";
const PORT_STARTING =
  "The router listens on TCP port 16869, but nothing listens on port 25565 in the service yet: it is still starting. This is usual while an app loads, and the port answers by itself once it is done. Its logs say how far it is.";
const PORT_SILENT =
  "The router listens on TCP port 16870, but nothing listens on port 9987 in the service, though it started a while ago. Make sure the app listens on that port on 0.0.0.0 (all interfaces), not 127.0.0.1, and read the end of its logs. The port answers by itself once the app does.";
const PORT_PROXIED =
  'Nobody can connect to voice.example.com:16871: the name leads to Cloudflare, which carries websites only. Point the name straight at this server: a DNS record that is "DNS only" (grey cloud) with its IP address, and the port open to the internet.';

export function seed(now = Date.now()): MockState {
  const iso = (ago: number) => new Date(now - ago).toISOString();
  const user: User = { id: "usr_ada", email: "ada@example.com", name: "Ada Lovelace", role: "owner" };

  const projects: Project[] = [
    { id: "prj_example", workspaceId: "wsp_personal", name: "example-project", icon: { kind: "emoji", value: "🚀" }, createdAt: iso(30 * day), description: "The demo app from the screenshots." },
    { id: "prj_sidequest", workspaceId: "wsp_personal", name: "side-quest", icon: { kind: "emoji", value: "🗺️" }, createdAt: iso(9 * day) },
  ];
  const environments: Environment[] = [
    { id: "env_prod", projectId: "prj_example", name: "production", protected: true, headRevision: 12, createdAt: iso(20 * day) },
    { id: "env_staging", projectId: "prj_example", name: "staging", protected: false, headRevision: 7, createdAt: iso(12 * day) },
    { id: "env_sq", projectId: "prj_sidequest", name: "production", protected: false, headRevision: 3, createdAt: iso(9 * day) },
    { id: "env_edge", projectId: "prj_sidequest", name: "edge", protected: false, headRevision: 2, createdAt: iso(4 * day) },
  ];

  const svc = ({ config: own, ...r }: Partial<Resource> & Pick<Resource, "id" | "environmentId" | "kind" | "name" | "icon" | "internalHost" | "position">): Resource => ({
    // "" = automatic (derived from the name), like the server; seeds named like their host are automatic.
    hostname: r.internalHost.replace(/\.internal$/, "") === slugLabel(r.name) ? "" : r.internalHost.replace(/\.internal$/, ""),
    references: [],
    volumes: [],
    ...(r.kind === "service" ? { httpPort: 8080 } : {}), // the server's vars.HTTPPort: no PORT variable, so deploy.service.default_port
    configSchema: schemaOf(r.kind),
    config: {
      ...(r.kind === "volume"
        ? { sizeBytes: r.sizeBytes ?? 5 * GB }
        : r.kind === "database"
        ? { ...defaultsOf(databaseSchema), memoryLimit: 512 * MB }
        : {
            ...defaultsOf(serviceSchema),
            ...(r.source?.repo ? { repo: r.source.repo, branch: r.source.branch ?? "main" } : {}),
            // A generated domain, the custom one and, for an apex, its www too: several cards show +N (D75).
            ...(r.url ? { domains: mockDomains(r.name, new URL(r.url).host) } : {}),
          }),
      ...own,
    },
    ...r,
  });

  const vol = (id: string, environmentId: string, name: string, usedBytes: number, sizeBytes: number, position: { x: number; y: number }): Resource =>
    svc({ id, environmentId, kind: "volume", name, icon: { kind: "lucide", value: "hard-drive" }, internalHost: "", position, usedBytes, sizeBytes });

  const resources: Record<string, Resource[]> = {
    env_prod: [
      svc({
        id: "res_redis", environmentId: "env_prod", kind: "database", name: "Redis", icon: { kind: "svgl", value: "redis" },
        source: { image: "redis:7.4-alpine" }, internalHost: "redis.internal", position: { x: -420, y: 40 },
        volumes: [{ id: "vol_redis", name: "redis-data", usedBytes: 228 * MB, sizeBytes: 3 * GB, mountPath: "/data" }],
        // A public TCP port with two HTTP addresses (src/mock/tcphttp.ts).
        config: { ...defaultsOf(databaseSchema), memoryLimit: 512 * MB, domains: [{ kind: "tcp", host: "tcp.kild.localhost", port: 6379, publicPort: 23817 }] },
        routePorts: [{ kind: "tcp", port: 23817, state: "listening", message: "Open: the router listens on TCP port 23817 and the app answers.", endpoints: 1, connections: 57, active: 0, refused: 0, router: "caddy", checkedAt: new Date(now).toISOString() }],
        status: { state: "active", deploymentId: "dep_redis_2", since: iso(6 * day) },
      }),
      svc({
        id: "res_web", environmentId: "env_prod", kind: "service", name: "Web app", icon: { kind: "svgl", value: "safari" },
        source: { repo: "github.com/example/web-app", branch: "main" }, url: "https://example.com", internalHost: "web-app.internal",
        position: { x: 40, y: -80 },
        status: { state: "building", deploymentId: "dep_web_6", since: iso(15_000) },
      }),
      vol("vol_redis", "env_prod", "redis-data", 228 * MB, 3 * GB, { x: -420, y: 260 }),
      // A bucket with a few hundred objects and two keys (src/mock/buckets.ts).
      svc({
        id: "bkt_media", environmentId: "env_prod", kind: "bucket", name: "Media", icon: { kind: "lucide", value: "archive" }, internalHost: "", position: { x: 40, y: 200 },
        config: { maxBytes: 10 * GB, publicRead: false },
        configSchema: { type: "object", properties: { maxBytes: { type: "integer", title: "Max size", default: 0, minimum: 0, "x-ui": { widget: "bytes" } }, publicRead: { type: "boolean", title: "Public read", default: false, "x-kild-impact": "deploy" }, publicList: { type: "boolean", title: "Public listing", default: false, "x-kild-impact": "deploy" }, publicPrefixes: { type: "array", title: "Public folders", items: { type: "string" }, "x-kild-impact": "deploy" }, cors: { type: "array", title: "CORS rules", items: { type: "object" }, "x-kild-impact": "none" } } },
      }),
      ...vmSeeds(svc, iso),
    ],
    env_staging: [
      svc({
        id: "res_pg", environmentId: "env_staging", kind: "database", name: "Postgres", icon: { kind: "svgl", value: "postgresql" },
        source: { image: "postgres:17" }, internalHost: "postgres.internal", position: { x: -420, y: 60 },
        volumes: [{ id: "vol_pg", name: "pg-data", usedBytes: 1.4 * GB, sizeBytes: 10 * GB, mountPath: "/var/lib/postgresql/data" }],
        status: { state: "active", deploymentId: "dep_pg_1", since: iso(12 * day) },
      }),
      svc({
        id: "res_api", environmentId: "env_staging", kind: "service", name: "API", icon: { kind: "svgl", value: "bun" },
        config: { workflows: true },
        source: { repo: "github.com/example/api", branch: "staging" }, url: "https://api.staging.example.com", internalHost: "api.internal",
        position: { x: 20, y: -120 },
        status: { state: "waiting", deploymentId: "dep_api_3", message: "Waiting for approval", since: iso(40 * min) },
      }),
      svc({
        id: "res_worker", environmentId: "env_staging", kind: "service", name: "Worker", icon: { kind: "lucide", value: "cog" },
        config: { workflows: true },
        source: { repo: "github.com/example/api", branch: "staging" }, internalHost: "worker.internal",
        position: { x: 40, y: 200 },
        status: { state: "crashed", deploymentId: "dep_worker_2", message: "Exited with code 137 (out of memory)", since: iso(25 * min) },
      }),
      vol("vol_pg", "env_staging", "pg-data", 1.4 * GB, 10 * GB, { x: -420, y: 280 }),
      // Not attached yet: drop it onto a service (D46).
      vol("vol_uploads", "env_staging", "uploads", 0, 5 * GB, { x: 420, y: 60 }),
    ],
    env_sq: [
      svc({
        id: "res_bot", environmentId: "env_sq", kind: "service", name: "Bot", icon: { kind: "emoji", value: "🤖" },
        source: { repo: "github.com/example/side-quest-bot", branch: "main" }, internalHost: "bot.internal", position: { x: 0, y: 0 },
        status: { state: "active", deploymentId: "dep_bot_1", since: iso(2 * day) },
        bindings: { backend: "cmp_k8s" },
      }),
      // A cron job (P2 runtime): runs every 2 minutes, so the Cron runs tab fills while you watch.
      svc({
        id: "res_digest", environmentId: "env_sq", kind: "service", name: "Digest", icon: { kind: "emoji", value: "⏰" },
        source: { repo: "github.com/example/side-quest-bot", branch: "main" }, internalHost: "digest.internal", position: { x: 380, y: 0 },
        config: { ...defaultsOf(serviceSchema), repo: "github.com/example/side-quest-bot", branch: "main", startCommand: "bun run digest", cronSchedule: "*/2 * * * *" },
        status: { state: "active", deploymentId: "dep_digest_1", message: "Latest deployment failed; still serving the previous one", since: iso(day), lastDeployFailed: true, failedDeploymentId: "dep_digest_2" },
      }),
      // Public TCP ports whose app doesn't listen: one still loads its world, one only listens on 127.0.0.1 (testPort in ./api.ts says the same).
      svc({
        id: "res_mc", environmentId: "env_sq", kind: "service", name: "Minecraft", icon: { kind: "emoji", value: "⛏️" },
        source: { image: "itzg/minecraft-server:latest" }, internalHost: "minecraft.internal", position: { x: 0, y: 220 },
        config: { ...defaultsOf(serviceSchema), image: "itzg/minecraft-server:latest", domains: [{ kind: "tcp", host: "tcp.example.com", port: 25565, publicPort: 16869 }, { kind: "udp", host: "udp.example.com", port: 24454, publicPort: 16872, via: "node_ampere" }] },
        routePorts: [{ kind: "tcp", port: 16869, state: "starting", message: PORT_STARTING, endpoints: 1, connections: 12, active: 0, refused: 0, router: "caddy", checkedAt: new Date(now).toISOString() },
          { kind: "udp", port: 16872, state: "listening", message: "Open on ampere-1: people connect to 203.0.113.21:16872.", via: "node_ampere", viaName: "ampere-1", address: "203.0.113.21:16872", endpoints: 1, connections: 4, active: 0, refused: 0, router: "caddy", checkedAt: new Date(now).toISOString() }],
        status: { state: "active", deploymentId: "dep_mc_1", message: `Starting: ${STARTING}`, since: iso(40_000) },
      }),
      svc({
        id: "res_voice", environmentId: "env_sq", kind: "service", name: "Voice relay", icon: { kind: "emoji", value: "🎧" },
        source: { image: "example/voice-relay:2" }, internalHost: "voice-relay.internal", position: { x: 440, y: 220 },
        config: { ...defaultsOf(serviceSchema), image: "example/voice-relay:2", gpu: { count: 1, vendor: "amd" }, domains: [{ kind: "tcp", host: "tcp.example.com", port: 9987, publicPort: 16870 }, { kind: "udp", host: "voice.example.com", port: 10011, publicPort: 16871 }] },
        routePorts: [{ kind: "tcp", port: 16870, state: "refusing", message: PORT_SILENT, endpoints: 1, connections: 3, active: 0, refused: 0, router: "caddy", checkedAt: new Date(now).toISOString() },
          { kind: "udp", port: 16871, state: "proxied", message: PORT_PROXIED, appState: "listening", endpoints: 1, connections: 0, active: 0, refused: 0, router: "caddy", checkedAt: new Date(now).toISOString() }],
        status: { state: "active", deploymentId: "dep_voice_1", message: `Not answering: ${SILENT}`, since: iso(20 * min) },
      }),
      // Built for newer processors than this machine's: "How to fix" looks into it (src/fixes/mock.ts, D399).
      svc({
        id: "res_pumpkin", environmentId: "env_sq", kind: "service", name: "Pumpkin", icon: { kind: "emoji", value: "🎃" },
        source: { image: "ghcr.io/example/pumpkin:1.21" }, internalHost: "pumpkin.internal", position: { x: 0, y: 440 },
        status: { state: "crashed", deploymentId: "dep_pumpkin_1", message: ILLEGAL, since: iso(12 * min) },
      }),
      // GPUs (src/gpu/mock.ts, D381): one has an RTX 4090, the other waits for one.
      svc({
        id: "res_ollama", environmentId: "env_sq", kind: "service", name: "Ollama", icon: { kind: "emoji", value: "🦙" },
        source: { image: "ollama/ollama:latest" }, internalHost: "ollama.internal", position: { x: 440, y: 440 },
        config: { ...defaultsOf(serviceSchema), image: "ollama/ollama:latest", gpu: { count: 1, vendor: "nvidia", model: "GeForce RTX 4090" } },
        status: { state: "active", deploymentId: "dep_ollama_1", since: iso(5 * hour) },
      }),
      svc({
        id: "res_studio", environmentId: "env_sq", kind: "service", name: "Image studio", icon: { kind: "emoji", value: "🎨" },
        source: { image: "example/image-studio:3" }, internalHost: "image-studio.internal", position: { x: 0, y: 660 },
        config: { ...defaultsOf(serviceSchema), image: "example/image-studio:3", gpu: { count: 1, model: "RTX 4090" } },
        status: { state: "deploying", deploymentId: "dep_studio_1", message: NO_GPU_FREE, since: iso(6 * min) },
      }),
    ],
    // One of each kind that runs without a container of its own.
    env_edge: [
      svc({
        id: "res_hook", environmentId: "env_edge", kind: "function", name: "resize", icon: { kind: "lucide", value: "square-function" }, internalHost: "", position: { x: 0, y: 0 }, config: {},
        status: { state: "active", deploymentId: "dep_hook_1", since: iso(day) },
      }),
      svc({
        id: "res_flags", environmentId: "env_edge", kind: "kv", name: "flags", icon: { kind: "lucide", value: "key-round" }, internalHost: "", position: { x: 380, y: 0 }, config: {},
      }),
      svc({
        id: "res_jobs", environmentId: "env_edge", kind: "queue", name: "jobs", icon: { kind: "lucide", value: "list-ordered" }, internalHost: "", position: { x: 0, y: 240 }, config: {},
      }),
      svc({
        id: "res_docs", environmentId: "env_edge", kind: "static", name: "docs", icon: { kind: "lucide", value: "book-open" }, internalHost: "", position: { x: 380, y: 240 },
        source: { repo: "github.com/example/docs-astro", branch: "main" }, url: "https://docs.example.com", config: { ...defaultsOf(staticSchema), repo: "github.com/example/docs-astro", branch: "main" },
        status: { state: "active", deploymentId: "dep_docs_2", since: iso(3 * hour) },
      }),
    ],
  };

  seedFiles(resources);

  let n = 0;
  const dep = (d: Partial<Deployment> & Pick<Deployment, "id" | "environmentId" | "resourceId" | "state" | "title">, ago: number, buildSecs?: number): Deployment => {
    const createdAt = iso(ago);
    const started = now - ago + 2_000;
    return {
      revision: 12 - n++,
      attempt: 1,
      triggeredBy: "Ada Lovelace",
      commitSha: Math.abs(hash(d.id)).toString(16).padEnd(7, "0").slice(0, 7),
      createdAt,
      updatedAt: createdAt,
      node: "server-1",
      nodeId: d.state === "failed" || d.state === "crashed" ? "server" : undefined,
      containerBackend: "agent:container",
      ...(buildSecs !== undefined
        ? { buildStartedAt: new Date(started).toISOString(), buildFinishedAt: new Date(started + buildSecs * 1000).toISOString() }
        : {}),
      ...d,
    };
  };

  const deployments: Deployment[] = [
    // Web app, exactly the panel in canvas.png (plus older history).
    dep({ id: "dep_web_6", environmentId: "env_prod", resourceId: "res_web", state: "building", step: "build", title: "feat: Add copy button", repoUrl: "https://github.com/example/web-app", buildStartedAt: iso(15_000), builtOn: { node: "node_forge", name: "forge", architecture: "amd64" } }, 17_000),
    dep({ id: "dep_web_5", environmentId: "env_prod", resourceId: "res_web", state: "active", title: "Merge #2: Fix build crashing", repoUrl: "https://github.com/example/web-app", builtOn: { node: "server", name: "server", architecture: "amd64" }, finishedAt: iso(2 * hour) }, 2 * hour + min, 45),
    dep({ id: "dep_web_4", environmentId: "env_prod", resourceId: "res_web", state: "failed", message: "Build crashed in 30s", title: "feat: Add broken feature", finishedAt: iso(day) }, day + 30_000, 30),
    dep({ id: "dep_web_3", environmentId: "env_prod", resourceId: "res_web", state: "removed", title: "feat: Old deployment", node: undefined, finishedAt: iso(3 * day) }, 3 * day, 40),
    dep({ id: "dep_web_2", environmentId: "env_prod", resourceId: "res_web", state: "cancelled", message: "Cancelled by Ada Lovelace", title: "chore: Bump dependencies", finishedAt: iso(4 * day) }, 4 * day),
    dep({ id: "dep_web_1", environmentId: "env_prod", resourceId: "res_web", state: "skipped", message: "No changes since the active deployment", title: "docs: Update README", finishedAt: iso(5 * day) }, 5 * day),
    // Redis.
    dep({ id: "dep_redis_2", environmentId: "env_prod", resourceId: "res_redis", state: "active", title: "Deploy redis:7.4-alpine", imageDigest: "sha256:5e1c…a91f", finishedAt: iso(6 * day) }, 6 * day),
    dep({ id: "dep_redis_1b", environmentId: "env_prod", resourceId: "res_redis", state: "failed", message: "Pulling redis:7.4-alpine: toomanyrequests: You have reached your unauthenticated pull rate limit. https://www.docker.com/increase-rate-limit", title: "Deploy redis:7.4-alpine", finishedAt: iso(6 * day + 5 * min) }, 6 * day + 6 * min, 4),
    dep({ id: "dep_redis_1", environmentId: "env_prod", resourceId: "res_redis", state: "removed", title: "Deploy redis:7.2-alpine", finishedAt: iso(20 * day) }, 20 * day),
    // Staging.
    dep({ id: "dep_pg_1", environmentId: "env_staging", resourceId: "res_pg", state: "active", title: "Deploy postgres:17", finishedAt: iso(12 * day) }, 12 * day),
    dep({ id: "dep_api_3", environmentId: "env_staging", resourceId: "res_api", state: "waiting", step: "approval", message: "Waiting for approval", title: "fix: Retry webhook delivery" }, 40 * min),
    dep({ id: "dep_api_2", environmentId: "env_staging", resourceId: "res_api", state: "sleeping", message: "Asleep, paused: no traffic for 15m. The next request wakes it", title: "feat: Add rate limiting", finishedAt: iso(3 * hour) }, 3 * hour, 52),
    dep({ id: "dep_api_1", environmentId: "env_staging", resourceId: "res_api", state: "draining", step: "held", message: "Kept asleep for its workflow runs", title: "feat: First endpoint", finishedAt: iso(2 * day) }, 2 * day, 61),
    dep({ id: "dep_worker_2", environmentId: "env_staging", resourceId: "res_worker", state: "crashed", message: "Exited with code 137 (out of memory)", title: "feat: Parallel jobs", finishedAt: iso(25 * min) }, 31 * min, 38),
    dep({ id: "dep_worker_1", environmentId: "env_staging", resourceId: "res_worker", state: "removed", title: "feat: Queue consumer", finishedAt: iso(31 * min) }, 2 * day, 35),
    dep({ id: "dep_bot_1", environmentId: "env_sq", resourceId: "res_bot", state: "active", title: "Initial commit", finishedAt: iso(2 * day) }, 2 * day, 22),
    dep({ id: "dep_pumpkin_1", environmentId: "env_sq", resourceId: "res_pumpkin", state: "crashed", revision: 1, attempt: 3, commitSha: undefined, message: ILLEGAL, title: "Deploy ghcr.io/example/pumpkin:1.21", imageDigest: "sha256:9be2…41c7", architecture: "amd64", finishedAt: iso(12 * min) }, 13 * min),
    dep({ id: "dep_digest_2", environmentId: "env_sq", resourceId: "res_digest", state: "failed", revision: 3, title: "feat: Charts in the digest", finishedAt: iso(50 * min),
      message: 'Build failed: process "/bin/sh -c apt-get install -y ffmpeg ca-certificates" did not complete successfully: exit code: 100. An old build cache can cause this: apt looks for packages that are no longer there' }, 51 * min, 33),
    dep({ id: "dep_digest_1", environmentId: "env_sq", resourceId: "res_digest", state: "active", title: "feat: Daily digest job", finishedAt: iso(day) }, day, 18),
    ...vmDeployments(dep, iso),
    dep({ id: "dep_docs_2", environmentId: "env_edge", resourceId: "res_docs", state: "active", title: "docs: Add the quickstart", finishedAt: iso(3 * hour) }, 3 * hour, 20),
    dep({ id: "dep_docs_1", environmentId: "env_edge", resourceId: "res_docs", state: "removed", title: "docs: First pages", finishedAt: iso(4 * day) }, 4 * day, 24),
    dep({ id: "dep_hook_1", environmentId: "env_edge", resourceId: "res_hook", state: "active", title: "Revision 1", finishedAt: iso(day) }, day),
    dep({ id: "dep_bot_0", environmentId: "env_sq", resourceId: "res_bot", state: "failed", revision: 1, title: "feat: Bundle the emoji set", finishedAt: iso(3 * day),
      message: 'process "/bin/sh -c npm run build" did not complete successfully: exit code: 137. The build ran out of memory, and the kernel ended one of its processes. It may have 2 GiB (builder.limits.memory). Raise it, for example to 4 GiB with kild config set builder.limits.memory 4294967296, or make the build use less, such as with fewer parallel jobs' }, 3 * day + 2 * min, 95),
    dep({ id: "dep_mc_1", environmentId: "env_sq", resourceId: "res_mc", state: "active", title: "Deploy itzg/minecraft-server:latest", message: `Starting: ${STARTING}`, finishedAt: iso(40_000) }, 2 * min),
    dep({ id: "dep_voice_1", environmentId: "env_sq", resourceId: "res_voice", state: "active", title: "Deploy example/voice-relay:2", message: `Not answering: ${SILENT}`, finishedAt: iso(20 * min) }, 21 * min),
    dep({ id: "dep_ollama_1", environmentId: "env_sq", resourceId: "res_ollama", state: "active", title: "Deploy ollama/ollama:latest", finishedAt: iso(5 * hour) }, 5 * hour),
    dep({ id: "dep_studio_1", environmentId: "env_sq", resourceId: "res_studio", state: "deploying", title: "Deploy example/image-studio:3", message: NO_GPU_FREE, updatedAt: iso(6 * min) }, 6 * min),
  ];

  const platform = (r: Resource, extra: Record<string, string> = {}): Variable[] =>
    Object.entries({
      KILD_ENVIRONMENT_NAME: environments.find((e) => e.id === r.environmentId)!.name,
      KILD_SERVICE_NAME: r.name,
      KILD_PRIVATE_DOMAIN: r.internalHost,
      ...(r.url ? { KILD_PUBLIC_DOMAIN: r.url.replace(/^\w+:\/\//, "") } : {}),
      ...extra,
    }).map(([name, value]) => ({ name, value, sealed: false, platform: true, scope: "both" as const }));
  const v = (name: string, value: string | undefined, o: Partial<Variable> = {}): Variable => ({ name, value, sealed: false, scope: "both", ...o });
  const [redis, web] = resources.env_prod!;
  const [pg, api, worker] = resources.env_staging!;
  Object.assign(api!.config!, { sleepWhenIdle: true, sleepAfter: 900, pauseWhenSleeping: true }); // asleep, paused (D466)
  // Superuser setup cards (src/mock/superuser.ts): Web app finds its login in its variables
  // (PocketBase-like: then the installer link in its logs, then a command); Postgres shows
  // the sealed-variable error.
  web!.config = {
    ...web!.config,
    superuserSetup: {
      title: "Admin login",
      kind: "credentials",
      hint: "Sign in to the dashboard at /_/. The variables are the source of truth: change ADMIN_PASSWORD, not the password in the app.",
      from: [
        { env: { user: "ADMIN_EMAIL", password: "ADMIN_PASSWORD" } },
        { logs: { stream: "runtime", regex: "(?P<url>https?://\\S+/_/#/pbinstall/\\S+)", rewrite: "public" } },
        { command: { title: "Create a new superuser", run: ["sh", "-c", "/app/admin create"], regex: "user: (?P<user>\\S+)\\s+password: (?P<password>\\S+)" } },
      ],
    },
  };
  pg!.config = { ...pg!.config, superuserSetup: { kind: "credentials", from: [{ env: { user: "POSTGRES_USER", password: "POSTGRES_PASSWORD" } }] } };

  const variables: Record<string, Variable[]> = {
    res_web: [
      v("NODE_ENV", "production"),
      v("PORT", "3000", { scope: "run" }),
      v("REDIS_URL", "redis://default:${{ Redis.REDIS_PASSWORD }}@${{ Redis.KILD_PRIVATE_DOMAIN }}:6379"),
      v("SESSION_SECRET", undefined, { sealed: true, scope: "run" }),
      v("STRIPE_SECRET_KEY", undefined, { sealed: true, scope: "run" }),
      v("SENTRY_DSN", "${{ shared.SENTRY_DSN }}"),
      v("NEXT_PUBLIC_SITE_NAME", "Example", { scope: "build" }),
      v("ADMIN_EMAIL", "admin@example.com", { scope: "run" }),
      v("ADMIN_PASSWORD", "mock-c0rrect-h0rse", { scope: "run" }),
      ...platform(web!, { KILD_GIT_COMMIT_SHA: "9f3ab21", KILD_DEPLOYMENT_ID: "dep_web_6" }),
    ],
    res_redis: [v("REDIS_PASSWORD", undefined, { sealed: true }), v("REDIS_ARGS", "--appendonly yes --maxmemory 256mb"), ...platform(redis!, { KILD_VOLUME_MOUNT_PATH: "/data" })],
    res_pg: [v("POSTGRES_USER", "kild"), v("POSTGRES_PASSWORD", undefined, { sealed: true }), v("POSTGRES_DB", "app"), ...platform(pg!, { KILD_VOLUME_MOUNT_PATH: "/var/lib/postgresql/data" })],
    res_api: [v("DATABASE_URL", "postgres://kild:${{ Postgres.POSTGRES_PASSWORD }}@${{ Postgres.KILD_PRIVATE_DOMAIN }}:5432/app"), v("JWT_SECRET", undefined, { sealed: true }), v("LOG_LEVEL", "debug"), ...platform(api!)],
    res_worker: [v("DATABASE_URL", "postgres://kild:${{ Postgres.POSTGRES_PASSWORD }}@${{ Postgres.KILD_PRIVATE_DOMAIN }}:5432/app"), v("API_URL", "http://api.internal:8080"), v("CONCURRENCY", "32"), ...platform(worker!)],
    res_bot: [v("DISCORD_TOKEN", undefined, { sealed: true }), ...platform(resources.env_sq![0]!)],
    res_pumpkin: [v("RCON_PASSWORD", undefined, { sealed: true }), v("VIEW_DISTANCE", "12"), ...platform(resources.env_sq![2]!)],
  };

  const comp = (c: Omit<ComponentInstance, "restarts" | "updatedAt" | "state" | "enabled"> & Partial<ComponentInstance>): ComponentInstance => ({
    restarts: 0,
    enabled: true,
    state: "created",
    updatedAt: iso(0),
    ...c,
  });
  const components: ComponentInstance[] = [
    comp({ id: "cmp_docker", kind: "container", component: "c/container", version: "0.1.0", name: "Docker", isDefault: true, config: { socket: "unix:///var/run/docker.sock", network: "kild", pullPolicy: "if-not-present", logMaxSize: 10 * MB, stopTimeout: 10_000, gpu: true }, configSchema: dockerSchema, capabilities: { gpu: true, sleep: true, exec: true } }),
    comp({ id: "cmp_buildkit", kind: "builder", component: "b/buildkit", version: "0.1.0", name: "BuildKit", isDefault: true, config: { address: "unix:///run/buildkit/buildkitd.sock", parallelism: 4, cacheSize: 20 * GB, frontend: "dockerfile" }, configSchema: buildkitSchema }),
    comp({ id: "cmp_bridge", kind: "network", component: "net/bridge", version: "0.1.0", name: "Bridge network", isDefault: true, config: { subnet: "10.42.0.0/16", mtu: 1500, isolate: true }, configSchema: bridgeSchema }),
    comp({ id: "cmp_caddy", kind: "ingress", component: "ingress/caddy", version: "0.1.0", name: "Caddy", isDefault: true, config: { acmeEmail: "ada@example.com", httpPort: 80, httpsPort: 443, onDemandTls: false, challenge: "http-01" }, configSchema: caddySchema }),
    comp({ id: "cmp_sqlite", kind: "storage", component: "s/sqlite", version: "0.1.0", name: "SQLite", isDefault: true, config: { path: "/var/lib/kild/kild.db", wal: true, busyTimeout: 5000, backups: "daily" }, configSchema: sqliteSchema }),
    comp({ id: "cmp_github", kind: "source", component: "src/github", version: "0.1.0", name: "GitHub", isDefault: true, config: { appId: "912345", installationUrl: "https://github.com/apps/kild-example" }, configSchema: githubSchema }),
    // The volume driver the kild agent runs as root: listed with the rest, lifecycle and config through the agent.
    comp({
      id: "agent:dir",
      kind: "volume",
      component: "v/dir",
      version: "0.1.0",
      name: "dir",
      isDefault: true,
      agent: true,
      state: "serving",
      config: { root: "/var/lib/kild-agent/volumes" },
      configSchema: { type: "object", properties: { root: { type: "string", title: "Volume directory", description: "Where volumes live on this host." } } },
    }),
    // A second driver, to see what another one means for a service with data.
    comp({ id: "agent:tank", kind: "volume", component: "v/zfs", version: "0.1.0", name: "tank", isDefault: false, agent: true, state: "serving", config: { dataset: "tank/kild" }, configSchema: { type: "object", properties: { dataset: { type: "string", title: "Dataset" } } } }),
    // A component in WebAssembly, with more hosts than fit on a line.
    comp({
      id: "cmp_meridian", kind: "dns", component: "dns/meridian", version: "1.2.0", name: "Meridian DNS for customer domains in Europe", isDefault: false, state: "serving", tier: "verified",
      config: { apiUrl: "https://api.meridian.example.com" }, configSchema: { type: "object", properties: { apiUrl: { type: "string", title: "API address" } } },
      sandbox: { internet: true, hosts: ["api.meridian.example.com", "*.certificates.eu-central-1.meridian-infrastructure.example.com", "status.meridian.example.com:8443", "203.0.113.0/24"], memoryBytes: 128 * MB, callTimeoutMs: 30_000 },
    }),
    // A second container backend, kept disabled: disabling Docker offers it as the new default.
    comp({ id: "cmp_podman", kind: "container", component: "c/container", version: "0.1.0", name: "Podman", isDefault: false, enabled: false, state: "stopped", config: { socket: "unix:///run/podman/podman.sock", network: "kild", pullPolicy: "if-not-present", logMaxSize: 10 * MB, stopTimeout: 10_000 }, configSchema: dockerSchema }),
    // A cluster that was there before (D365): the bot runs on it.
    comp({ id: "cmp_k8s", kind: "container", component: "c/kubernetes", version: "0.1.0", name: "Kubernetes", isDefault: false, state: "serving", config: { namespacePrefix: "kild-", onDrift: "report", podSecurity: "restricted" }, configSchema: kubernetesSchema }),
  ];

  const grace: User = { id: "usr_grace", email: "grace@example.com", name: "Grace Hopper", role: "admin" };
  const graceDraft: Changeset = {
    id: "cs_grace",
    environmentId: "env_prod",
    authorId: grace.id,
    author: authorOf(grace),
    baseRevision: 12,
    state: "draft",
    changes: [
      { id: "res_web:/variables/LOG_LEVEL", resourceId: "res_web", resourceName: "web-app", op: "update", path: "variables.LOG_LEVEL", before: "info", after: "debug", summary: "Change variable LOG_LEVEL" },
      { id: "res_web:/spec/config/replicas", resourceId: "res_web", resourceName: "web-app", op: "update", path: "config.replicas", before: 1, after: 2, summary: "Set replicas to 2" },
      { id: "res_redis:/name", resourceId: "res_redis", resourceName: "Redis", op: "update", path: "name", before: "Redis", after: "Cache", summary: "Rename to “Cache”" },
    ],
  };

  return {
    version: 3,
    signedIn: true,
    setupComplete: true,
    user,
    teammates: [grace],
    workspaceId: "wsp_personal",
    projects,
    environments,
    resources,
    variables,
    shared: {
      env_prod: [v("SENTRY_DSN", "https://4f1c@o12.ingest.sentry.io/77"), v("LOG_FORMAT", "json"), v("STRIPE_WEBHOOK_SECRET", undefined, { sealed: true })],
      env_staging: [v("SENTRY_DSN", "https://4f1c@o12.ingest.sentry.io/78"), v("FEATURE_FLAGS", "beta,new-billing")],
    },
    changesets: { env_prod: null, env_staging: null, env_sq: null, env_edge: null },
    otherDrafts: { env_prod: [graceDraft] },
    deployments,
    components,
    transitions: Object.fromEntries(components.map((c) => [c.id, []])),
    secrets: { cmp_docker: { registryPassword: "hunter22" }, cmp_github: { privateKey: "-----BEGIN RSA PRIVATE KEY-----", webhookSecret: "whsec" } },
    settings: {},
    // Seen recently, so the traffic wires show before the first observation tick.
    traffic: { env_prod: { "res_redis|res_web": now - 30_000 }, env_staging: { "res_api|res_worker": now - 2 * min } },
    sizeGroups: { env_prod: [{ id: "grp_media", name: "media", maxBytes: 50 * GB }] },
    seq: 1000,
    nextId: 100,
  };
}

function defaultsOf(schema: JsonSchema): Record<string, unknown> {
  return Object.fromEntries(Object.entries(schema.properties ?? {}).flatMap(([k, p]) => (p.default === undefined ? [] : [[k, p.default]])));
}

function hash(s: string): number {
  let h = 2166136261;
  for (let i = 0; i < s.length; i++) h = Math.imul(h ^ s.charCodeAt(i), 16777619);
  return h | 0;
}

// ---- schemas (x-ui hints, x-secret, x-action) ----

// The resource config schemas are core/api/schemas.go's, mirrored by
// TestMockSchemaMirror, minus the fake-pipeline switches this backend doesn't
// read, plus a node picker the Go backend doesn't have yet.
const noSim = (s: JsonSchema): JsonSchema => ({
  ...s,
  properties: Object.fromEntries(Object.entries(s.properties ?? {}).filter(([k]) => !k.startsWith("simulate"))),
});
const serviceBase = noSim(mirrored.service as unknown as JsonSchema);
const serviceSchema: JsonSchema = {
  ...serviceBase,
  properties: {
    ...serviceBase.properties,
  },
};
const databaseSchema: JsonSchema = noSim(mirrored.database as unknown as JsonSchema);
/** A resource kind's config schema as the server has it now. */
export const schemaOf = (kind: Resource["kind"]): JsonSchema =>
  kind === "database" ? databaseSchema : kind === "volume" ? volumeSchema : kind === "static" ? staticSchema : kind === "vm" ? vmSchema : serviceSchema;
const volumeSchema: JsonSchema = mirrored.volume as JsonSchema;
const staticSchema: JsonSchema = mirrored.static as unknown as JsonSchema;
const vmSchema: JsonSchema = mirrored.vm as unknown as JsonSchema;

const kubernetesSchema: JsonSchema = {
  type: "object",
  title: "Kubernetes",
  "x-action": "test",
  properties: {
    kubeconfig: { type: "string", title: "Kubeconfig", "x-secret": true, description: "Paste the output of kubectl config view --raw --minify --flatten. Encrypted, and never shown again.", "x-ui": { widget: "textarea", group: "Cluster", order: 1 } },
    namespacePrefix: { type: "string", title: "Namespace prefix", default: "kild-", description: "Every environment gets a namespace of its own, named with this and its id.", "x-ui": { group: "Cluster", order: 3 } },
    onDrift: { type: "string", title: "Changes by others", enum: ["report", "overwrite"], default: "report", description: "report: leave it, and say what differs in Test connection and in the log. overwrite: put Kild's value back.", "x-ui": { group: "Changes", order: 20 } },
    podSecurity: { type: "string", title: "Pod security", enum: ["restricted", "baseline"], default: "restricted", "x-ui": { group: "Security", order: 31 } },
  },
};

const dockerSchema: JsonSchema = {
  type: "object",
  title: "Docker",
  "x-action": "test",
  required: ["socket"],
  properties: {
    socket: { type: "string", title: "Docker socket", default: "unix:///var/run/docker.sock", "x-ui": { placeholder: "unix:///var/run/docker.sock", group: "Connection", order: 1 } },
    network: { type: "string", title: "Network name", default: "kild", "x-ui": { group: "Connection", order: 2 } },
    pullPolicy: { type: "string", title: "Pull images", enum: ["always", "if-not-present", "never"], default: "if-not-present", "x-ui": { widget: "segmented", group: "Images" } },
    registryUser: { type: "string", title: "Registry user", "x-ui": { group: "Images", advanced: true } },
    registryPassword: { type: "string", title: "Registry password", "x-secret": true, "x-ui": { widget: "password", group: "Images", advanced: true } },
    logMaxSize: { type: "integer", title: "Log file size", default: 10 * MB, minimum: MB, maximum: GB, "x-ui": { widget: "bytes", group: "Logs" } },
    stopTimeout: { type: "integer", title: "Stop timeout", default: 10_000, minimum: 0, maximum: 300_000, "x-ui": { widget: "duration", unit: "ms", group: "Lifecycle" } },
    // core/gpu SettingsSchema (D381), for the demo's GPUs (src/gpu/mock.ts).
    gpu: { type: "boolean", default: false, title: "Give GPUs to services", description: "Services of projects that may use GPUs get those of this machine, from NVIDIA, AMD and Intel. Only for code you trust: the GPU's driver runs in this machine's kernel. Test connection says what is missing.", "x-ui": { group: "GPUs", order: 86 } },
    gpuExclude: { type: "array", items: { type: "string" }, default: [], title: "GPUs taken out of use", description: "Cards that no service gets, for example one that drives a screen, by their ids or by their places in the machine, such as 0000:03:00.0.", "x-ui": { group: "GPUs", order: 86.1, widget: "stringlist" } },
  },
};

const buildkitSchema: JsonSchema = {
  type: "object",
  title: "BuildKit",
  "x-action": "test",
  properties: {
    address: { type: "string", title: "buildkitd address", default: "unix:///run/buildkit/buildkitd.sock", "x-ui": { order: 1 } },
    parallelism: { type: "integer", title: "Parallel builds", minimum: 1, maximum: 16, default: 4, "x-ui": { widget: "slider" } },
    cacheSize: { type: "integer", title: "Cache size", minimum: GB, maximum: 500 * GB, default: 20 * GB, "x-ui": { widget: "bytes" } },
    frontend: { type: "string", title: "Default builder", enum: ["dockerfile", "railpack", "nixpacks"], default: "dockerfile", "x-ui": { widget: "select" } },
  },
};

const bridgeSchema: JsonSchema = {
  type: "object",
  title: "Bridge network",
  properties: {
    subnet: { type: "string", title: "Subnet", default: "10.42.0.0/16", pattern: "^\\d+\\.\\d+\\.\\d+\\.\\d+/\\d+$" },
    mtu: { type: "integer", title: "MTU", minimum: 576, maximum: 9000, default: 1500, "x-ui": { advanced: true } },
    isolate: { type: "boolean", title: "Isolate environments", description: "Services only reach services in their own environment.", default: true },
  },
};

const caddySchema: JsonSchema = {
  type: "object",
  title: "Caddy",
  "x-action": "test",
  properties: {
    acmeEmail: { type: "string", title: "ACME email", format: "email", "x-ui": { placeholder: "you@example.com", group: "Certificates" } },
    challenge: { type: "string", title: "Challenge", enum: ["http-01", "tls-alpn-01", "dns-01"], default: "http-01", "x-ui": { widget: "segmented", group: "Certificates" } },
    cloudflareToken: { type: "string", title: "Cloudflare API token", description: "Needed for dns-01.", "x-secret": true, "x-ui": { widget: "password", group: "Certificates" } },
    onDemandTls: { type: "boolean", title: "On-demand TLS", default: false, "x-ui": { group: "Certificates", advanced: true } },
    httpPort: { type: "integer", title: "HTTP port", minimum: 1, maximum: 65535, default: 80, "x-ui": { group: "Ports" } },
    httpsPort: { type: "integer", title: "HTTPS port", minimum: 1, maximum: 65535, default: 443, "x-ui": { group: "Ports" } },
  },
};

const sqliteSchema: JsonSchema = {
  type: "object",
  title: "SQLite",
  properties: {
    path: { type: "string", title: "Database file", default: "/var/lib/kild/kild.db" },
    wal: { type: "boolean", title: "Write-ahead log", default: true },
    busyTimeout: { type: "integer", title: "Busy timeout", minimum: 0, maximum: 60_000, default: 5000, "x-ui": { widget: "duration", unit: "ms" } },
    backups: { type: "string", title: "Backups", enum: ["off", "daily", "hourly"], default: "daily", "x-ui": { widget: "segmented" } },
  },
};

const githubSchema: JsonSchema = {
  type: "object",
  title: "GitHub App",
  "x-action": "test",
  required: ["appId"],
  properties: {
    appId: { type: "string", title: "App ID", pattern: "^\\d+$" },
    installationUrl: { type: "string", title: "Install link", format: "uri" },
    privateKey: { type: "string", title: "Private key", "x-secret": true, "x-ui": { widget: "textarea", help: "The .pem file GitHub gave you when creating the app." } },
    webhookSecret: { type: "string", title: "Webhook secret", "x-secret": true, "x-ui": { widget: "password" } },
  },
};

// Shapes of the build cache, pull-through cache and image update API
// (core/api/ops_cache.go, core/registry/mirror.go, core/autoupdate).

import type { DeploymentState } from "@/api/types";

export interface CacheInstance {
  id: string;
  /** bc/local, bc/registry, bc/s3, bc/none… */
  component: string;
  name: string;
  shared: boolean;
  none: boolean;
  bytes: number;
  entries: number;
  lastHitMs?: number;
  /** Why usage could not be read; the numbers are then zero. */
  error?: string;
}

export interface CacheServiceUsage {
  id: string;
  name: string;
  bytes: number;
  entries: number;
  lastHitMs?: number;
  builds: number;
  steps: number;
  cachedSteps: number;
  /** 0..1 */
  hitRate: number;
  avgBuildMs: number;
  lastBuildAt?: string;
}

export interface CacheProjectUsage {
  id: string;
  name: string;
  bytes: number;
  entries: number;
  hitRate: number;
  builds: number;
  /** 0: no limit. */
  maxBytes: number;
  services: CacheServiceUsage[] | null;
}

export interface CacheUsage {
  instances: CacheInstance[] | null;
  projects: CacheProjectUsage[] | null;
  maxAgeMs: number;
  nextPrune?: string;
}

export interface CacheFreed {
  freedBytes: number;
  removedEntries: number;
  errors?: string[];
}

export interface MirrorStats {
  hits: number;
  misses: number;
  revalidations: number;
  stale: number;
  errors: number;
  bytesServed: number;
  bytesFetched: number;
  lastError?: string;
  lastErrorAt?: string;
  lastUsed?: string;
}

export interface MirrorImage {
  repository: string;
  tags: string[] | null;
  digest: string;
  mediaType: string;
  bytes: number;
  lastUsed: string;
}

export interface MirrorUpstream {
  name: string;
  url: string;
  enabled: boolean;
  tagTtlMs?: number;
  /** <registry>/<prefix>/<name> */
  path: string;
  images: number;
  bytes: number;
  stats: MirrorStats;
  items?: MirrorImage[] | null;
}

export interface MirrorsView {
  enabled: boolean;
  registry: string;
  prefix: string;
  upstreams: MirrorUpstream[] | null;
  problems?: string[];
}

/** One image in the node's image store (GET /v1/cache/images). */
export interface NodeImage {
  ref: string;
  digest: string;
  sizeBytes: number;
  createdAt?: string;
  /** A workload references it; pruning keeps it. */
  inUse: boolean;
  /** Its containerd namespace when not the agent's own: a c/gvisor instance's, where sandboxes run. */
  namespace?: string;
  /** The sandboxes that run from it. */
  sandboxes?: ImageSandbox[];
  /** Services that do not run now and start from it again; pruning keeps it. */
  neededBy?: { resourceId: string; name: string; projectId: string; environmentId: string; state: DeploymentState }[];
}

export interface ImageSandbox {
  id: string;
  name: string;
  projectId: string;
  environmentId: string;
}

/** A running "Prune unused" (images.prune events on the instance topic). The totals are counted before the first image goes. */
export interface ImagePruneProgress {
  id: string;
  state: "running" | "done" | "failed";
  total: number;
  done: number;
  totalBytes: number;
  doneBytes: number;
  current?: string;
  error?: string;
  /** The node it runs on; absent: the server's own machine. */
  node?: string;
}

export interface NodeImages {
  /** Largest first. */
  images: NodeImage[];
  totalBytes: number;
  inUseBytes: number;
  unusedBytes: number;
  unused: number;
  /** The node did not answer in time: this is its last answer. */
  stale?: boolean;
}

export interface ImagesPruned {
  removed: string[];
  reclaimedBytes: number;
}

export interface MirrorHost {
  upstream: string;
  mirror: string;
  hostsToml: string;
  buildkitToml: string;
}

export interface MirrorCheck {
  reachable: boolean;
  status?: number;
  latencyMs: number;
  error?: string;
}

export interface MirrorFreed {
  removed: number;
  freedBytes: number;
}

export type UpdateMode = "off" | "notify" | "stage" | "auto";
export type UpdateStatus = "up-to-date" | "available" | "staged" | "deploying" | "soaking" | "rolled-back" | "failed" | "skipped" | "error" | "";

export interface UpdateEvent {
  at: string;
  action: "following" | "found" | "staged" | "deploying" | "updated" | "failed" | "rolled-back" | "skipped" | "error";
  from?: string;
  to?: string;
  deploymentId?: string;
  message: string;
}

export interface UpdateState {
  environmentId: string;
  resourceId: string;
  projectId: string;
  name: string;
  /** The followed reference. */
  image: string;
  mode: UpdateMode;
  status: UpdateStatus;
  current?: string;
  latest?: string;
  target?: string;
  deploymentId?: string;
  liveAt?: string;
  checkedAt?: string;
  nextCheck?: string;
  foundAt?: string;
  error?: string;
  skipped: string[] | null;
  history: UpdateEvent[] | null;
}

// ---- tool caches (core/api/ops_toolcache.go, D206) ----

/** The server's list: turbo, npm, cargo… */
export type ToolId = string;

export interface ToolCacheView {
  id: ToolId;
  name: string;
  /** Its language: JavaScript, Rust… */
  group: string;
  /** Downloads, Downloads and compiled dependencies, Build output or Task results. */
  keeps: string;
  /** It has a remote cache of its own; the others keep folders. */
  remote: boolean;
  folders: string[];
  /** The line that mounts its folder in a Dockerfile. */
  dockerfile?: string;
  /** How to use the folder outside Kild. */
  command?: string;
  /** toolcache.<id>.enabled for the project. */
  enabled: boolean;
  /** Kild sets it up in its own builds (Go needs the kild CLI, so only outside Kild). */
  inBuilds: boolean;
  /** The tool reports how long a cached task took (Turborepo). */
  savesTime: boolean;
  /** Of this project alone. */
  bytes: number;
  entries: number;
  /** What the workspace's projects share of it. */
  sharedBytes: number;
  sharedEntries: number;
  lastUsedMs?: number;
  hits: number;
  misses: number;
  uploads: number;
  refused: number;
  /** 0..1 */
  hitRate: number;
  savedMs?: number;
  /** When an upload last found the quota full (unix ms). */
  quotaHitAt?: number;
  url: string;
}

export interface ToolCachesView {
  /** toolcache.enabled for the project. */
  enabled: boolean;
  /** A running build cache component keeps tool caches. */
  available: boolean;
  /** Why not, and how to fix it. */
  reason?: string;
  instanceId?: string;
  component?: string;
  /** Of this project alone. */
  bytes: number;
  /** 0: no limit. */
  quotaBytes: number;
  /** One cache with the workspace's other projects (cache.share_projects). */
  sharing: boolean;
  /** The first level that turned it off. */
  sharingOff?: "server" | "workspace" | "project";
  /** You may clear what is shared. */
  sharedManage: boolean;
  sharedBytes: number;
  sharedQuotaBytes: number;
  maxAgeMs: number;
  maxBlobBytes: number;
  sharedWrite: "environments" | "protected";
  tools: ToolCacheView[] | null;
}

export interface ToolSetupFile {
  /** The build secret id in Kild's builds. */
  id: string;
  /** Where the tool looks for it. */
  path: string;
  content: string;
}

export interface ToolSetup {
  tool: ToolId;
  name: string;
  url: string;
  vars?: Record<string, string>;
  files?: ToolSetupFile[] | null;
  notes?: string[] | null;
}

export interface ToolCacheToken {
  token: string;
  expiresAt: string;
  /** Scopes read, in order. */
  read: string[] | null;
  /** The scope written; empty: read-only. */
  write?: string;
  setups: ToolSetup[] | null;
}

// Key-value resources (P3b, D207, D271 to D274): hand-written mirrors of the
// dashboard JSON in core/api/ops_kv.go (the "Dashboard API" of the kv contract).
// shortcut: hand-written until `just gen` puts the kv operations in web/src/gen/api; then import those types instead.

export interface KVCapabilities {
  /** Lists come back ordered by key (builtin). Without it (redis) a list is in no order and may repeat a key. */
  orderedList: boolean;
  /** The data API can stream changes (GET /watch). */
  watch: boolean;
  /** ifVersion / ifAbsent are honoured. */
  cas: boolean;
  /** Export reads one consistent snapshot. */
  snapshotExport: boolean;
}

export interface KVSettings {
  valueMaxBytes: number;
  /** 0: keys never expire unless a write sets a ttl. */
  defaultTtlMs: number;
  keyMaxBytes: number;
  listMax: number;
  bulkMax: number;
}

export interface KVStats {
  /** Includes expired keys the sweeper has not removed yet. */
  keys: number;
  sizeBytes: number;
  version: number;
  at: string;
}

export interface KVNamespace {
  /** "" is the default namespace. */
  name: string;
  keys: number;
}

/** GET /v1/kv/{id}. */
export interface KVView {
  id: string;
  name: string;
  environmentId: string;
  /** "builtin", or the kv/* component instance that keeps its keys. */
  store: string;
  /** The data API address services use (KV_URL). */
  url: string;
  capabilities: KVCapabilities;
  settings: KVSettings;
  stats: KVStats;
  /** "" first. */
  namespaces: KVNamespace[];
  /** Why its store is not ready, and what to do. */
  problem?: string;
  tokenGeneration: number;
  /** How long its keys are kept after it is deleted (kv.delete_grace). */
  graceMs: number;
}

/** One row of GET /v1/kv/{id}/keys. */
export interface KVKey {
  key: string;
  ns: string;
  version: number;
  /** RFC 3339; absent when it never expires. */
  expiresAt?: string;
  size: number;
  contentType: string;
  /** The first characters of a text or JSON value. */
  preview?: string;
}

export interface KVKeyPage {
  items: KVKey[];
  /** Opaque cursor for the next page; absent on the last. */
  next?: string;
}

/** GET /v1/kv/{id}/value. */
export interface KVValue {
  key: string;
  ns: string;
  version: number;
  expiresAt?: string;
  contentType: string;
  size: number;
  /** The value, when it is JSON. */
  value?: unknown;
  /** The value, when it is text. */
  text?: string;
  /** The value as base64, otherwise. */
  data?: string;
}

export interface PutInput {
  ns?: string;
  key: string;
  text?: string;
  data?: string;
  contentType?: string;
  /** 0: none. */
  ttlMs?: number;
  keepTtl?: boolean;
  ifVersion?: number;
  ifAbsent?: boolean;
}

export interface PutResult {
  version: number;
  expiresAt?: string;
}

export interface ImportSkip {
  line: number;
  reason: string;
}

export interface ImportResult {
  count: number;
  /** At most 100. */
  skipped: ImportSkip[];
}

export interface KVConnection {
  url: string;
  /** Read and write (KV_TOKEN). */
  token: string;
  /** Read only (KV_READ_TOKEN). */
  readToken: string;
}

export interface KVRotation {
  generation: number;
  /** Services redeployed with the new token. */
  redeployed: string[];
  /** Services that reference the store; until redeployed they get 401. */
  connected: string[];
}

/** The live event on env.<id>: kind "kv.stats", id = the store's id, every kv.metrics.interval when the version moved. */
export type KVStatsEvent = KVStats;

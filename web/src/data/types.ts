// Handwritten mirror of the database API's JSON (core/api/ops_db.go,
// core/dbx/dbx.go, core/templates/render.go). Keep in step with the Go types.

export type Engine = "postgres" | "mysql" | "redis" | "mongo" | "couchdb" | "qdrant" | "";

export interface TemplateMeta {
  id: string;
  version?: number;
  service?: string;
  engine?: string;
  port?: number;
  pooler?: string;
  poolerOf?: string;
  connect?: string[];
  extensions?: { name: string; title?: string; image: string }[];
  backup?: { dump: string[]; restore: string[] };
}

export type PoolMode = "transaction" | "session" | "statement";

export interface PoolingView {
  enabled: boolean;
  resourceId?: string;
  name?: string;
  mode: PoolMode;
  maxClientConn: number;
  defaultPoolSize: number;
}

export interface DatabaseView {
  engine: Engine;
  template?: TemplateMeta;
  image?: string;
  version?: string;
  running: boolean;
  deploymentId?: string;
  explorer: boolean;
  extensions: boolean;
  pooling?: PoolingView;
  connect: string[];
  backup?: { dump: string[]; restore: string[] };
  /** Measured every db.size.interval for the database storage quota. */
  sizeBytes?: number;
  sizeMeasuredAt?: string;
}

export type ObjectKind = "table" | "view" | "collection" | "keyspace" | "database";

export interface DbObject {
  schema?: string;
  name: string;
  kind: ObjectKind;
  /** Estimate; -1 unknown. */
  rows: number;
}

export interface BrowseRequest {
  schema?: string;
  name?: string;
  key?: string;
  pattern?: string;
  cursor?: string;
  limit?: number;
}

export interface Column {
  name: string;
  type?: string;
}

export interface Result {
  columns: Column[];
  rows: unknown[][];
  affected?: number;
  command?: string;
  truncated?: boolean;
  next?: string;
  elapsedMs: number;
}

export interface Classification {
  write: boolean;
  dangerous: boolean;
  reason?: string;
}

export interface QueryInput {
  query: string;
  write?: boolean;
  confirm?: string;
}

export interface QueryOutput {
  result: Result;
  classification: Classification;
}

export interface Extension {
  name: string;
  defaultVersion?: string;
  /** Empty: not installed. */
  installedVersion?: string;
  comment?: string;
  title?: string;
  /** The running image has it. */
  available: boolean;
  /** When not available: an image that has it (enabling stages the switch). */
  image?: string;
}

export interface SetExtensionInput {
  enabled: boolean;
  cascade?: boolean;
  confirm?: string;
}

/** A changeset as returned by staging endpoints; only what the UI reads. */
export interface StagedChangeset {
  id: string;
  changes: unknown[];
}

export interface SetExtensionOutput {
  state: "enabled" | "disabled" | "staged";
  image?: string;
  changeset?: StagedChangeset;
}

export interface SetPoolingInput {
  enabled: boolean;
  mode?: PoolMode;
  maxClientConn?: number;
  defaultPoolSize?: number;
  position?: { x: number; y: number };
}

export interface SetPoolingOutput {
  pooling: PoolingView;
  changeset?: StagedChangeset;
}

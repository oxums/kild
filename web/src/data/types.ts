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

// ---- image and type (core/api/ops_db_image.go, D113)

/** none: the same data files. major: another major version. product: another product of the engine. unknown: an image Kild doesn't know. */
export type ImageRisk = "none" | "major" | "product" | "unknown";

export interface ImageChoice {
  image: string;
  repo: string;
  templateId: string;
  title: string;
  note?: string;
  current?: boolean;
  risk: ImageRisk;
}

export interface DBReference {
  resourceId: string;
  resource: string;
  variable: string;
  key: string;
}

export interface TypeChoice {
  templateId: string;
  title: string;
  description?: string;
  engine?: string;
  icon?: { kind: string; value: string; color?: string };
  breaks: DBReference[];
}

export interface DatabaseImages {
  image: string;
  repo: string;
  tag?: string;
  major?: string;
  templateId?: string;
  engine?: string;
  images: ImageChoice[];
  types: TypeChoice[];
  references: DBReference[];
  volumes: string[];
}

export interface SwitchImageInput {
  image: string;
  freshVolume?: boolean;
  confirm?: string;
}

export interface SwitchImageOutput {
  image: string;
  risk: ImageRisk;
  detached: string[];
  changeset?: StagedChangeset;
}

export interface ReplaceInput {
  templateId: string;
  values?: Record<string, string>;
  name?: string;
  confirm?: string;
}

export interface ReplaceOutput {
  resourceId: string;
  ids: Record<string, string>;
  detached: string[];
  breaks: DBReference[];
  notes: string[];
  changeset?: StagedChangeset;
}

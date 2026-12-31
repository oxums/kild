// Buckets, objects, keys and volume snapshots as the UI sees them. JSON names
// follow docs/24-p2-storage.md's HTTP API tables; buckets/api.ts maps the
// server's views onto these (and will map the generated client's once
// `bun run gen:api` has the bucket operations).
import type { ID, ISODate } from "@/api/types";
import type { CorsRule } from "./access";

export interface BucketUsage {
  objects: number;
  bytes: number;
  /** Unfinished multipart uploads (their parts count towards bytes). */
  multipartUploads?: number;
  measuredAt: ISODate;
}

/** A Kild bucket: a `bucket` resource joined with its record (GET /v1/environments/{env}/buckets). */
export interface Bucket {
  /** The bucket resource's id. */
  id: ID;
  environmentId: ID;
  name: string;
  /** The name S3 clients use, `<slug>-<6 random>`, kept on rename. */
  s3Name: string;
  endpoint: string;
  region: string;
  /** The storage component instance it lives on (`s/local`, `s/s3`, `s/r2`…). */
  storageInstance: string;
  usage?: BucketUsage;
  /** 0: no limit. */
  maxBytes: number;
  /** Anonymous reads of objects (applied config). */
  public: boolean;
  /** With public: anonymous listing too. */
  publicList?: boolean;
  /** With public: only keys under these prefixes; empty: the whole bucket. */
  publicPrefixes?: string[];
  /** Public, but setting s3.gateway.public.allowed is off: anonymous requests are refused. */
  publicBlocked?: boolean;
  /** With public: base URLs anonymous clients use (path-style, then virtual-host style); append a key. */
  publicUrls?: string[];
  /** The bucket's own CORS rules (applied); empty: the instance setting s3.gateway.cors.origins applies. */
  cors?: CorsRule[];
  keysCount: number;
  createdAt?: ISODate;
  /** Set while the bucket is deleted and within s3.buckets.delete_grace. */
  deletedAt?: ISODate;
  /** When the grace ends and the data is erased. */
  restoreUntil?: ISODate;
}

export interface BucketObject {
  key: string;
  size: number;
  etag?: string;
  contentType?: string;
  lastModified: ISODate;
  metadata?: Record<string, string>;
}

/** One page of a listing with delimiter "/": objects directly under the prefix and the sub-folders (common prefixes). */
export interface ObjectPage {
  prefix: string;
  objects: BucketObject[];
  /** Common prefixes, each ending in "/". */
  folders: string[];
  /** Pass as `after` for the next page; absent on the last. */
  next?: string;
}

export type KeyPermission = "read" | "readwrite";

export interface BucketKey {
  id: ID;
  name: string;
  accessKeyId: string;
  permission: KeyPermission;
  createdAt: ISODate;
  lastUsedAt?: ISODate;
  expiresAt?: ISODate;
  /** The key the bucket's variables hold. */
  current?: boolean;
}

/** A key as created: its secret is returned once. */
export interface NewBucketKey extends BucketKey {
  secretAccessKey: string;
}

export interface Presigned {
  url: string;
  expiresAt: ISODate;
}

export type SnapshotReason = "manual" | "backup" | "pre-restore" | "pre-update" | "point";

export interface Snapshot {
  id: ID;
  volumeId: ID;
  name: string;
  reason: SnapshotReason;
  createdAt: ISODate;
  /** Bytes the volume held when it was taken. */
  sizeBytes: number;
  /** Bytes only this snapshot holds (copy-on-write), when the driver knows. */
  exclusiveBytes?: number;
  /** Who took it: a user name, or "system". */
  createdBy?: string;
}

export interface SnapshotCapability {
  supported: boolean;
  /** The bound volume component, e.g. `v/dir`. */
  driver?: string;
  /** Why not, in one sentence. */
  reason?: string;
  /** How to switch: a setting, a command or a component to add. */
  fix?: string;
}

/** Who a volume's files should belong to (GET …/volumes/{id}/permissions, D71). */
export interface VolumeOwner {
  /** uid:gid as the service sees them; empty when Kild doesn't know. */
  owner?: string;
  source?: "volumeOwner" | "runAsUser" | "workload" | "";
  service?: string;
  serviceId?: ID;
  /** The volume driver can change owners. */
  supported: boolean;
  /** Why not, with the fix. */
  reason?: string;
}

/** What "Fix volume permissions" changed. */
export interface FixPermissionsResult {
  owner: string;
  files: number;
  changed: number;
  skipped: number;
  durationMs: number;
  /** Restart this service so it picks the change up. */
  serviceId?: ID;
}

export interface StagedResult {
  /** The volume resource the restore or clone stages. */
  volumeId: ID;
}

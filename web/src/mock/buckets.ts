// The in-browser bucket and snapshot backend (?mock=1), faithful to
// docs/24-p2-storage.md's HTTP API and web/src/buckets/types.ts. A bucket
// resource gets its record (S3 name, first key, variables) once it is
// deployed, like core/s3gw/buckets; deleting it and deploying starts the
// grace period. State lives in the MockServer's persisted state; uploaded
// bytes stay in memory (a reload keeps the listing, with generated content).
//
// Try the failure paths: an upload whose name contains "fail" is refused
// half-way; volume "pg-data" is on v/dir, which can't take snapshots.
import { api, ApiError } from "@/api/api";
import type { Resource, Variable } from "@/api/types";
import { accessOf } from "@/buckets/access";
import type { BucketsApi } from "@/buckets/api";
import type { Bucket, BucketKey, BucketObject, NewBucketKey, Snapshot, SnapshotCapability, VolumeOwner } from "@/buckets/types";
import { getSetting } from "@/settings/store";
import { mockServer } from "./index";
import type { MockServer } from "./server";

interface Obj {
  size: number;
  etag: string;
  contentType: string;
  lastModified: string;
  metadata?: Record<string, string>;
}
interface Key extends BucketKey {
  secret: string;
  revoked?: boolean;
}
interface Rec {
  s3Name: string;
  createdAt: string;
  deletedAt?: string;
  restoreUntil?: string;
  /** The resource as last seen, so Restore can stage it again with the same id. */
  resource: Resource;
  multipart?: number;
}
interface State {
  records: Record<string, Rec>;
  objects: Record<string, Record<string, Obj>>;
  keys: Record<string, Key[]>;
  snapshots: Record<string, Snapshot[]>;
}

const KB = 1024;
const MB = KB * KB;
const GB = KB * MB;
const H = 3_600_000;
const D = 24 * H;
const ENDPOINT = "http://localhost:7690";
const REGION = "kild";
const GRACE = 7 * D;
const iso = (t: number) => new Date(t).toISOString();
const clone = <T>(v: T): T => JSON.parse(JSON.stringify(v)) as T;
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const B32 = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567";
const rnd = (n: number, abc = B32) => Array.from({ length: n }, () => abc[Math.floor(Math.random() * abc.length)]).join("");
const hex = (n: number) => rnd(n, "0123456789abcdef");
const fail = (status: number, what: string, why: string, fix: string, code?: string) => new ApiError(status, what, `${why} ${fix}`, code);

const TYPES: Record<string, string> = {
  jpg: "image/jpeg",
  jpeg: "image/jpeg",
  png: "image/png",
  webp: "image/webp",
  svg: "image/svg+xml",
  gif: "image/gif",
  mp4: "video/mp4",
  webm: "video/webm",
  pdf: "application/pdf",
  json: "application/json",
  txt: "text/plain",
  md: "text/markdown",
  log: "text/plain",
  csv: "text/csv",
  html: "text/html",
  css: "text/css",
  js: "text/javascript",
  gz: "application/gzip",
  zip: "application/zip",
};
const typeOf = (key: string) => TYPES[key.slice(key.lastIndexOf(".") + 1).toLowerCase()] ?? "application/octet-stream";

/** A few hundred objects in nested folders, deterministic so a reload looks the same. */
function demoObjects(now: number): Record<string, Obj> {
  let s = 7;
  const r = () => ((s = (s * 16807) % 2147483647) / 2147483647);
  const out: Record<string, Obj> = {};
  const put = (key: string, size: number, age: number, metadata?: Record<string, string>) => {
    out[key] = { size: Math.round(size), etag: `"${Math.floor(r() * 2 ** 48).toString(16).padStart(12, "0")}${Math.floor(r() * 2 ** 48).toString(16).padStart(12, "0")}"`, contentType: typeOf(key), lastModified: iso(now - age), ...(metadata && { metadata }) };
  };
  put("README.md", 2.1 * KB, 30 * D);
  put("config.json", 640, 4 * D);
  put("robots.txt", 68, 20 * D);
  for (let i = 1; i <= 64; i++) put(`avatars/user-${String(i).padStart(3, "0")}.jpg`, 18 * KB + r() * 90 * KB, r() * 40 * D, { "uploaded-by": "web-app" });
  for (let m = 1; m <= 12; m++)
    for (let i = 1; i <= 12 + Math.floor(r() * 8); i++) {
      const ext = ["png", "jpg", "pdf", "webp", "mp4", "json"][Math.floor(r() * 6)]!;
      const big = ext === "mp4" ? 40 * MB : ext === "pdf" ? 3 * MB : 2 * MB;
      put(`uploads/2026/${String(m).padStart(2, "0")}/file-${m}-${i}.${ext}`, 20 * KB + r() * big, (13 - m) * 25 * D + r() * 20 * D);
    }
  for (let i = 1; i <= 14; i++) put(`backups/db/pg-2026-11-${String(i + 10).padStart(2, "0")}.sql.gz`, 180 * MB + r() * 60 * MB, (15 - i) * D);
  for (let i = 1; i <= 30; i++) put(`logs/app-2026-12-${String(i).padStart(2, "0")}.log`, 40 * KB + r() * 4 * MB, (31 - i) * D);
  put("public/index.html", 3.4 * KB, 2 * D);
  put("public/css/site.css", 22 * KB, 2 * D);
  put("public/js/app.js", 148 * KB, 2 * D);
  put("public/img/logo.svg", 4.1 * KB, 60 * D);
  put("drafts/", 0, 9 * D); // a folder marker ("New folder" in the S3 console)
  return out;
}

function seed(server: MockServer): State {
  const now = Date.now();
  const s: State = { records: {}, objects: {}, keys: {}, snapshots: {} };
  if (server.headResource("bkt_media")) {
    s.objects.bkt_media = demoObjects(now);
    s.keys.bkt_media = [
      { id: "key_default", name: "default", accessKeyId: `KILD${rnd(16)}`, secret: rnd(40, B32 + "abcdefghijklmnopqrstuvwxyz0123456789+/"), permission: "readwrite", createdAt: iso(now - 30 * D), lastUsedAt: iso(now - 3 * 60_000), current: true },
      { id: "key_cdn", name: "cdn-readonly", accessKeyId: `KILD${rnd(16)}`, secret: rnd(40), permission: "read", createdAt: iso(now - 12 * D), lastUsedAt: iso(now - 2 * D), expiresAt: iso(now + 30 * D) },
    ];
  }
  if (server.headResource("vol_redis"))
    s.snapshots.vol_redis = [
      { id: "snap_3", volumeId: "vol_redis", name: "before-upgrade", reason: "manual", createdAt: iso(now - 2 * H), sizeBytes: 228 * MB, exclusiveBytes: 4 * MB, createdBy: "Ada Lovelace" },
      { id: "snap_2", volumeId: "vol_redis", name: "nightly-2026-12-12", reason: "backup", createdAt: iso(now - 21 * H), sizeBytes: 221 * MB, exclusiveBytes: 12 * MB, createdBy: "system" },
      { id: "snap_1", volumeId: "vol_redis", name: "pre-restore-2026-12-01", reason: "pre-restore", createdAt: iso(now - 12 * D), sizeBytes: 190 * MB, exclusiveBytes: 31 * MB, createdBy: "system" },
    ];
  return s;
}

let instance: BucketsApi | null = null;

/** The mock BucketsApi over the running MockServer. */
export function mockBuckets(): BucketsApi {
  if (instance) return instance;
  const server = mockServer();
  if (!server) throw new Error("The mock backend isn't running");
  return (instance = createMockBuckets(server));
}

/** For tests. */
export function resetMockBuckets() {
  instance = null;
}

export function createMockBuckets(server: MockServer): BucketsApi {
  const holder = server.state as typeof server.state & { buckets?: State };
  const st = (): State => (holder.buckets ??= seed(server));
  const save = () => server.persist();
  /** Uploaded bytes, in memory only. */
  const blobs = new Map<string, Blob>();

  async function call<T>(fn: () => T | Promise<T>): Promise<T> {
    const lo = getSetting("ui.mock.latency_min");
    const hi = getSetting("ui.mock.latency_max");
    await sleep(lo + Math.random() * Math.max(0, hi - lo));
    if (Math.random() < getSetting("ui.mock.api_failure_rate")) throw new ApiError(503, "The server is busy", "Simulated failure (ui.mock.api_failure_rate). Try again.");
    if (!server.state.signedIn) throw new ApiError(401, "Not signed in", "Your session has ended. Sign in again.");
    const out = await fn();
    save();
    return out === undefined ? out : clone(out);
  }

  const head = (envId: string) => server.state.resources[envId] ?? [];

  /** Buckets of an environment: deployed ones get their record (and first key) on first sight; ones that left the head start their grace. */
  function sync(envId: string): void {
    const s = st();
    const now = Date.now();
    for (const r of head(envId).filter((x) => x.kind === "bucket")) {
      let rec = s.records[r.id];
      if (!rec) {
        rec = s.records[r.id] = { s3Name: `${r.name.toLowerCase().replace(/[^a-z0-9]+/g, "-").replace(/^-|-$/g, "") || "bucket"}-${rnd(6, "abcdefghijklmnopqrstuvwxyz0123456789")}`, createdAt: iso(now), resource: clone(r) };
        s.objects[r.id] ??= {};
        if (!s.keys[r.id]?.length) s.keys[r.id] = [newKey("default", "readwrite", undefined, true)];
        writeVars(r.id, rec, s.keys[r.id]!.find((k) => k.current)!);
      }
      rec.resource = clone(r);
      delete rec.deletedAt;
      delete rec.restoreUntil;
    }
    const alive = new Set(head(envId).map((r) => r.id));
    for (const [id, rec] of Object.entries(s.records)) {
      if (rec.resource.environmentId !== envId || alive.has(id) || rec.deletedAt) continue;
      rec.deletedAt = iso(now);
      rec.restoreUntil = iso(now + GRACE);
    }
  }

  function newKey(name: string, permission: Key["permission"], expiresAt?: string, current = false): Key {
    return { id: server.newId("key"), name, accessKeyId: `KILD${rnd(16)}`, secret: rnd(40, B32 + "abcdefghijklmnopqrstuvwxyz0123456789+/"), permission, createdAt: iso(Date.now()), expiresAt, ...(current && { current }) };
  }

  const varsFor = (rec: Rec, k: Key) => ({
    BUCKET: rec.s3Name,
    ENDPOINT,
    REGION,
    ACCESS_KEY_ID: k.accessKeyId,
    AWS_ENDPOINT_URL_S3: ENDPOINT,
    AWS_REGION: REGION,
    AWS_ACCESS_KEY_ID: k.accessKeyId,
    S3_BUCKET: rec.s3Name,
  });

  /** The first key's variables, applied with the bucket (the server writes them when it creates the bucket). */
  function writeVars(rid: string, rec: Rec, k: Key) {
    const list = (server.state.variables[rid] ??= []);
    const set = (name: string, value: string, sealed = false) => {
      const v: Variable = { name, value: sealed ? undefined : value, sealed, scope: "both" };
      const i = list.findIndex((x) => x.name === name);
      if (i >= 0) list[i] = v;
      else list.push(v);
    };
    for (const [n, v] of Object.entries(varsFor(rec, k))) set(n, v);
    set("SECRET_ACCESS_KEY", k.secret, true);
    set("AWS_SECRET_ACCESS_KEY", k.secret, true);
  }

  function view(id: string): Bucket {
    const s = st();
    const rec = s.records[id]!;
    const objs = Object.values(s.objects[id] ?? {});
    const cfg = (rec.resource.config ?? {}) as { maxBytes?: number };
    const acc = accessOf(rec.resource.config);
    return {
      id,
      environmentId: rec.resource.environmentId,
      name: rec.resource.name,
      s3Name: rec.s3Name,
      endpoint: ENDPOINT,
      region: REGION,
      storageInstance: "s/local · local",
      usage: { objects: objs.length, bytes: objs.reduce((n, o) => n + o.size, 0), multipartUploads: rec.multipart ?? (id === "bkt_media" ? 2 : 0), measuredAt: iso(Date.now() - 20_000) },
      maxBytes: cfg.maxBytes ?? 0,
      public: acc.publicRead,
      publicList: acc.publicList,
      publicPrefixes: acc.publicPrefixes,
      publicUrls: acc.publicRead ? [`${ENDPOINT}/${rec.s3Name}/`] : undefined,
      cors: acc.cors,
      keysCount: (s.keys[id] ?? []).filter((k) => !k.revoked).length,
      createdAt: rec.createdAt,
      deletedAt: rec.deletedAt,
      restoreUntil: rec.restoreUntil,
    };
  }

  function bucket(envId: string, id: string): Rec {
    sync(envId);
    const rec = st().records[id];
    if (!rec || rec.resource.environmentId !== envId) {
      const staged = server.draftResources(envId).some((r) => r.id === id && r.kind === "bucket");
      if (staged) throw fail(409, "This bucket isn't created yet", "It is only staged in your draft.", "Deploy the staged changes to create it, then try again.", "not_deployed");
      throw fail(404, "Bucket not found", `No bucket with id ${id} in this environment.`, "It may have been deleted and its grace period ended. Reload the canvas.", "not_found");
    }
    return rec;
  }
  const live = (envId: string, id: string) => {
    const rec = bucket(envId, id);
    if (rec.deletedAt) throw fail(409, "This bucket is deleted", `It was deleted ${new Date(rec.deletedAt).toLocaleString()} and is kept until ${new Date(rec.restoreUntil!).toLocaleString()}.`, "Restore it first (bucket menu › Restore), then deploy.", "bucket_deleted");
    return rec;
  };
  const objects = (id: string) => (st().objects[id] ??= {});

  function usageAfter(envId: string, id: string, add: number) {
    const rec = st().records[id]!;
    const max = ((rec.resource.config ?? {}) as { maxBytes?: number }).maxBytes ?? 0;
    const used = Object.values(objects(id)).reduce((n, o) => n + o.size, 0);
    if (max > 0 && used + add > max)
      throw fail(403, "Bucket is full", `${rec.resource.name} holds ${(used / GB).toFixed(2)} GiB of its ${(max / GB).toFixed(2)} GiB max, and this would add ${(add / MB).toFixed(1)} MiB.`, "Raise its max size in the bucket's Settings tab (then deploy), or delete objects first.", "quota_exceeded");
    void envId;
  }

  function volume(envId: string, volumeId: string): Resource {
    const all = server.draftResources(envId);
    const v = all.find((r) => r.id === volumeId && r.kind === "volume");
    if (!v) throw fail(404, "Volume not found", `No volume with id ${volumeId} in this environment.`, "It may have been deleted. Reload the canvas.", "not_found");
    return v;
  }
  const capability = (v: Resource): SnapshotCapability =>
    v.name === "pg-data"
      ? {
          supported: false,
          driver: "v/dir",
          reason: "pg-data is on v/dir, which stores plain directories and can't take snapshots.",
          fix: "Add a v/btrfs or v/zfs component (Components › Add), then set it as this volume's volume component in Settings. v/btrfs needs: sudo apt-get install -y btrfs-progs",
        }
      : { supported: true, driver: "v/btrfs" };
  // Fix volume permissions (D71): the attached service's volumeOwner, a numeric runAsUser, else the user a node image runs as.
  function ownerOf(envId: string, volumeId: string): VolumeOwner {
    volume(envId, volumeId);
    const svc = server.draftResources(envId).find((r) => r.volumes?.some((x) => x.id === volumeId));
    const cfg = (svc?.config ?? {}) as { volumeOwner?: string; runAsUser?: string };
    const gid = (o: string) => (o.includes(":") ? o : `${o}:${o}`);
    const base = { service: svc?.name, serviceId: svc?.id, supported: true };
    if (cfg.volumeOwner) return { ...base, owner: gid(cfg.volumeOwner), source: "volumeOwner" };
    if (/^\d+(:\d+)?$/.test(cfg.runAsUser ?? "")) return { ...base, owner: gid(cfg.runAsUser!), source: "runAsUser" };
    return svc ? { ...base, owner: "1000:1000", source: "workload" } : base;
  }
  const snaps = (volumeId: string) => (st().snapshots[volumeId] ??= []);
  const snapOf = (volumeId: string, snapId: string) =>
    snaps(volumeId).find((x) => x.id === snapId) ?? (() => { throw fail(404, "Snapshot not found", `No snapshot ${snapId} on this volume.`, "It was deleted; refresh the list.", "not_found"); })();

  /** Stages a new volume next to the source; resolves to its id. */
  async function stageVolume(envId: string, v: Resource, name: string): Promise<string> {
    const taken = new Set(server.draftResources(envId).map((r) => r.name));
    let n = name;
    for (let i = 2; taken.has(n); i++) n = `${name}-${i}`;
    const size = (v.config?.sizeBytes as number | undefined) ?? v.sizeBytes ?? 5 * GB;
    await api.stageCreate({ environmentId: envId, name: n, kind: "volume", icon: { kind: "lucide", value: "hard-drive" }, config: { sizeBytes: size }, position: { x: v.position.x + 340, y: v.position.y } });
    const made = server.draftResources(envId).find((r) => r.name === n && r.kind === "volume");
    if (!made) throw fail(500, "Couldn't stage the volume", "The draft didn't list it.", "Reload the page and try again.");
    return made.id;
  }

  return {
    list: (envId) =>
      call(() => {
        server.env(envId);
        sync(envId);
        return Object.entries(st().records)
          .filter(([, r]) => r.resource.environmentId === envId)
          .map(([id]) => view(id));
      }),
    get: (envId, id) => call(() => (bucket(envId, id), view(id))),
    objects: (envId, id, q) =>
      call(() => {
        bucket(envId, id);
        const prefix = q.prefix ?? "";
        const delim = q.delimiter ?? "/";
        const limit = Math.max(1, q.limit ?? 1000);
        const keys = Object.keys(objects(id))
          .filter((k) => k.startsWith(prefix))
          .sort();
        // Collapse keys into entries (a sub-folder or an object), like ListObjectsV2 with a delimiter.
        const entries: string[] = [];
        const seen = new Set<string>();
        for (const k of keys) {
          const rest = k.slice(prefix.length);
          const i = delim ? rest.indexOf(delim) : -1;
          const entry = i >= 0 ? prefix + rest.slice(0, i + 1) : k;
          if (!seen.has(entry)) {
            seen.add(entry);
            entries.push(entry);
          }
        }
        const from = q.after ? entries.filter((e) => e > q.after!) : entries;
        const page = from.slice(0, limit);
        const next = from.length > limit ? page.at(-1) : undefined;
        const isFolder = (e: string) => e !== prefix && !!delim && e.endsWith(delim);
        const folders = page.filter(isFolder);
        const out: BucketObject[] = page.filter((e) => !isFolder(e)).map((k) => ({ key: k, ...objects(id)[k]! }));
        return { prefix, objects: out, folders, next };
      }),
    objectUrl: (envId, id, key) =>
      call(() => {
        bucket(envId, id);
        const o = objects(id)[key];
        if (!o) throw fail(404, "Object not found", `${key} isn't in this bucket.`, "It may have been deleted or moved; refresh the list.", "not_found");
        const blob = blobs.get(`${id}/${key}`) ?? generated(key, o);
        return URL.createObjectURL(blob);
      }),
    async put(envId, id, key, body, o) {
      await call(() => {
        live(envId, id);
        if (!key || key.length > 1024) throw fail(422, "Invalid key", "S3 keys are 1 to 1024 bytes.", "Use a shorter name.");
        usageAfter(envId, id, body.size);
      });
      // Progress over roughly a second per 4 MiB, never under 300 ms.
      const total = body.size;
      const ms = Math.min(6000, Math.max(300, (total / (4 * MB)) * 1000));
      const steps = 12;
      for (let i = 1; i <= steps; i++) {
        if (o?.signal?.aborted) throw new DOMException("Upload cancelled", "AbortError");
        await sleep(ms / steps);
        if (o?.signal?.aborted) throw new DOMException("Upload cancelled", "AbortError");
        if (i === steps / 2 && /fail/i.test(key)) throw fail(500, "Upload failed", "The storage component closed the stream half-way (simulated: the file name contains “fail”).", "Retry the upload; if it keeps failing, check the storage component on the Components page.");
        o?.onProgress?.(Math.round((total * i) / steps), total);
      }
      blobs.set(`${id}/${key}`, body);
      const obj: Obj = { size: total, etag: `"${hex(32)}"`, contentType: o?.contentType || body.type || typeOf(key), lastModified: iso(Date.now()) };
      objects(id)[key] = obj;
      save();
      return { key, ...clone(obj) };
    },
    remove: (envId, id, sel) =>
      call(() => {
        live(envId, id);
        const all = objects(id);
        const doomed = "prefix" in sel ? Object.keys(all).filter((k) => k.startsWith(sel.prefix)) : sel.keys.flatMap((k) => (k.endsWith("/") ? Object.keys(all).filter((x) => x.startsWith(k)) : [k]));
        let n = 0;
        for (const k of new Set(doomed))
          if (all[k]) {
            delete all[k];
            blobs.delete(`${id}/${k}`);
            n++;
          }
        return { deleted: n };
      }),
    copy: (envId, id, input) =>
      call(() => {
        live(envId, id);
        const all = objects(id);
        const { from, to } = input;
        if (!to || to === from) throw fail(422, "Pick another name", "The new key is the same as the old one.", "Type a different name or folder.");
        const pairs = from.endsWith("/") ? Object.keys(all).filter((k) => k.startsWith(from)).map((k) => [k, to + k.slice(from.length)] as const) : [[from, to] as const];
        if (!pairs.length || !all[pairs[0]![0]]) throw fail(404, "Object not found", `${from} isn't in this bucket.`, "Refresh the list; it may have been moved already.", "not_found");
        for (const [, t] of pairs) if (all[t] && !input.move) throw fail(409, "Name taken", `${t} already exists.`, "Pick another name, or delete it first.", "exists");
        for (const [f, t] of pairs) {
          all[t] = { ...all[f]!, lastModified: iso(Date.now()) };
          const b = blobs.get(`${id}/${f}`);
          if (b) blobs.set(`${id}/${t}`, b);
          if (input.move) {
            delete all[f];
            blobs.delete(`${id}/${f}`);
          }
        }
        return { copied: pairs.length };
      }),
    presign: (envId, id, input) =>
      call(() => {
        const rec = live(envId, id);
        const max = 7 * 86400;
        if (input.expiresSeconds > max) throw fail(422, "Link would live too long", `Presigned links last at most 7 days (s3.gateway.presign.max_expiry); you asked for ${Math.round(input.expiresSeconds / 86400)} days.`, "Pick a shorter lifetime, or raise s3.gateway.presign.max_expiry.");
        const k = st().keys[id]?.find((x) => x.current) ?? st().keys[id]?.[0];
        const date = new Date().toISOString().replace(/[-:]|\.\d+/g, "");
        const q = `X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=${k?.accessKeyId ?? "KILD"}%2F${date.slice(0, 8)}%2F${REGION}%2Fs3%2Faws4_request&X-Amz-Date=${date}&X-Amz-Expires=${input.expiresSeconds}&X-Amz-SignedHeaders=host&X-Amz-Signature=${hex(64)}`;
        return { url: `${ENDPOINT}/${rec.s3Name}/${input.key.split("/").map(encodeURIComponent).join("/")}?${q}`, expiresAt: iso(Date.now() + input.expiresSeconds * 1000) };
      }),
    keys: (envId, id) =>
      call(() => {
        bucket(envId, id);
        return (st().keys[id] ?? []).filter((k) => !k.revoked).map(({ secret: _s, revoked: _r, ...k }) => k);
      }),
    createKey: (envId, id, input) =>
      call((): NewBucketKey => {
        live(envId, id);
        const name = input.name.trim();
        if (!name) throw fail(422, "Name the key", "Every key needs a name, so you know later what uses it.", "Type one, e.g. “cdn” or “backup-job”.");
        const list = (st().keys[id] ??= []);
        if (list.some((k) => !k.revoked && k.name.toLowerCase() === name.toLowerCase())) throw fail(409, "That name is taken", `This bucket already has a key named “${name}”.`, "Pick another name, or revoke the old key first.", "name_taken");
        if (input.expiresAt && Date.parse(input.expiresAt) <= Date.now()) throw fail(422, "Expiry is in the past", "A key can't expire before it is made.", "Pick a later date, or no expiry.");
        const k = newKey(name, input.permission, input.expiresAt);
        list.push(k);
        const { secret, revoked: _r, ...rest } = k;
        return { ...rest, secretAccessKey: secret };
      }),
    revokeKey: (envId, id, keyId) =>
      call(() => {
        bucket(envId, id);
        const k = (st().keys[id] ?? []).find((x) => x.id === keyId && !x.revoked);
        if (!k) throw fail(404, "Key not found", "It was already revoked.", "Refresh the list.", "not_found");
        if (k.current) throw fail(409, "This key is in the bucket's variables", `Services reading ${"${{ … }}"} references use ${k.accessKeyId}; revoking it would cut them off.`, "Rotate keys first (a new key is staged into the variables), deploy, then revoke this one.", "key_in_use");
        k.revoked = true;
      }),
    rotateKeys: async (envId, id) => {
      const made = await call((): NewBucketKey => {
        const rec = live(envId, id);
        const list = (st().keys[id] ??= []);
        const k = newKey(`rotated-${new Date().toISOString().slice(0, 10)}`, "readwrite");
        for (const x of list) delete x.current;
        k.current = true;
        list.push(k);
        void rec;
        const { secret, revoked: _r, ...rest } = k;
        return { ...rest, secretAccessKey: secret };
      });
      const rec = st().records[id]!;
      const vars = varsFor(rec, { ...made, secret: made.secretAccessKey });
      await api.stageUpdate(envId, id, {
        variables: { ACCESS_KEY_ID: vars.ACCESS_KEY_ID, AWS_ACCESS_KEY_ID: vars.AWS_ACCESS_KEY_ID },
        sealedVariables: { SECRET_ACCESS_KEY: made.secretAccessKey, AWS_SECRET_ACCESS_KEY: made.secretAccessKey },
      });
      return made;
    },
    restore: async (envId, id) => {
      const rec = await call(() => {
        const r = bucket(envId, id);
        if (!r.deletedAt) throw fail(409, "Not deleted", `${r.resource.name} isn't deleted.`, "Nothing to restore.", "not_deleted");
        if (Date.parse(r.restoreUntil!) < Date.now()) throw fail(410, "Grace period over", `${r.resource.name}'s data was erased on ${new Date(r.restoreUntil!).toLocaleString()}.`, "Restore its objects from a backup instead.", "grace_over");
        return r;
      });
      server.mutateEnv(envId, () => {
        server.stage(envId, { resourceId: id, resourceName: rec.resource.name, op: "create", path: "", after: rec.resource, summary: `Restore bucket “${rec.resource.name}”` });
        return server.finish(envId);
      });
    },
    empty: (envId, id, confirmName) =>
      call(() => {
        const rec = live(envId, id);
        if (confirmName !== rec.resource.name) throw fail(428, "Type the bucket's name to confirm", `You typed “${confirmName}”.`, `Type “${rec.resource.name}” exactly.`, "confirmation_required");
        const n = Object.keys(objects(id)).length;
        st().objects[id] = {};
        for (const k of [...blobs.keys()]) if (k.startsWith(`${id}/`)) blobs.delete(k);
        return { deleted: n };
      }),
    erase: (envId, id, confirmName) =>
      call(() => {
        const rec = bucket(envId, id);
        if (!rec.deletedAt) throw fail(409, "Bucket isn't deleted", `${rec.resource.name} is live.`, "Delete it and deploy first; only a deleted bucket can be erased.", "not_deleted");
        if (confirmName !== rec.s3Name) throw fail(422, "Type the bucket's S3 name", `You typed “${confirmName}”.`, `Type “${rec.s3Name}” exactly.`, "confirmation_required");
        const s = st();
        delete s.records[id];
        delete s.objects[id];
        delete s.keys[id];
        for (const k of [...blobs.keys()]) if (k.startsWith(`${id}/`)) blobs.delete(k);
      }),

    snapshots: (envId, volumeId) =>
      call(() => {
        volume(envId, volumeId);
        return [...snaps(volumeId)].sort((a, b) => Date.parse(b.createdAt) - Date.parse(a.createdAt));
      }),
    snapshotCapability: (envId, volumeId) => call(() => capability(volume(envId, volumeId))),
    takeSnapshot: (envId, volumeId, input) =>
      call(() => {
        const v = volume(envId, volumeId);
        const cap = capability(v);
        if (!cap.supported) throw fail(409, "This volume can't take snapshots", cap.reason ?? "", cap.fix ?? "", "snapshots_unsupported");
        if (!server.headResource(volumeId)) throw fail(409, "Not created yet", `${v.name} is only staged.`, "Deploy it first, then take a snapshot.", "not_deployed");
        const name = input.name?.trim() || `${v.name}-${new Date().toISOString().slice(0, 16).replace("T", "-").replace(":", "")}`;
        if (snaps(volumeId).some((x) => x.name === name)) throw fail(409, "That name is taken", `${v.name} already has a snapshot named “${name}”.`, "Pick another name, or leave it empty for a dated one.", "name_taken");
        const s: Snapshot = { id: server.newId("snap"), volumeId, name, reason: input.reason ?? "manual", createdAt: iso(Date.now()), sizeBytes: v.usedBytes ?? 0, exclusiveBytes: 0, createdBy: server.state.user.name };
        snaps(volumeId).push(s);
        return s;
      }),
    deleteSnapshot: (envId, volumeId, snapId) =>
      call(() => {
        volume(envId, volumeId);
        snapOf(volumeId, snapId);
        st().snapshots[volumeId] = snaps(volumeId).filter((x) => x.id !== snapId);
      }),
    restoreSnapshot: async (envId, volumeId, snapId, input) => {
      const { v, s } = await call(() => ({ v: volume(envId, volumeId), s: snapOf(volumeId, snapId) }));
      const owner = server.draftResources(envId).find((r) => r.volumes.some((x) => x.id === volumeId));
      if (input.mode === "replace" && !owner) throw fail(409, "Not attached", `${v.name} isn't attached to a service, so there is nothing to replace.`, "Restore into a new volume instead.", "not_attached");
      const newId = await stageVolume(envId, v, input.name?.trim() || `${v.name}-${s.name}`);
      if (input.mode === "replace" && owner) {
        await api.stageUpdate(envId, owner.id, { volumes: owner.volumes.map((x) => ({ volume: x.id === volumeId ? newId : x.id, mountPath: x.mountPath })) });
        snaps(volumeId).push({ id: server.newId("snap"), volumeId, name: `pre-restore-${new Date().toISOString().slice(0, 10)}`, reason: "pre-restore", createdAt: iso(Date.now()), sizeBytes: v.usedBytes ?? 0, createdBy: "system" });
        save();
      }
      return { volumeId: newId };
    },
    cloneSnapshot: async (envId, volumeId, snapId, input) => {
      const { v, s } = await call(() => ({ v: volume(envId, volumeId), s: snapOf(volumeId, snapId) }));
      return { volumeId: await stageVolume(envId, v, input.name?.trim() || `${v.name}-${s.name}-clone`) };
    },

    volumeOwner: (envId, volumeId) => call(() => ownerOf(envId, volumeId)),
    fixVolumePermissions: async (envId, volumeId, input) => {
      const start = Date.now();
      const { v, o } = await call(() => ({ v: volume(envId, volumeId), o: ownerOf(envId, volumeId) }));
      const owner = input.owner?.trim() || o.owner;
      if (!owner) throw fail(422, "Which user should own the files?", `Kild doesn't know which user ${o.service ?? "the service"} runs as yet.`, "Send the owner as uid:gid, e.g. 1000:1000.", "owner_unknown");
      if (!server.headResource(volumeId)) throw fail(409, "Volume not created yet", `${v.name} is only staged.`, "A new volume gets the right owner on its first deploy. Nothing to fix.", "volume_not_created");
      const files = Math.max(12, Math.round((v.usedBytes ?? 0) / 180_000));
      await new Promise((r) => setTimeout(r, Math.min(2400, 400 + files / 50))); // a walk takes a moment
      return { owner: owner.includes(":") ? owner : `${owner}:${owner}`, files, changed: files, skipped: 0, durationMs: Date.now() - start, serviceId: o.serviceId };
    },
  };
}

/** Content for an object that was never uploaded in this tab: a picture for images, text for text. */
function generated(key: string, o: Obj): Blob {
  const name = key.slice(key.lastIndexOf("/") + 1);
  if (o.contentType.startsWith("image/")) {
    let h = 0;
    for (const c of key) h = (h * 31 + c.charCodeAt(0)) | 0;
    const hue = Math.abs(h) % 360;
    return new Blob(
      [
        `<svg xmlns="http://www.w3.org/2000/svg" width="640" height="420" viewBox="0 0 640 420"><defs><linearGradient id="g" x1="0" y1="0" x2="1" y2="1"><stop offset="0" stop-color="hsl(${hue} 80% 62%)"/><stop offset="1" stop-color="hsl(${(hue + 60) % 360} 70% 38%)"/></linearGradient></defs><rect width="640" height="420" fill="url(#g)"/><text x="32" y="388" font-family="system-ui" font-size="28" fill="white" opacity="0.9">${name.replace(/[<&]/g, "")}</text></svg>`,
      ],
      { type: "image/svg+xml" },
    );
  }
  if (o.contentType.includes("json")) return new Blob([JSON.stringify({ name, generatedBy: "kild mock", size: o.size, nested: { ok: true, items: [1, 2, 3] } }, null, 2)], { type: "application/json" });
  if (o.contentType.startsWith("text/"))
    return new Blob([Array.from({ length: 40 }, (_, i) => `${new Date(Date.parse(o.lastModified) + i * 1000).toISOString()} INFO ${name}: line ${i + 1} of generated demo content`).join("\n")], { type: "text/plain" });
  return new Blob([new Uint8Array(Math.min(o.size, 64 * KB))], { type: o.contentType });
}

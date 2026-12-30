// The file browser's in-browser backend for ?mock=1: one in-memory tree per
// resource, with the server's rules (D26): persistent paths under mounts,
// special files under /proc, exclusive create, chunked upload offsets (409 +
// Upload-Offset), the editor's 412 on a stale save, confirm/recursive deletes.
import { ApiError } from "@/api/api";
import type { FilesApi } from "./api";
import { baseName, clean, parentOf, rwx, type FsError } from "./logic";
import type { FileEntry, FileTarget, Listing, Replica, ReplicasInfo } from "./types";

interface Node {
  dir: boolean;
  data: Blob;
  mode: number;
  modifiedMs: number;
  special?: boolean;
  link?: string;
}

const LIMITS = { maxUploadBytes: 1 << 30, maxEditBytes: 2 << 20, maxPreviewBytes: 20 << 20 };
const trees = new Map<string, Map<string, Node>>();
const delay = (ms = 90) => new Promise((r) => setTimeout(r, ms));

function fail(status: number, code: string, title: string, detail: string, extra: Partial<FsError> = {}): never {
  throw Object.assign(new ApiError(status, title, detail, code), extra);
}

const isVolume = (id: string) => id.startsWith("vol_");
const isDb = (id: string) => /redis|pg|postgres|mysql|mongo/i.test(id);
const asleep = (id: string) => id === "res_api";

function svgDemo() {
  return `<svg xmlns="http://www.w3.org/2000/svg" width="240" height="160"><defs><linearGradient id="g" x1="0" x2="1"><stop offset="0" stop-color="#7c5cff"/><stop offset="1" stop-color="#36c5f0"/></linearGradient></defs><rect width="240" height="160" rx="24" fill="url(#g)"/><text x="120" y="92" font-family="system-ui" font-size="28" fill="white" text-anchor="middle">kild</text></svg>`;
}

function seed(id: string): Map<string, Node> {
  const now = Date.now();
  const t = new Map<string, Node>();
  const dir = (p: string, ago = 3_600_000, mode = 0o755) => t.set(p, { dir: true, data: new Blob([]), mode, modifiedMs: now - ago });
  const file = (p: string, text: string, ago = 600_000, mode = 0o644) => t.set(p, { dir: false, data: new Blob([text]), mode, modifiedMs: now - ago });
  dir("/");
  if (isVolume(id)) {
    if (isDb(id)) {
      file("/dump.rdb", "REDIS0011…binary…", 120_000, 0o600);
      file("/appendonly.aof", "*2\r\n$6\r\nSELECT\r\n$1\r\n0\r\n", 30_000, 0o600);
      dir("/base");
      file("/base/PG_VERSION", "17\n");
    } else {
      dir("/uploads");
      file("/uploads/logo.svg", svgDemo(), 86_400_000);
      file("/uploads/report-2026-11.csv", "month,visits\n2026-10,1200\n2026-11,1844\n");
      file("/.keep", "");
    }
    return t;
  }
  for (const d of ["/app", "/app/src", "/app/public", "/etc", "/etc/nginx", "/tmp", "/proc", "/proc/1", "/var", "/var/log"]) dir(d);
  dir("/app/data", 60_000);
  file("/app/package.json", JSON.stringify({ name: "web-app", version: "1.4.2", scripts: { start: "node server.js" } }, null, 2) + "\n");
  file("/app/server.js", 'import http from "node:http";\n\nconst port = process.env.PORT ?? 3000;\nhttp\n  .createServer((req, res) => res.end("hello from kild\\n"))\n  .listen(port, () => console.log(`listening on ${port}`));\n');
  file("/app/.env.example", "PORT=3000\nDATABASE_URL=\n");
  file("/app/src/index.ts", 'export const greet = (name: string) => `hi ${name}`;\n');
  file("/app/public/logo.svg", svgDemo(), 3 * 86_400_000);
  file("/app/data/sessions.json", '{\n  "active": 3\n}\n', 20_000);
  file("/etc/nginx/nginx.conf", "worker_processes auto;\nevents { worker_connections 1024; }\nhttp {\n  server { listen 80; location / { proxy_pass http://127.0.0.1:3000; } }\n}\n");
  file("/etc/hostname", `${id}\n`);
  file("/var/log/app.log", Array.from({ length: 40 }, (_, i) => `2026-12-13T10:${String(i).padStart(2, "0")}:00Z info request served in ${(i * 7) % 90}ms`).join("\n") + "\n", 5_000);
  file("/tmp/cache.bin", "x".repeat(4096), 900_000);
  t.set("/proc/1/mem", { dir: false, data: new Blob([]), mode: 0o600, modifiedMs: now, special: true });
  t.set("/app/current", { dir: false, data: new Blob([]), mode: 0o777, modifiedMs: now - 7_200_000, link: "/app/server.js" });
  return t;
}

const tree = (id: string) => {
  let t = trees.get(id);
  if (!t) trees.set(id, (t = seed(id)));
  return t;
};

function mountsOf(id: string): FileTarget["mounts"] {
  if (isVolume(id)) return [];
  return [
    { path: "/app/data", kind: "volume", name: `${id}-data`, volumeId: `vol_${id}` },
    { path: "/etc/nginx/nginx.conf", kind: "file", name: "nginx.conf" },
  ];
}

function replicasOf(id: string): Replica[] {
  return isVolume(id) ? [] : [0, 1].map((index) => ({ index, handle: `${id}-${index}`, startedMs: Date.now() - (index + 1) * 3_600_000, healthy: true }));
}

function target(id: string, replica?: number): FileTarget {
  const vol = isVolume(id);
  return {
    kind: vol ? "volume" : "service",
    resourceId: id,
    name: id.replace(/^(res|vol)_/, ""),
    replica: vol ? undefined : (replica ?? 0),
    replicas: vol ? undefined : replicasOf(id),
    mounts: mountsOf(id),
    database: isDb(id),
    ephemeral: !vol,
    readOnly: false,
    ...LIMITS,
  };
}

function entry(id: string, p: string, n: Node): FileEntry {
  const mounts = mountsOf(id) ?? [];
  const m = mounts.find((x) => x.path === p);
  const persistent = isVolume(id) || !!m || mounts.some((x) => x.kind === "volume" && p.startsWith(`${x.path}/`));
  return {
    name: baseName(p),
    path: p,
    size: n.dir ? 4096 : n.data.size,
    mode: n.mode,
    modeText: `${n.dir ? "d" : n.link ? "l" : n.special ? "c" : "-"}${rwx(n.mode)}`,
    modifiedMs: n.modifiedMs,
    uid: 1000,
    gid: 1000,
    isDir: n.dir,
    isLink: !!n.link,
    linkTarget: n.link,
    special: !!n.special || p.startsWith("/proc/"),
    persistent,
    mount: m?.kind,
  };
}

function guard(id: string) {
  if (asleep(id)) fail(409, "sleeping", "API is asleep", "It scaled to zero after 15 minutes without traffic, so there's no running replica to browse. Send it a request or press Wake in its panel, then try again.");
}

function get(id: string, p: string): Node {
  const n = tree(id).get(clean(p));
  if (!n) fail(404, "not_found", "No such file or folder", `${clean(p)} doesn't exist (anymore). Refresh the folder to see what's there now.`);
  return n;
}

function needParent(id: string, p: string) {
  const parent = tree(id).get(parentOf(p));
  if (!parent?.dir) fail(404, "not_found", "Parent folder missing", `${parentOf(p)} doesn't exist. Create it first, or pass parents: true.`);
}

const children = (id: string, dir: string) => [...tree(id).keys()].filter((k) => k !== "/" && parentOf(k) === dir);

export function mockFiles(): FilesApi {
  return {
    async list(id, path, replica): Promise<Listing> {
      await delay();
      guard(id);
      const dir = clean(path);
      const n = get(id, dir);
      if (!n.dir) fail(400, "not_a_folder", "Not a folder", `${dir} is a file. Open it instead of listing it.`);
      return { path: dir, entries: children(id, dir).map((p) => entry(id, p, tree(id).get(p)!)), truncated: false, target: target(id, replica) };
    },
    async stat(id, path) {
      await delay(40);
      return entry(id, clean(path), get(id, path));
    },
    async mkdir(id, path, parents) {
      await delay();
      const p = clean(path);
      const t = tree(id);
      if (t.has(p)) {
        if (parents && t.get(p)!.dir) return entry(id, p, t.get(p)!);
        fail(409, "exists", "Already exists", `${p} already exists. Pick another name.`);
      }
      if (parents) {
        let acc = "";
        for (const part of p.split("/").filter(Boolean)) {
          acc += `/${part}`;
          if (!t.has(acc)) t.set(acc, { dir: true, data: new Blob([]), mode: 0o755, modifiedMs: Date.now() });
        }
      } else {
        needParent(id, p);
        t.set(p, { dir: true, data: new Blob([]), mode: 0o755, modifiedMs: Date.now() });
      }
      return entry(id, p, t.get(p)!);
    },
    async rename(id, from, to, overwrite) {
      await delay();
      const a = clean(from);
      const b = clean(to);
      const t = tree(id);
      get(id, a);
      if (b === a) return entry(id, a, t.get(a)!);
      if (b.startsWith(`${a}/`)) fail(400, "invalid", "Can't move a folder into itself", `${b} is inside ${a}. Pick a destination outside it.`);
      if (t.has(b) && !overwrite) fail(409, "exists", "Something is already there", `${b} exists. Rename again and choose Replace to overwrite it.`);
      needParent(id, b);
      for (const k of [...t.keys()]) {
        if (k === a || k.startsWith(`${a}/`)) {
          const n = t.get(k)!;
          t.delete(k);
          t.set(b + k.slice(a.length), n);
        }
      }
      return entry(id, b, t.get(b)!);
    },
    async chmod(id, path, mode) {
      await delay();
      const n = get(id, path);
      n.mode = mode;
      n.modifiedMs = Date.now();
      return entry(id, clean(path), n);
    },
    async remove(id, path, recursive) {
      await delay();
      const p = clean(path);
      if (p === "/") fail(400, "invalid", "Can't delete the root", "Delete what's inside instead.");
      const n = get(id, p);
      const t = tree(id);
      if (n.dir && children(id, p).length && !recursive) fail(409, "not_empty", "The folder isn't empty", `${p} has files in it. Delete it with everything inside (recursive=true).`);
      for (const k of [...t.keys()]) if (k === p || k.startsWith(`${p}/`)) t.delete(k);
    },
    async replicas(id): Promise<ReplicasInfo> {
      await delay(60);
      if (asleep(id)) return { replicas: [], shell: false, files: false, portForward: false, filesReason: "API is asleep (scaled to zero after 15 minutes without traffic). Start it from its panel, or send it a request, to browse its files." };
      return { replicas: replicasOf(id), shell: true, files: true, portForward: true };
    },
    async readText(id, path) {
      await delay();
      const n = get(id, path);
      return { text: await n.data.text(), modifiedMs: n.modifiedMs };
    },
    async inlineUrl(id, path) {
      const n = get(id, path);
      const type = /\.svg$/i.test(path) ? "image/svg+xml" : "";
      return URL.createObjectURL(type ? new Blob([n.data], { type }) : n.data);
    },
    async download(id, path) {
      const n = get(id, path);
      const a = document.createElement("a");
      a.href = URL.createObjectURL(n.dir ? new Blob([`mock archive of ${path}`], { type: "application/gzip" }) : n.data);
      a.download = n.dir ? `${baseName(path)}.tar.gz` : baseName(path);
      document.body.append(a);
      a.click();
      a.remove();
    },
    async put(id, path, body, o = {}) {
      await delay(60 + Math.min(400, body.size / 50_000));
      if (o.signal?.aborted) throw new DOMException("Aborted", "AbortError");
      const p = clean(path);
      const t = tree(id);
      const cur = t.get(p);
      const offset = o.offset ?? 0;
      if (offset + body.size > LIMITS.maxUploadBytes) fail(413, "too_large", "File too large", "files.max_upload_bytes is lower than this file. An admin can raise it in Settings → Config.");
      if (offset > 0) {
        if (!cur) fail(409, "offset_mismatch", "Upload has to start over", "The partial file is gone. Upload it again from the start.", { uploadOffset: 0 });
        if (cur.data.size !== offset) fail(409, "offset_mismatch", "Resume from another offset", `The file has ${cur.data.size} bytes, not ${offset}.`, { uploadOffset: cur.data.size });
      }
      if (cur && o.expectModifiedMs && cur.modifiedMs !== o.expectModifiedMs)
        fail(412, "changed", "The file changed since you opened it", "Something else wrote it after you loaded it. Reload it to see the new content (your edits stay in the editor), or save again to overwrite.", { modifiedMs: cur.modifiedMs });
      if (cur && offset === 0 && !o.overwrite && !o.expectModifiedMs) fail(409, "exists", "File already exists", `${p} exists. Upload again with overwrite=true to replace it.`);
      if (cur?.dir) fail(409, "exists", "A folder is in the way", `${p} is a folder. Pick another name.`);
      needParent(id, p);
      const data = offset > 0 && cur ? new Blob([cur.data, body]) : body;
      const n: Node = { dir: false, data, mode: cur?.mode ?? 0o644, modifiedMs: Math.max(Date.now(), (cur?.modifiedMs ?? 0) + 1) };
      t.set(p, n);
      return entry(id, p, n);
    },
  };
}

/** Tests: forget every tree. */
export const resetMockFiles = () => trees.clear();

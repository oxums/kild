// Pure helpers (tested in logic.test.ts with `bun test`).
import type { FnFile, Invocation, Spec } from "./api";

/** A kildfn: URI path as a function file path: "/lib/a.ts" → "lib/a.ts", "/" → "". */
export const relPath = (p: string) => p.replace(/^\/+/, "").replace(/\/+$/, "");

export type Kind = "file" | "dir";

/** What is at path p: a file, a directory (a prefix of some file, or created empty), or nothing. */
export function kindOf(files: FnFile[], dirs: Set<string>, p: string): Kind | undefined {
  if (p === "") return "dir";
  if (files.some((f) => f.path === p)) return "file";
  if (dirs.has(p) || files.some((f) => f.path.startsWith(p + "/"))) return "dir";
  return undefined;
}

/** The direct children of directory dir, sorted: directories first, then files. */
export function childrenOf(files: FnFile[], dirs: Set<string>, dir: string): [string, Kind][] {
  const pre = dir ? dir + "/" : "";
  const out = new Map<string, Kind>();
  const add = (p: string, leafKind: Kind) => {
    if (!p.startsWith(pre)) return;
    const rest = p.slice(pre.length);
    if (!rest) return;
    const slash = rest.indexOf("/");
    if (slash < 0) out.set(rest, out.get(rest) === "dir" ? "dir" : leafKind);
    else out.set(rest.slice(0, slash), "dir");
  };
  for (const f of files) add(f.path, "file");
  for (const d of dirs) add(d, "dir");
  return [...out].sort((a, b) => (a[1] === b[1] ? a[0].localeCompare(b[0]) : a[1] === "dir" ? -1 : 1));
}

/** Paths of the files in dir and below. */
export const filesUnder = (files: FnFile[], dir: string) => files.filter((f) => f.path === dir || f.path.startsWith(dir + "/")).map((f) => f.path);

export const isBinary = (f: FnFile) => f.encoding === "base64";

/** A file's bytes (base64 decoded for a binary file). */
export function fileBytes(f: FnFile): Uint8Array {
  if (!isBinary(f)) return new TextEncoder().encode(f.content);
  return Uint8Array.from(atob(f.content), (c) => c.charCodeAt(0));
}

/** A file holding b: text when it is UTF-8 without NUL bytes, else base64 (as the server's functions.FileOf). */
export function fileOf(path: string, b: Uint8Array): FnFile {
  try {
    const t = new TextDecoder("utf-8", { fatal: true, ignoreBOM: true }).decode(b);
    if (!t.includes("\0")) return { path, content: t };
  } catch {
    // not UTF-8: binary
  }
  let s = "";
  for (let i = 0; i < b.length; i += 0x8000) s += String.fromCharCode(...b.subarray(i, i + 0x8000));
  return { path, content: btoa(s), encoding: "base64" };
}

/** How the files changed from a to b. */
export function diffFiles(a: FnFile[], b: FnFile[]) {
  const key = (f: FnFile) => (isBinary(f) ? "b64:" : "txt:") + f.content;
  const ma = new Map(a.map((f) => [f.path, key(f)]));
  const mb = new Map(b.map((f) => [f.path, key(f)]));
  const created: string[] = [];
  const changed: string[] = [];
  const deleted: string[] = [];
  for (const [p, c] of mb) {
    if (!ma.has(p)) created.push(p);
    else if (ma.get(p) !== c) changed.push(p);
  }
  for (const p of ma.keys()) if (!mb.has(p)) deleted.push(p);
  return { created, changed, deleted, any: created.length + changed.length + deleted.length > 0 };
}

/** An invocation of the working copy (a development test), not of the deployed version. */
export const isDev = (inv: Invocation) => inv.trigger === "test" && (inv.detail ?? "").startsWith("development version");

/** Newest first, no duplicates, at most limit. */
export function prepend(list: Invocation[], inv: Invocation, limit: number): Invocation[] {
  return [inv, ...list.filter((x) => x.id !== inv.id)].slice(0, limit);
}

/** The deploy confirmation's detail: what changes. */
export function deploySummary(d: ReturnType<typeof diffFiles>): string {
  const parts: string[] = [];
  if (d.changed.length) parts.push(`changed: ${d.changed.join(", ")}`);
  if (d.created.length) parts.push(`added: ${d.created.join(", ")}`);
  if (d.deleted.length) parts.push(`removed: ${d.deleted.join(", ")}`);
  return parts.length ? parts.join("\n") : "No file changes (triggers or limits only).";
}

/** Parses the queue test box: a JSON array of messages, or one JSON value, or plain lines. */
export function parseMessages(text: string): unknown[] {
  const t = text.trim();
  if (!t) return [];
  try {
    const v = JSON.parse(t);
    return Array.isArray(v) ? v : [v];
  } catch {
    return t.split("\n").filter((l) => l.trim() !== "");
  }
}

/** Runs async jobs one after another (a failed job does not stop the next): saves never race on baseVersion. */
export function serial() {
  let tail: Promise<unknown> = Promise.resolve();
  return <T>(job: () => Promise<T>): Promise<T> => {
    const p = tail.then(job);
    tail = p.catch(() => undefined);
    return p;
  };
}

/** "3s ago", "5m ago", "2h ago", or the date. */
export function ago(iso: string, now = Date.now()): string {
  const s = Math.max(0, Math.round((now - Date.parse(iso)) / 1000));
  if (s < 60) return `${s}s ago`;
  if (s < 3600) return `${Math.floor(s / 60)}m ago`;
  if (s < 86400) return `${Math.floor(s / 3600)}h ago`;
  return new Date(iso).toLocaleDateString();
}

/** A runner diagnostic ("index.ts: msg", "index.ts:3:5: msg", "msg") split into file, line and text. */
export function parseDiag(msg: string): { path?: string; line?: number; col?: number; text: string } {
  const m = /^([\w./@-]+\.\w+)(?::(\d+))?(?::(\d+))?:\s*(.*)$/s.exec(msg);
  if (!m) return { text: msg };
  return { path: m[1], line: m[2] ? Number(m[2]) : undefined, col: m[3] ? Number(m[3]) : undefined, text: m[4] || msg };
}

// ---- .kild/function.json: triggers and limits as a file (D122) ----
// .kild/ also holds kild.d.ts (D130): a real, read-only file of the function,
// the types of the global kild API that editors read.

/** The virtual settings file: the working copy's triggers and limits as JSON, validated by schemas/function-settings.json. */
export const SETTINGS = ".kild/function.json";
export const SETTINGS_DIR = ".kild";
export const TYPES = ".kild/kild.d.ts";
const KEYS = ["http", "schedules", "queues", "limits", "permissions", "telemetry"] as const;

/** The settings file's text for spec (stable key order, so diffs stay small). */
export function settingsText(spec: Spec, schema?: string): string {
  const o: Record<string, unknown> = {};
  if (schema) o.$schema = schema;
  o.http = spec.http ?? { public: false };
  o.schedules = spec.schedules ?? [];
  o.queues = spec.queues ?? [];
  o.limits = spec.limits ?? {};
  o.permissions = spec.permissions ?? {};
  o.telemetry = spec.telemetry ?? {};
  return JSON.stringify(o, null, 2) + "\n";
}

/** spec with the triggers and limits of a saved settings file; throws what is wrong and how to fix it. */
export function applySettings(spec: Spec, text: string): Spec {
  let o: unknown;
  try {
    o = JSON.parse(text);
  } catch (e) {
    throw new Error(`${SETTINGS} is not valid JSON (${e instanceof Error ? e.message : String(e)}): fix it and save again (comments are not allowed).`);
  }
  if (!o || typeof o !== "object" || Array.isArray(o)) throw new Error(`${SETTINGS} must be one JSON object with ${KEYS.join(", ")}.`);
  const rec = o as Record<string, unknown>;
  const extra = Object.keys(rec).filter((k) => k !== "$schema" && !(KEYS as readonly string[]).includes(k));
  if (extra.length) throw new Error(`${SETTINGS} has ${extra.map((k) => `"${k}"`).join(", ")}, which Kild does not know: it holds only ${KEYS.join(", ")}. Code goes in the other files.`);
  const want = { http: "object", schedules: "array", queues: "array", limits: "object", permissions: "object", telemetry: "object" } as const;
  for (const k of KEYS) {
    const v = rec[k];
    if (v === undefined || v === null) continue;
    const isArr = Array.isArray(v);
    if ((want[k] === "array") !== isArr || typeof v !== "object") throw new Error(`"${k}" in ${SETTINGS} must be ${want[k] === "array" ? "a list ([…])" : "an object ({…})"}.`);
  }
  const out: Spec = { ...spec };
  for (const k of KEYS) {
    if (rec[k] === undefined || rec[k] === null) delete out[k];
    else out[k] = rec[k];
  }
  return out;
}

/** A spec's files plus its settings file, as the editor shows them. */
export const withSettings = (spec: Spec | undefined, schema?: string): FnFile[] => (spec ? [...(spec.files ?? []), { path: SETTINGS, content: settingsText(spec, schema) }] : []);

/** How to reach Kild on localhost, where webviews get an isolated origin (D144): an ssh port forward. */
export function tunnelHint(server: string): { command: string; open: string } {
  const u = new URL(server);
  const port = u.port || "<Kild's port>";
  const local = u.port && +u.port >= 1024 ? u.port : "8080"; // a port anyone may listen on
  return { command: `ssh -L ${local}:localhost:${port} you@${u.hostname}`, open: `http://localhost:${local}` };
}

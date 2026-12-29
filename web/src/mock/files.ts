// File mounts in the mock backend (D24, D46), like core/api/ops_files.go: a
// service stores its mounts under `fileMounts` (staged at path "files"), the
// view joins them into FileViews, shared files live per environment. Secret
// content is stored as a mock "ciphertext" so diffs never show it.
import { ApiError } from "@/api/api";
import type { FileMountInput, FileView, Resource, SharedFileInput, SharedFileView, Variable } from "@/api/types";
import { textDigest } from "@/panel/files/logic";
import type { MockState } from "./data";

/** A stored mount (core/domain FileMount). */
export interface MockMount {
  id: string;
  path: string;
  content?: string;
  encoding?: "" | "base64";
  sealed?: boolean;
  variable?: string;
  shared?: string;
  template?: boolean;
  /** Octal string, e.g. "0444". */
  mode?: string;
}

/** A stored shared file (core/domain SharedFile). */
export interface MockShared {
  content: string;
  encoding?: "" | "base64";
  sealed?: boolean;
  template?: boolean;
}

/** limits.service.files and limits.file.max_bytes at their defaults (the mock reads no instance config). */
export const FILE_LIMIT = 64;
export const FILE_MAX_BYTES = 1 << 20;
/** ui.files.inline_max_bytes at its default. */

const SEALED = "kild:sealed:v1:";
const toB64 = (s: string) => {
  let bin = "";
  for (const b of new TextEncoder().encode(s)) bin += String.fromCharCode(b);
  return btoa(bin);
};
const fromB64 = (s: string) => new TextDecoder().decode(Uint8Array.from(atob(s), (c) => c.charCodeAt(0)));
const seal = (s: string) => SEALED + toB64(s);
const unseal = (s: string) => (s.startsWith(SEALED) ? fromB64(s.slice(SEALED.length)) : s);

export const mountsOf = (r: Resource): MockMount[] => (r as Resource & { fileMounts?: MockMount[] }).fileMounts ?? [];
export function setMounts(r: Resource, m: MockMount[] | undefined) {
  (r as Resource & { fileMounts?: MockMount[] }).fileMounts = m;
}

/** The environment's shared files; env_prod starts with a CA bundle so the demo has one. */
export function sharedOf(state: MockState, envId: string): Record<string, MockShared> {
  state.sharedFiles ??= { env_prod: { "ca-bundle.pem": { content: "-----BEGIN CERTIFICATE-----\nMIIBszCCAVmgAwIBAgIUdemo…\n-----END CERTIFICATE-----\n", template: false } } };
  return (state.sharedFiles[envId] ??= {});
}

/** Demo mounts for a fresh mock: redis.conf on Redis, templated from its variables. */
export function seedFiles(resources: Record<string, Resource[]>) {
  const redis = resources.env_prod?.find((r) => r.id === "res_redis");
  if (redis)
    setMounts(redis, [
      { id: "file_redisconf", path: "/usr/local/etc/redis/redis.conf", content: "# Mounted by Kild (D24)\nmaxmemory 256mb\nmaxmemory-policy allkeys-lru\nrequirepass ${{ REDIS_PASSWORD }}\n" },
      { id: "file_redisca", path: "/etc/ssl/certs/ca-bundle.pem", shared: "ca-bundle.pem" },
    ]);
}

const byteLen = (content: string, enc?: string) => (enc === "base64" ? Math.floor((content.length * 3) / 4) - (content.endsWith("==") ? 2 : content.endsWith("=") ? 1 : 0) : new TextEncoder().encode(content).length);

function checkContent(where: string, content: string, enc?: string) {
  if (enc === "base64") {
    try {
      atob(content);
    } catch {
      throw new ApiError(422, "Invalid upload", `${where}: the uploaded content is not valid base64.`);
    }
  }
  const n = byteLen(content, enc);
  if (n > FILE_MAX_BYTES) throw new ApiError(413, "File too large", `${where} is ${n} bytes; files can be at most ${FILE_MAX_BYTES} bytes (limits.file.max_bytes).`, "file_too_large");
}

const cleanPath = (p: string) => {
  const out: string[] = [];
  for (const seg of p.split("/")) if (seg && seg !== ".") out.push(seg);
  return `/${out.join("/")}`;
};

/** Like core/api prepareFiles: validates a service's new file list against the draft and stores it. */
export function checkFiles(state: MockState, envId: string, target: Resource, inputs: FileMountInput[], volumePaths: string[], newId: () => string): MockMount[] {
  if (target.kind === "volume" || target.kind === "bucket") throw new ApiError(422, "Files can't be mounted here", `A ${target.kind} has no process to mount files into.`, "files_unsupported");
  if (target.kind === "vm" && inputs.length) throw new ApiError(422, "Files can't be mounted into a machine", "Write them with cloud-init, or copy them over SSH.", "vm_files");
  if (inputs.length > FILE_LIMIT) throw new ApiError(422, "Too many files", `A service can mount ${FILE_LIMIT} files (limits.service.files).`, "file_limit");
  const old = new Map(mountsOf(target).map((f) => [f.id, f]));
  const shared = sharedOf(state, envId);
  const paths = new Set<string>();
  return inputs.map((inp) => {
    const raw = inp.path.trim();
    if (!raw.startsWith("/")) throw new ApiError(422, "Invalid path", `file path “${inp.path}” must be absolute (start with /)`);
    if (raw.split("/").includes("..")) throw new ApiError(422, "Invalid path", `file path “${inp.path}” can't contain “..”; write the path it leads to`);
    if (raw.endsWith("/")) throw new ApiError(422, "Invalid path", `file path “${inp.path}” ends with /: give the file's name too, e.g. ${raw}nginx.conf`);
    const p = cleanPath(raw);
    if (p === "/" || /^\/(proc|sys|dev)(\/|$)/.test(p)) throw new ApiError(422, "Invalid path", `${p} belongs to the runtime; mount the file somewhere else (not /, /proc, /sys or /dev)`);
    if (paths.has(p)) throw new ApiError(409, "Path taken", `Two files are mounted at ${p} in this service.`, "mount_path_taken");
    paths.add(p);
    const vol = volumePaths.find((m) => p === m || p.startsWith(`${m}/`));
    if (vol) throw new ApiError(409, "Inside a volume", `${p} is inside the volume mounted at ${vol}. Write the file into the volume instead, or mount it elsewhere.`, "file_in_volume");
    if (inp.mode && !/^0?[0-7]{3,4}$/.test(inp.mode)) throw new ApiError(422, "Invalid mode", `mode “${inp.mode}” must be octal permission bits such as 0444 or 0640`);
    const prev = inp.id ? old.get(inp.id) : undefined;
    if (inp.id && !prev) throw new ApiError(404, "Not found", `file ${inp.id}: not found (it is not mounted in this service; leave id empty to add a file)`, "not_found");
    const keep = !!prev && !inp.variable && !inp.shared && !prev.variable && !prev.shared && inp.content === undefined;
    const sources = [inp.content !== undefined || keep, !!inp.variable, !!inp.shared].filter(Boolean).length;
    if (sources !== 1) throw new ApiError(422, "Pick one source", `${p} needs exactly one source: content (typed or uploaded), a variable, or a shared file`);
    const m: MockMount = { id: prev?.id ?? newId(), path: p, ...(inp.mode && { mode: inp.mode.padStart(4, "0") }), ...(inp.template !== undefined && { template: inp.template }) };
    if (inp.variable) m.variable = inp.variable;
    else if (inp.shared) {
      if (!shared[inp.shared]) throw new ApiError(404, "Not found", `shared file “${inp.shared}”: not found; create it first (change op files)`, "not_found");
      m.shared = inp.shared;
    } else if (inp.content !== undefined) {
      checkContent(p, inp.content, inp.encoding);
      Object.assign(m, { content: inp.sealed ? seal(inp.content) : inp.content, encoding: inp.encoding ?? "", sealed: !!inp.sealed });
    } else {
      if (!!prev!.sealed !== !!inp.sealed) throw new ApiError(422, "Content needed", `${p}: to change whether the file is secret, type or upload its content again`);
      Object.assign(m, { content: prev!.content, encoding: prev!.encoding, sealed: prev!.sealed });
    }
    return m;
  });
}

/** Like core/api sharedFilesPatches: applies shared file edits; returns the names removed (the caller unmounts them). */
export function applyShared(state: MockState, envId: string, input: Record<string, SharedFileInput | null>): string[] {
  const entries = Object.entries(input);
  if (!entries.length) throw new ApiError(422, "Nothing to change", "files needs at least one shared file.");
  const shared = sharedOf(state, envId);
  const removed: string[] = [];
  for (const [name, v] of entries) {
    if (!/^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$/.test(name)) throw new ApiError(422, "Invalid name", `shared file name “${name}”: use letters, digits, '.', '_' and '-' (up to 100), e.g. nginx.conf`);
    const prev = shared[name];
    if (v === null) {
      if (!prev) throw new ApiError(404, "Not found", `shared file “${name}”: not found`, "not_found");
      removed.push(name);
      continue;
    }
    if (v.content !== undefined) {
      checkContent(name, v.content, v.encoding);
      shared[name] = { content: v.sealed ? seal(v.content) : v.content, encoding: v.encoding ?? "", sealed: !!v.sealed, ...(v.template !== undefined && { template: v.template }) };
    } else if (prev && !!prev.sealed === !!v.sealed) shared[name] = { ...prev, ...(v.template !== undefined && { template: v.template }) };
    else if (prev) throw new ApiError(422, "Content needed", `${name}: to change whether the file is secret, type or upload its content again`);
    else throw new ApiError(422, "Content needed", `new shared file ${name} needs content`);
  }
  for (const name of removed) delete shared[name];
  return removed;
}

function viewOf(m: MockMount, shared: Record<string, MockShared>): FileView {
  const sf = m.shared ? shared[m.shared] : undefined;
  const content = sf ? sf.content : (m.content ?? "");
  const enc = sf ? sf.encoding : m.encoding;
  const sealed = !!(sf ? sf.sealed : m.sealed);
  const tmpl = sf ? sf.template : m.template;
  const binary = enc === "base64";
  const source = m.variable ? "variable" : m.shared ? "shared" : binary ? "upload" : "text";
  const v: FileView = {
    id: m.id,
    path: m.path,
    name: m.path.split("/").pop() || m.path,
    source,
    template: !binary && !m.variable && tmpl !== false,
    sealed,
    binary,
    mode: m.mode ?? "0444",
    sizeBytes: m.variable || sealed ? 0 : byteLen(content, enc),
  };
  if (m.variable) v.variable = m.variable;
  if (m.shared) v.shared = m.shared;
  if (!m.variable && !sealed && !binary) v.digest = textDigest(content); // no content, as the server answers the dashboard (contents=false)
  return v;
}

/** Joins each resource's stored mounts into the FileViews the canvas shows; the stored list stays readable but is never sent. */
export function joinFiles(list: Resource[], shared: Record<string, MockShared>) {
  for (const r of list) {
    const mounts = mountsOf(r);
    Object.defineProperty(r, "fileMounts", { value: mounts, enumerable: false, writable: true, configurable: true });
    r.files = mounts.map((m) => viewOf(m, shared));
  }
}

export function sharedViews(list: Resource[], shared: Record<string, MockShared>): SharedFileView[] {
  return Object.keys(shared)
    .sort()
    .map((name) => {
      const sf = shared[name]!;
      const binary = sf.encoding === "base64";
      const v: SharedFileView = {
        name,
        template: !binary && sf.template !== false,
        sealed: !!sf.sealed,
        binary,
        sizeBytes: sf.sealed ? 0 : byteLen(sf.content, sf.encoding),
        mountedBy: list.filter((r) => mountsOf(r).some((m) => m.shared === name)).map((r) => r.id).sort(),
      };
      if (!sf.sealed && !binary) v.digest = textDigest(sf.content);
      return v;
    });
}

/** What the content endpoint returns: text, or base64 for uploads. */
export function contentOf(
  m: MockMount,
  shared: Record<string, MockShared>,
  o: { rendered: boolean; vars: (service?: string) => Variable[] | undefined },
): { data: string; base64: boolean } {
  if (m.variable) {
    const v = o.vars()?.find((x) => x.name === m.variable);
    if (!v) throw new ApiError(422, "Unknown variable", `${m.path} takes its content from ${m.variable}, which the service doesn't have. Add the variable, or pick another source.`);
    return { data: v.sealed ? `•••••• (secret: the value of ${m.variable})` : (v.value ?? ""), base64: false };
  }
  const sf = m.shared ? shared[m.shared] : undefined;
  if (m.shared && !sf) throw new ApiError(404, "Not found", `shared file “${m.shared}”: not found`, "not_found");
  const enc = sf ? sf.encoding : m.encoding;
  let text = unseal(sf ? sf.content : (m.content ?? ""));
  if (enc === "base64") return { data: text, base64: true };
  const tmpl = sf ? sf.template : m.template;
  if (o.rendered && tmpl !== false)
    text = text.replace(/\$\{\{\s*(?:([^.}\s]+)\.)?([A-Za-z_][A-Za-z0-9_]*)\s*\}\}/g, (all, ns: string | undefined, key: string) => {
      const v = o.vars(ns)?.find((x) => x.name === key);
      return v ? (v.sealed ? "••••••" : (v.value ?? "")) : all;
    });
  return { data: text, base64: false };
}

// Pure rules for file mounts (D24), mirroring core/api/ops_files.go so the UI
// says what is wrong before the server would: path rules, shared file names,
// modes, how an existing file is sent back unchanged, upload decoding, and the
// two-step "detach keeps the content as a shared file" change.
import type { FileMountInput, FileView, SharedFileInput, SharedFileView } from "@/api/types";
import { sha256Hex } from "@/lib/sha256";

/** limits.service.files and limits.file.max_bytes at the server's defaults, for servers that don't send them with the view. */
export const DEFAULT_FILE_LIMIT = 64;
export const DEFAULT_FILE_MAX_BYTES = 1 << 20;

/** path.Clean for an absolute file path: no empty or "." segments. ("..": refused before this runs.) */
export function cleanFilePath(p: string): string {
  const segs = p.trim().split("/").filter((s) => s && s !== ".");
  return `/${segs.join("/")}`;
}

/** Why a file path can't be used in a service, or undefined. `taken`: its other files' paths; `volumes`: its volume mount paths. */
export function filePathError(path: string, o: { taken: readonly string[]; volumes: readonly string[]; service: string }): string | undefined {
  const raw = path.trim();
  if (!raw) return "Give the file a path, e.g. /etc/nginx/nginx.conf";
  if (!raw.startsWith("/")) return "Start the path with /, e.g. /etc/nginx/nginx.conf";
  if (raw.split("/").includes("..")) return "Use a path without “..”: write the path it leads to";
  if (raw.endsWith("/")) return `Give the file's name too, e.g. ${raw}nginx.conf`;
  const p = cleanFilePath(raw);
  if (p === "/" || /^\/(proc|sys|dev)(\/|$)/.test(p)) return `${p} belongs to the runtime: mount the file somewhere else (not /, /proc, /sys or /dev)`;
  if (o.taken.includes(p)) return `${o.service} already mounts a file at ${p}`;
  const vol = o.volumes.find((m) => p === m || p.startsWith(`${m}/`));
  if (vol) return `${p} is inside the volume mounted at ${vol}: write the file into the volume, or mount it elsewhere`;
}

const SHARED_NAME = /^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$/;

/** Why a shared file name can't be used, or undefined. */
export function sharedNameError(name: string, taken: readonly string[]): string | undefined {
  if (!name) return "Name it, e.g. nginx.conf";
  if (!SHARED_NAME.test(name)) return "Use letters, digits, “.”, “_” and “-” (up to 100), starting with a letter or digit";
  if (taken.includes(name)) return `A shared file named ${name} exists already`;
}

/** A valid, unused shared file name from a file name: nginx.conf, nginx-2.conf, … */
export function sharedNameFor(base: string, taken: readonly string[]): string {
  let n = base.replace(/[^A-Za-z0-9._-]/g, "-").replace(/^[^A-Za-z0-9]+/, "").slice(0, 90) || "file";
  if (!taken.includes(n)) return n;
  const dot = n.lastIndexOf(".");
  const [stem, ext] = dot > 0 ? [n.slice(0, dot), n.slice(dot)] : [n, ""];
  for (let i = 2; ; i++) if (!taken.includes((n = `${stem}-${i}${ext}`))) return n;
}

/** Why a mode can't be used, or undefined (octal permission bits, as the server's pattern ^0?[0-7]{3,4}$). */
export function modeError(mode: string): string | undefined {
  if (!/^0?[0-7]{3,4}$/.test(mode.trim()) || parseInt(mode, 8) > 0o7777) return "Octal permission bits, e.g. 0444 (read-only) or 0640";
}

/** "644" → "0644". */
export const cleanMode = (mode: string) => mode.trim().padStart(4, "0").slice(-4);

/** How an existing file is sent back unchanged in a files patch: its id and source, content omitted (the server keeps it). */
export function keepInput(f: FileView): FileMountInput {
  const base: FileMountInput = { id: f.id, path: f.path, mode: f.mode, ...reloadInput(f) };
  if (f.source === "variable") return { ...base, variable: f.variable };
  if (f.source === "shared") return { ...base, shared: f.shared };
  return { ...base, sealed: f.sealed, ...(f.source === "text" && { template: f.template }) };
}

/** The live-reload fields to send back (P2b): omitted when the file just redeploys. */
export const reloadInput = (f: Pick<FileView, "onChange" | "reloadSignal" | "reloadCommand">): Partial<FileMountInput> =>
  f.onChange === "signal" ? { onChange: "signal", ...(f.reloadSignal && { reloadSignal: f.reloadSignal }) } : f.onChange === "command" ? { onChange: "command", reloadCommand: f.reloadCommand } : {};

/** The service's list with one file replaced by `next` (or removed with null), every other file kept as is. */
export function replaceInput(files: readonly FileView[], id: string, next: FileMountInput | null): FileMountInput[] {
  return files.flatMap((f) => (f.id !== id ? [keepInput(f)] : next ? [next] : []));
}

/** Content as the API takes it: text as is, bytes as base64. */
export interface FileContent {
  content: string;
  encoding: "" | "base64";
  /** Decoded size in bytes. */
  size: number;
}

export function toBase64(bytes: Uint8Array): string {
  let bin = "";
  // Chunks keep String.fromCharCode's argument list small for 1 MiB files.
  for (let i = 0; i < bytes.length; i += 0x8000) bin += String.fromCharCode(...bytes.subarray(i, i + 0x8000));
  return btoa(bin);
}

/** A text as the view names it (FileView.digest). */
export const textDigest = (text: string) => `sha256:${sha256Hex(new TextEncoder().encode(text))}`;

/** Text if it is valid UTF-8 without NUL bytes (what an editor can show), else base64. */
export function decodeBytes(bytes: Uint8Array): FileContent {
  if (!bytes.includes(0)) {
    try {
      return { content: new TextDecoder("utf-8", { fatal: true, ignoreBOM: true }).decode(bytes), encoding: "", size: bytes.length };
    } catch {
      // not UTF-8: binary
    }
  }
  return { content: toBase64(bytes), encoding: "base64", size: bytes.length };
}

/** "nginx.conf is 2.4 MB; files can be at most 1 MB (limits.file.max_bytes)", or undefined. */
export function sizeError(name: string, size: number, max: number, fmt: (n: number) => string): string | undefined {
  if (size > max) return `${name} is ${fmt(size)}; files can be at most ${fmt(max)} (limits.file.max_bytes). Ask an admin to raise it, or mount a smaller file.`;
}

/**
 * Detaching an own file keeps its content (D46 menu): first a shared file with that content
 * (change op files), then the service's list without the file. Returned in that order.
 */
export function detachPlan(files: readonly FileView[], f: FileView, content: FileContent, sharedTaken: readonly string[]) {
  const name = sharedNameFor(f.name, sharedTaken);
  const shared: SharedFileInput = { content: content.content, encoding: content.encoding, sealed: f.sealed, ...(content.encoding === "" && { template: f.template }) };
  return { name, shared: { [name]: shared } as Record<string, SharedFileInput>, files: replaceInput(files, f.id, null) };
}

/** Undo of a detach: the file again at its place (new id: the old one is gone) and the shared copy removed. */
export function undoDetachPlan(files: readonly FileView[], at: number, f: FileView, content: FileContent, sharedName: string) {
  const list = files.map(keepInput);
  list.splice(at, 0, { path: f.path, mode: f.mode, content: content.content, encoding: content.encoding, sealed: f.sealed, ...(content.encoding === "" && { template: f.template }) });
  return { files: list, shared: { [sharedName]: null } as Record<string, SharedFileInput | null> };
}

/** Why an own file can't become a shared file (Make shared), or false. */
export function cannotShare(f: Pick<FileView, "source" | "sealed" | "variable">): string | false {
  if (f.source === "shared") return false;
  if (f.source === "variable") return `Its content is the variable ${f.variable ?? ""}: mount that variable in the other services instead`;
  if (f.sealed) return "Secret: its content can't be read back to share. Create a shared file and paste the content into it";
  return false;
}

/** Why a shared mount can't become an own copy (Unshare), or false. */
export function cannotUnshare(sf: Pick<SharedFileView, "sealed"> | undefined): string | false {
  if (!sf) return "The shared file is gone: it was deleted or the draft was discarded";
  if (sf.sealed) return "Secret: its content can't be read back to copy. Switch the file to Text in its panel and paste the content";
  return false;
}

/**
 * Make shared: the file's content becomes a new shared file (staged first), then the file switches to mounting it at
 * the same path (same id, so it keeps its place). Returns both steps in that order.
 */
export function sharePlan(f: FileView, content: FileContent, sharedTaken: readonly string[]) {
  const name = sharedNameFor(f.name, sharedTaken);
  const shared: SharedFileInput = { content: content.content, encoding: content.encoding, sealed: f.sealed, ...(content.encoding === "" && { template: f.template }) };
  return { name, shared: { [name]: shared } as Record<string, SharedFileInput>, mount: { shared: name } satisfies Partial<FileMountInput> };
}

/** Unshare: the mount keeps its id and path but holds its own copy of the shared file's content (the shared file stays). */
export function unsharePlan(sf: Pick<SharedFileView, "template">, content: FileContent): Partial<FileMountInput> {
  return { content: content.content, encoding: content.encoding, sealed: false, ...(content.encoding === "" && { template: sf.template }) };
}

/** The environment's shared files a service doesn't mount yet: what the composer's Shared picker offers. */
export function unmountedShared<T extends Pick<SharedFileView, "name">>(shared: readonly T[], files: readonly Pick<FileView, "shared">[]): T[] {
  const here = new Set(files.map((f) => f.shared).filter(Boolean));
  return shared.filter((s) => !here.has(s.name));
}

/** A shared row's tooltip: "Shared file ca.pem · also mounted by api, worker", or "· only mounted here". */
export function sharedTip(name: string, others: readonly string[]): string {
  return `Shared file ${name} · ${others.length ? `also mounted by ${others.join(", ")}` : "only mounted here"}`;
}

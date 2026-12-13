// The file browser's pure logic, tested on its own (logic.test.ts): POSIX
// paths, rows (sort, filter, hidden files), permission bits, what a file can
// be previewed or edited as, and the chunked, resumable upload loop (tus-style:
// on a 409 the server's Upload-Offset says where to carry on).
import { ApiError } from "@/api/api";
import type { FileEntry, FileTarget } from "./types";

// ---- paths ----

/** An absolute, normalised POSIX path: "a//b/../c/" → "/a/c". ".." never climbs above "/". */
export function clean(p: string): string {
  const out: string[] = [];
  for (const part of p.replace(/\\/g, "/").split("/")) {
    if (!part || part === ".") continue;
    if (part === "..") out.pop();
    else out.push(part);
  }
  return `/${out.join("/")}`;
}

export const join = (dir: string, name: string) => clean(`${dir}/${name}`);
export const parentOf = (p: string) => clean(`${clean(p)}/..`);
export const baseName = (p: string) => clean(p).split("/").pop() || "/";

/** Breadcrumbs: the root, then one per folder ("/a/b" → /, /a, /a/b). */
export function crumbs(p: string): { label: string; path: string }[] {
  const out = [{ label: "/", path: "/" }];
  let acc = "";
  for (const part of clean(p).split("/").filter(Boolean)) {
    acc += `/${part}`;
    out.push({ label: part, path: acc });
  }
  return out;
}

/** Why a typed file or folder name can't be used, or undefined. */
export function nameProblem(name: string, siblings: string[] = [], current?: string): string | undefined {
  const n = name.trim();
  if (!n) return "Type a name.";
  if (n.includes("/")) return "Names can't contain “/”. To move it, use Move to… with a full path.";
  if (n === "." || n === "..") return "“.” and “..” are reserved by the filesystem.";
  if (n.includes("\0")) return "Names can't contain a NUL byte.";
  if (new TextEncoder().encode(n).length > 255) return "Names are at most 255 bytes on Linux filesystems. Use a shorter one.";
  if (n !== current && siblings.includes(n)) return `“${n}” already exists here. Pick another name.`;
  return undefined;
}

// ---- rows ----

export type SortBy = "name" | "size" | "modified";
export interface Sort {
  by: SortBy;
  dir: 1 | -1;
}

const collator = new Intl.Collator(undefined, { numeric: true, sensitivity: "base" });

/** Folders first (Finder, VS Code), then by the column; names compare naturally ("log2" < "log10"). */
export const compareEntries =
  (s: Sort) =>
  (a: FileEntry, b: FileEntry): number => {
    if (a.isDir !== b.isDir) return a.isDir ? -1 : 1;
    const d = s.by === "size" ? (a.isDir ? 0 : a.size - b.size) : s.by === "modified" ? a.modifiedMs - b.modifiedMs : 0;
    if (d) return d * s.dir;
    return collator.compare(a.name, b.name) * (s.by === "name" ? s.dir : 1);
  };

export const sortEntries = (entries: FileEntry[], s: Sort): FileEntry[] => [...entries].sort(compareEntries(s));

/** The filter as a predicate: a substring, or a glob with * or ? ("*.log"). Case-insensitive; empty matches all. */
export function nameMatcher(q: string): (name: string) => boolean {
  const t = q.trim().toLowerCase();
  if (!t) return () => true;
  if (/[*?]/.test(t)) {
    const re = new RegExp(`^${t.replace(/[.+^${}()|[\]\\]/g, "\\$&").replace(/\*/g, ".*").replace(/\?/g, ".")}$`);
    return (n) => re.test(n.toLowerCase());
  }
  return (n) => n.toLowerCase().includes(t);
}

/** Hidden (dot) files go unless shown; then a substring, or a glob with * or ? ("*.log"). Case-insensitive. */
export function filterEntries(entries: FileEntry[], q: string, showHidden: boolean): FileEntry[] {
  const m = nameMatcher(q);
  return entries.filter((e) => (showHidden || !e.name.startsWith(".")) && m(e.name));
}

// ---- permissions ----

/** 0o755 → "755" (setuid/setgid/sticky give a 4th digit). */
export const octal = (mode: number) => (mode & 0o7777).toString(8).padStart(3, "0");

/** "755" or "0755" → 493; null when it isn't 3–4 octal digits. */
export function parseOctal(s: string): number | null {
  const t = s.trim().replace(/^0o/i, "");
  return /^[0-7]{3,4}$/.test(t) ? parseInt(t, 8) : null;
}

/** "rwxr-xr-x" for the low nine bits. */
export function rwx(mode: number): string {
  return [6, 3, 0].map((sh) => `${mode & (4 << sh) ? "r" : "-"}${mode & (2 << sh) ? "w" : "-"}${mode & (1 << sh) ? "x" : "-"}`).join("");
}

// ---- open: preview or edit ----

export type PreviewKind = "image" | "pdf" | "video" | "audio" | "text";

const TEXT = /\.(txt|md|markdown|csv|tsv|log|json|jsonc|ya?ml|toml|ini|cfg|conf|env|properties|xml|html?|css|scss|less|m?js|cjs|ts|tsx|jsx|go|py|rs|rb|php|java|kt|c|h|cc|cpp|hpp|cs|swift|sh|bash|zsh|fish|ps1|sql|graphql|proto|lua|pl|r|tf|hcl|dockerfile|gitignore|dockerignore|editorconfig|lock|pem|crt|key|pub|service|timer|rules)$/i;
const BARE_TEXT = /^(dockerfile|makefile|procfile|caddyfile|readme|license|changelog|\.[\w.-]+rc|\.env(\..+)?|hosts|passwd|group|fstab|crontab)$/i;

/** What a file opens as, from its name; null when only a download makes sense. */
export function previewKind(name: string): PreviewKind | null {
  if (/\.(png|jpe?g|gif|webp|avif|svg|ico|bmp)$/i.test(name)) return "image";
  if (/\.pdf$/i.test(name)) return "pdf";
  if (/\.(mp4|webm|mov|m4v|ogv)$/i.test(name)) return "video";
  if (/\.(mp3|wav|ogg|oga|m4a|flac|aac|opus)$/i.test(name)) return "audio";
  if (TEXT.test(name) || BARE_TEXT.test(name) || !name.includes(".")) return "text";
  return null;
}

/** Why the entry can't open in the viewer, or undefined. Folders never open here. */
export function cannotOpen(e: FileEntry, t: Pick<FileTarget, "maxPreviewBytes">): string | undefined {
  if (e.special) return "A device, socket or kernel file: it's listed but never read, as reading it can block or change the system.";
  if (e.size > t.maxPreviewBytes) return `It's bigger than files.max_preview_bytes. Download it, or ask an admin to raise that setting.`;
  if (!previewKind(e.name)) return "This kind of file has no preview. Download it instead.";
  return undefined;
}

/** Why the text can't be edited (only viewed), or undefined. */
export function cannotEdit(e: FileEntry, t: Pick<FileTarget, "readOnly" | "maxEditBytes">): string | undefined {
  if (t.readOnly) return "You can browse here, not change files: you need the editor role, or files.read_only is on.";
  if (e.sealed) return "A sealed secret mount: change it in the service's Files tab (Mounts), where its value stays encrypted.";
  if (e.size > t.maxEditBytes) return "It's bigger than files.max_edit_bytes, so it opens read-only. Download, edit and upload it instead.";
  return undefined;
}

// ---- errors ----

/** Extra facts a file error carries from its response headers. */
export interface FsError extends ApiError {
  uploadOffset?: number;
  modifiedMs?: number;
}

export const codeOf = (e: unknown) => (e instanceof ApiError ? e.code : undefined);
export const statusOf = (e: unknown) => (e instanceof ApiError ? e.status : 0);
/** The editor's save hit someone else's write (412 "changed"). */
export const isConflict = (e: unknown) => statusOf(e) === 412 || codeOf(e) === "changed";
export const isExists = (e: unknown) => statusOf(e) === 409 && codeOf(e) === "exists";

// ---- chunked, resumable upload ----

export type PutChunk = (body: Blob, o: { offset: number; overwrite: boolean; signal?: AbortSignal }) => Promise<FileEntry>;

/**
 * Sends `file` in chunks of `chunk` bytes from `start`. A 409 with Upload-Offset
 * (the server holds a different number of bytes, e.g. after a dropped
 * connection) resumes from there, as tus does; at most `maxResumes` times.
 * `onOffset` reports every confirmed offset so a retry can carry on.
 */
export async function uploadChunked(
  put: PutChunk,
  file: Blob,
  o: { chunk: number; overwrite: boolean; start?: number; signal?: AbortSignal; onOffset?: (n: number) => void; maxResumes?: number },
): Promise<FileEntry> {
  const size = file.size;
  const chunk = Math.max(1, Math.floor(o.chunk));
  let offset = Math.min(Math.max(0, o.start ?? 0), size);
  let resumes = o.maxResumes ?? 5;
  let last: FileEntry | undefined;
  for (;;) {
    const end = Math.min(size, offset + chunk);
    try {
      last = await put(file.slice(offset, end), { offset, overwrite: o.overwrite, signal: o.signal });
      offset = end;
      o.onOffset?.(offset);
      if (offset >= size) return last;
    } catch (e) {
      const at = (e as FsError).uploadOffset;
      if (statusOf(e) !== 409 || at === undefined || at > size || resumes-- <= 0) throw e;
      offset = at;
      o.onOffset?.(offset);
    }
  }
}

/** Folders a batch of uploads into `dir` needs, parents first ("a/b/c.txt" → dir/a, dir/a/b). */
export function foldersFor(dir: string, rels: string[]): string[] {
  const out = new Set<string>();
  for (const r of rels) {
    const parts = clean(r).split("/").filter(Boolean).slice(0, -1);
    let acc = clean(dir);
    for (const p of parts) out.add((acc = join(acc, p)));
  }
  return [...out];
}

// ---- the editor's save ----

export type SaveResult = { kind: "saved"; entry: FileEntry } | { kind: "conflict"; theirsModifiedMs?: number };

/**
 * Saves text only if nobody wrote the file since `expectModifiedMs` (the
 * server answers 412 "changed" otherwise); `force` overwrites regardless.
 * Other errors throw.
 */
export async function saveText(
  put: (body: Blob, o: { expectModifiedMs?: number; overwrite?: boolean }) => Promise<FileEntry>,
  text: string,
  expectModifiedMs: number,
  force = false,
): Promise<SaveResult> {
  try {
    const entry = await put(new Blob([text]), force || !expectModifiedMs ? { overwrite: true } : { expectModifiedMs });
    return { kind: "saved", entry };
  } catch (e) {
    if (isConflict(e)) return { kind: "conflict", theirsModifiedMs: (e as FsError).modifiedMs };
    throw e;
  }
}

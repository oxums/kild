// Packs a folder picked in the browser into the .tar.gz that `kild up` sends
// (POST /v1/resources/{id}/upload), leaving out what the CLI leaves out
// (cmd/kild/cli_up.go): .gitignore and .kildignore rules at any depth, and the
// always-ignored directories. Tar is ustar with PAX records for long paths;
// gzip is the browser's CompressionStream.

export interface PackFile {
  /** Slash-separated, relative to the folder (no leading folder name). */
  path: string;
  file: Blob;
  /** Milliseconds since the epoch. */
  mtime?: number;
}

interface Rule {
  base: string;
  re: RegExp;
  neg: boolean;
  dirOnly: boolean;
}

const quote = (s: string) => s.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");

/** One gitignore line as a rule (git-scm.com/docs/gitignore); a port of the CLI's parseIgnore. */
export function parseIgnore(base: string, raw: string): Rule | null {
  let line = raw.replace(/\r$/, "");
  if (!line.endsWith("\\ ")) line = line.replace(/ +$/, "");
  if (!line || line.startsWith("#")) return null;
  let neg = false;
  if (line.startsWith("!")) [neg, line] = [true, line.slice(1)];
  else if (line.startsWith("\\")) line = line.slice(1);
  let dirOnly = false;
  if (line.endsWith("/")) [dirOnly, line] = [true, line.slice(0, -1)];
  const anchored = line.includes("/");
  line = line.replace(/^\//, "");
  let re = anchored ? "^" : "^(?:.*/)?";
  for (let i = 0; i < line.length; i++) {
    const c = line[i]!;
    const rest = line.slice(i);
    if (rest.startsWith("**/")) [re, i] = [re + "(?:.*/)?", i + 2];
    else if (rest === "/**") [re, i] = [re + "/.*", i + 2];
    else if (rest.startsWith("**")) [re, i] = [re + ".*", i + 1];
    else if (c === "*") re += "[^/]*";
    else if (c === "?") re += "[^/]";
    else if (c === "[") {
      const j = rest.indexOf("]");
      if (j > 0) {
        let cls = rest.slice(1, j);
        if (cls.startsWith("!")) cls = "^" + cls.slice(1);
        re += `[${cls.replace(/\\/g, "\\\\")}]`;
        i += j;
      } else re += "\\[";
    } else if (c === "\\" && i + 1 < line.length) re += quote(line[++i]!);
    else re += quote(c);
  }
  try {
    return { base, re: new RegExp(re + "$"), neg, dirOnly };
  } catch {
    return null;
  }
}

export class Ignorer {
  private rules: Rule[] = [];
  constructor(private always: Set<string>) {}

  /** Adds an ignore file's rules; `base` is its directory ("" = the root). Add parents before children. */
  add(base: string, text: string) {
    for (const l of text.split("\n")) {
      const r = parseIgnore(base, l);
      if (r) this.rules.push(r);
    }
  }

  /** Whether rel is excluded; the last matching rule wins, as in git. */
  ignored(rel: string, isDir: boolean): boolean {
    if (isDir && this.always.has(rel.slice(rel.lastIndexOf("/") + 1))) return true;
    let out = false;
    for (const r of this.rules) {
      let sub = rel;
      if (r.base) {
        if (!rel.startsWith(r.base + "/")) continue;
        sub = rel.slice(r.base.length + 1);
      }
      if (r.dirOnly && !isDir) continue;
      if (r.re.test(sub)) out = !r.neg;
    }
    return out;
  }

  /** A file is out when it, or any directory above it, is (git can't re-include inside an excluded directory). */
  fileIgnored(rel: string): boolean {
    const parts = rel.split("/");
    for (let i = 1; i < parts.length; i++) if (this.ignored(parts.slice(0, i).join("/"), true)) return true;
    return this.ignored(rel, false);
  }
}

const IGNORE_FILES = [".gitignore", ".kildignore"];

/** The files that go into the upload, and how many were left out. */
export async function selectFiles(files: PackFile[], always: string[]): Promise<{ kept: PackFile[]; skipped: number }> {
  const ig = new Ignorer(new Set(always));
  const depth = (p: string) => p.split("/").length;
  const ignoreFiles = files.filter((f) => IGNORE_FILES.includes(f.path.slice(f.path.lastIndexOf("/") + 1))).sort((a, b) => depth(a.path) - depth(b.path));
  for (const f of ignoreFiles) {
    const dir = f.path.includes("/") ? f.path.slice(0, f.path.lastIndexOf("/")) : "";
    // An ignore file inside an ignored directory doesn't count.
    if (!dir || !ig.fileIgnored(dir + "/x")) ig.add(dir, await f.file.text());
  }
  const kept = files.filter((f) => !ig.fileIgnored(f.path));
  return { kept, skipped: files.length - kept.length };
}

// ---- tar ----

const enc = new TextEncoder();
const oct = (n: number, len: number) => Math.floor(n).toString(8).padStart(len - 1, "0");

function header(name: string, size: number, mtime: number, type: "0" | "5" | "x", mode: number): Uint8Array {
  const h = new Uint8Array(512);
  const put = (s: string | Uint8Array, off: number, len: number) => h.set((typeof s === "string" ? enc.encode(s) : s).subarray(0, len), off);
  put(name, 0, 100);
  put(oct(mode, 8), 100, 8);
  put(oct(0, 8), 108, 8);
  put(oct(0, 8), 116, 8);
  put(oct(size, 12), 124, 12);
  put(oct(mtime / 1000, 12), 136, 12);
  put("        ", 148, 8);
  put(type, 156, 1);
  put("ustar\0", 257, 6);
  put("00", 263, 2);
  let sum = 0;
  for (const b of h) sum += b;
  put(sum.toString(8).padStart(6, "0") + "\0 ", 148, 8);
  return h;
}

/** A PAX record "<len> path=<name>\n", where len counts itself. */
function paxPath(name: string): Uint8Array {
  const body = ` path=${name}\n`;
  const n = enc.encode(body).length;
  let len = n + String(n).length;
  if (String(len).length !== String(n).length) len = n + String(len).length;
  return enc.encode(`${len}${body}`);
}

const pad = (n: number) => new Uint8Array((512 - (n % 512)) % 512);

function* entry(name: string, size: number, mtime: number, type: "0" | "5"): Generator<Uint8Array> {
  if (enc.encode(name).length > 100) {
    const pax = paxPath(name);
    yield header("PaxHeader", pax.length, mtime, "x", 0o644);
    yield pax;
    yield pad(pax.length);
  }
  // shortcut: every file is 0644 (the browser can't read the executable bit), so scripts that must run need chmod in the build; a CLI upload keeps modes.
  yield header(name, size, mtime, type, type === "5" ? 0o755 : 0o644);
}

/** The files as a gzipped tar, directories first so any extractor can unpack it. */
export async function packTarGz(files: PackFile[]): Promise<Blob> {
  const parts: (Uint8Array | Blob)[] = [];
  const dirs = new Set<string>();
  const now = Date.now();
  for (const f of files) {
    const segs = f.path.split("/");
    for (let i = 1; i < segs.length; i++) {
      const d = segs.slice(0, i).join("/") + "/";
      if (!dirs.has(d)) {
        dirs.add(d);
        parts.push(...entry(d, 0, now, "5"));
      }
    }
    parts.push(...entry(f.path, f.file.size, f.mtime ?? now, "0"), f.file, pad(f.file.size));
  }
  parts.push(new Uint8Array(1024));
  const tar = new Blob(parts as BlobPart[]);
  return new Response(tar.stream().pipeThrough(new CompressionStream("gzip"))).blob();
}

// ---- reading a folder from the browser ----

/** Files from an <input webkitdirectory>: their paths start with the folder's name, which is dropped. */
export function fromInput(list: FileList | File[]): { name: string; files: PackFile[] } {
  const all = [...list];
  const name = all[0]?.webkitRelativePath.split("/")[0] ?? "";
  return { name, files: all.map((f) => ({ path: f.webkitRelativePath.split("/").slice(1).join("/"), file: f, mtime: f.lastModified })) };
}

/** A dropped folder, walked without descending into the always-ignored directories (node_modules can be huge). */
export async function fromEntry(root: FileSystemDirectoryEntry, always: string[]): Promise<{ name: string; files: PackFile[] }> {
  const skip = new Set(always);
  const files: PackFile[] = [];
  const readAll = async (dir: FileSystemDirectoryEntry) => {
    const reader = dir.createReader();
    const out: FileSystemEntry[] = [];
    // readEntries returns at most ~100 entries per call.
    for (;;) {
      const batch = await new Promise<FileSystemEntry[]>((ok, fail) => reader.readEntries(ok, fail));
      if (!batch.length) return out;
      out.push(...batch);
    }
  };
  const walk = async (dir: FileSystemDirectoryEntry, prefix: string) => {
    for (const e of await readAll(dir)) {
      if (e.isDirectory) {
        if (!skip.has(e.name)) await walk(e as FileSystemDirectoryEntry, prefix + e.name + "/");
      } else {
        const file = await new Promise<File>((ok, fail) => (e as FileSystemFileEntry).file(ok, fail));
        files.push({ path: prefix + e.name, file, mtime: file.lastModified });
      }
    }
  };
  await walk(root, "");
  return { name: root.name, files };
}

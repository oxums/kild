// Pure helpers of the function editor: file names and languages, what changed,
// test-invoke inputs, invocation tones, the curl line and sources. Tested in
// logic.test.ts; what is only about .wasm uploads is in artifact.ts.
import { sha256Hex } from "@/lib/sha256";
import type { FnArtifact, FnFile, FnSource, FunctionCode, FunctionRunnerView, FunctionView, Invocation, Origin, Spec, Trigger } from "./api";

/** The languages f/source builds from files (plugins/function/source), by preset. */
export const presets: Record<string, string> = { node: "Node", bun: "Bun", python: "Python", go: "Go", rust: "Rust", php: "PHP", ruby: "Ruby", java: "Java", dotnet: ".NET" };

export type Lang = "ts" | "js" | "py" | "json" | "go" | "rs" | "php" | "rb" | "java" | "cs" | "text";

export function langOf(path: string): Lang {
  const ext = path.slice(path.lastIndexOf(".") + 1).toLowerCase();
  if (ext === "ts" || ext === "mts" || ext === "tsx") return "ts";
  if (ext === "js" || ext === "mjs" || ext === "cjs" || ext === "jsx") return "js";
  if (ext === "py") return "py";
  if (ext === "json" || ext === "go" || ext === "rs" || ext === "php" || ext === "rb" || ext === "java" || ext === "cs") return ext;
  return "text";
}

/** The same rules as the server (core/functions Spec.Check): what is wrong with a new file name, and how to write it. */
export function pathError(path: string, files: readonly FnFile[], self?: string): string | undefined {
  const p = path.trim();
  if (!p) return "Name the file, e.g. util.ts.";
  if (p.includes("\\")) return "Use / between folders, e.g. lib/util.ts.";
  if (p.startsWith("/")) return "Paths are relative to the function: drop the leading /.";
  if (p.split("/").some((s) => s === "" || s === "." || s === "..")) return "Write a clean path like lib/util.ts (no .., ./ or //).";
  if (!/^[A-Za-z0-9._/-]+$/.test(p)) return "Use letters, digits, . _ - and / only.";
  if (p !== self && files.some((f) => f.path === p)) return `${p} already exists; pick another name.`;
  return undefined;
}

/** A free name like util.ts, util-2.ts… with the entry's extension. */
export function freshName(files: readonly FnFile[], entry: string | undefined): string {
  const ext = entry?.includes(".") ? entry.slice(entry.lastIndexOf(".")) : ".ts";
  for (let i = 1; ; i++) {
    const n = `util${i === 1 ? "" : `-${i}`}${ext}`;
    if (!files.some((f) => f.path === n)) return n;
  }
}

const specKeys = new WeakMap<Spec, string>(); // asked for several times per keystroke, up to a megabyte each time

/** What a save compares: the fields a person edits (tier is the server's). */
export function specKey(s: Spec | undefined): string {
  if (!s) return "";
  let key = specKeys.get(s);
  if (key === undefined) specKeys.set(s, (key = makeSpecKey(s)));
  return key;
}

function makeSpecKey(s: Spec): string {
  const { tier: _t, origin: _o, artifact, ...rest } = s;
  const list = <T>(v: T[] | null | undefined) => (v?.length ? v : undefined);
  return JSON.stringify({
    ...rest,
    source: sourceKind(rest.source) === "manual" ? undefined : rest.source,
    artifact: artifact?.digest,
    files: list(rest.files)?.map((f) => [f.path, isBinary(f), digestOf(f)]),
    schedules: list(rest.schedules),
    queues: list(rest.queues),
    permissions: { net: list(rest.permissions?.net), env: list(rest.permissions?.env), read: list(rest.permissions?.read), write: list(rest.permissions?.write) },
    limits: { timeoutMs: rest.limits?.timeoutMs || undefined, memoryMb: rest.limits?.memoryMb || undefined, concurrency: rest.limits?.concurrency || undefined },
  });
}

export const isDirty = (draft: Spec | undefined, saved: Spec | undefined) => !!draft && specKey(draft) !== specKey(saved);

const digests = new WeakMap<FnFile, string>();

/** What is in a file, as the server names it (fileList): the same digest is the same content. */
export function digestOf(f: FnFile): string {
  let d = f.digest ?? digests.get(f);
  if (d === undefined) digests.set(f, (d = `sha256:${sha256Hex(fileBytes(f))}`));
  return d;
}

/** A file known by its size and digest: its content was not asked for (code.ts loads it). */
export const isRef = (f: FnFile): boolean => f.digest !== undefined;
export const hasRefs = (s: Spec): boolean => !!s.files?.some(isRef);

/** next as the server answers it, with the contents `from` has already: an open editor keeps its text. */
export function keepContents(next: Spec, from: Spec): Spec {
  if (next === from || !hasRefs(next)) return next;
  const known = new Map((from.files ?? []).filter((f) => !isRef(f)).map((f) => [digestOf(f), f]));
  return { ...next, files: (next.files as FnFile[]).map((f) => { const k = f.digest && known.get(f.digest); return k ? (k.path === f.path ? k : { ...k, path: f.path }) : f; }) };
}

/** Renames a file, moving the entry with it. */
export function renameFile(s: Spec, from: string, to: string): Spec {
  return { ...s, entry: s.entry === from ? to : s.entry, files: (s.files ?? []).map((f) => (f.path === from ? { ...f, path: to } : f)) };
}

export function removeFile(s: Spec, path: string): Spec {
  const files = (s.files ?? []).filter((f) => f.path !== path);
  return { ...s, files, entry: s.entry === path ? (files.find((f) => !isBinary(f)) ?? files[0])?.path : s.entry };
}

export function setContent(s: Spec, path: string, content: string): Spec {
  return { ...s, files: (s.files ?? []).map((f) => (f.path === path && !isBinary(f) ? { path, content } : f)) };
}

/** A binary file (.wasm, data): its content is base64 (D121). Shown with its size, never in the editor. */
export function isBinary(f: Pick<FnFile, "encoding">): boolean {
  return f.encoding === "base64";
}

/** The file's bytes (base64 decoded, or the text as UTF-8). */
export function fileBytes(f: FnFile): Uint8Array<ArrayBuffer> {
  if (!isBinary(f)) return new TextEncoder().encode(f.content);
  const s = atob(f.content);
  const out = new Uint8Array(s.length);
  for (let i = 0; i < s.length; i++) out[i] = s.charCodeAt(i);
  return out;
}

const textSizes = new WeakMap<FnFile, number>();

/** The size in bytes, without decoding: base64 is 4 characters per 3 bytes, less its padding. */
export function fileSize(f: FnFile): number {
  if (f.bytes !== undefined) return f.bytes;
  if (!isBinary(f)) {
    let size = textSizes.get(f);
    if (size === undefined) textSizes.set(f, (size = new TextEncoder().encode(f.content).length));
    return size;
  }
  const pad = f.content.endsWith("==") ? 2 : f.content.endsWith("=") ? 1 : 0;
  return Math.max(0, (f.content.length / 4) * 3 - pad);
}

/** An uploaded file: text when it is valid UTF-8 without NUL bytes (it opens in the editor), base64 otherwise. */
export function fileOf(path: string, bytes: Uint8Array): FnFile {
  if (!bytes.includes(0)) {
    try {
      return { path, content: new TextDecoder("utf-8", { fatal: true }).decode(bytes) };
    } catch {
      // not UTF-8: binary
    }
  }
  let s = "";
  for (let i = 0; i < bytes.length; i += 0x8000) s += String.fromCharCode(...bytes.subarray(i, i + 0x8000));
  return { path, content: btoa(s), encoding: "base64" };
}

/** Adds files, replacing those with the same path; the first text file becomes the entry when there is none. */
export function addFiles(s: Spec, added: readonly FnFile[]): Spec {
  const paths = new Set(added.map((f) => f.path));
  const files = [...(s.files ?? []).filter((f) => !paths.has(f.path)), ...added];
  return { ...s, files, entry: s.entry || files.find((f) => !isBinary(f))?.path };
}

/** "Content-Type: text/plain" lines → headers; lines without a colon are ignored. */
export function parseHeaders(text: string): Record<string, string> {
  const out: Record<string, string> = {};
  for (const line of text.split("\n")) {
    const i = line.indexOf(":");
    if (i > 0) out[line.slice(0, i).trim()] = line.slice(i + 1).trim();
  }
  return out;
}

/** A queue test batch: a JSON array, or one JSON value per line (strings that are not JSON go as strings). */
export function parseMessages(text: string): { messages: unknown[]; error?: string } {
  const t = text.trim();
  if (!t) return { messages: [], error: "Write at least one message, e.g. {\"hello\": \"world\"}." };
  if (t.startsWith("[")) {
    try {
      const v = JSON.parse(t) as unknown;
      if (Array.isArray(v)) return v.length ? { messages: v } : { messages: [], error: "The array is empty: put at least one message in it." };
    } catch (e) {
      return { messages: [], error: `That isn't valid JSON: ${(e as Error).message}. Write an array, or one message per line.` };
    }
  }
  return {
    messages: t
      .split("\n")
      .map((l) => l.trim())
      .filter(Boolean)
      .map((l) => {
        try {
          return JSON.parse(l) as unknown;
        } catch {
          return l;
        }
      }),
  };
}

export type Tone = "ok" | "warn" | "error";

export function toneOf(inv: Pick<Invocation, "status" | "error">): Tone {
  if (inv.error || inv.status === 0 || inv.status >= 500) return "error";
  if (inv.status >= 400) return "warn";
  return "ok";
}

/** Puts a live invocation on top of the loaded page, once, keeping at most `max`. */
export function prepend(list: readonly Invocation[] | undefined, inv: Invocation, max: number): Invocation[] {
  const rest = (list ?? []).filter((x) => x.id !== inv.id);
  return [inv, ...rest].slice(0, Math.max(1, max));
}

/** One shell word, whatever is in it. */
export const shellQuote = (s: string) => `'${s.replace(/'/g, `'\\''`)}'`;

/** The header of a private function's call. Double quotes, so the shell fills in the token. */
export const TOKEN_HEADER = `"Authorization: Bearer $KILD_TOKEN"`;

/** A shell line that calls the function the way an app would. */
export function curlOf(fn: Pick<FunctionView, "spec" | "publicPath" | "invokePath">, origin: string, method = "GET", path = "/", body = ""): string {
  const pub = fn.spec.http?.public;
  const base = (pub ? fn.publicPath : fn.invokePath).replace(/\/$/, "");
  const url = `${origin}${base}${path.startsWith("/") ? path : `/${path}`}`;
  const parts = ["curl"];
  if (method !== "GET") parts.push("-X", method);
  if (!pub) parts.push("-H", TOKEN_HEADER);
  if (body) parts.push("--data-raw", shellQuote(body));
  parts.push(shellQuote(url));
  return parts.join(" ");
}

export const BUSY_STATES = new Set(["queued", "waiting", "building", "deploying"]);

/** Which test kinds make sense for a spec, http first. */
export function triggersOf(s: Spec | undefined): Trigger[] {
  return ["http", ...(s?.schedules?.length ? (["schedule"] as const) : []), ...(s?.queues?.length ? (["queue"] as const) : [])];
}

/** Queue names follow core/queue ValidName. */
export function queueNameError(name: string): string | undefined {
  if (!name) return "Name the queue, e.g. emails.";
  if (!/^[a-z0-9][a-z0-9._-]{0,62}$/.test(name)) return "Use lowercase letters, digits, . _ and -, starting with a letter or digit (at most 63).";
  return undefined;
}

// ---- Sources (D121): where a function's code comes from ----

export type SourceKind = "manual" | "git" | "build" | "oci";

export const sourceKind = (s: FnSource | null | undefined): SourceKind => (s?.kind === "git" || s?.kind === "build" || s?.kind === "oci" ? s.kind : "manual");

/** The same rules as the server (core/functions Source check): what is wrong with each field, and how to write it. */
export function sourceErrors(s: FnSource): { repo?: string; ref?: string; path?: string; entry?: string; rootDirectory?: string } {
  const kind = sourceKind(s);
  if (kind === "manual") return {};
  const out: ReturnType<typeof sourceErrors> = {};
  if (kind === "oci") {
    const ref = s.ref?.trim() ?? "";
    if (!ref) out.ref = "Write the component's reference, e.g. ghcr.io/acme/hello:1.0.";
    else if (/\s/.test(ref)) out.ref = "A reference has no spaces: write it like ghcr.io/acme/hello:1.0.";
    else if (ref.includes("://")) out.ref = `Leave out ${ref.slice(0, ref.indexOf("://") + 3)}: write it like ghcr.io/acme/hello:1.0.`;
    return out;
  }
  if (!s.repo?.trim()) out.repo = "Pick the repository the code comes from, e.g. github.com/acme/edge.";
  const odd = /[*?[\\"\n]/;
  const p = (s.path ?? "").replace(/^\/+|\/+$/g, "");
  if (odd.test(s.path ?? "")) out.path = "Name the file or folder itself: no * ? [ \\ or quotes.";
  else if (kind === "git" && p.split("/").some((x) => x === ".." || (p !== "" && (x === "" || x === "."))))
    out.path = "Write a clean path in the repository, like workers/hello.ts (no .. or //).";
  else if (kind === "build" && !p) out.path = "Name the file or folder of the build's result that is the function, e.g. dist/worker.js or dist.";
  if (odd.test(s.rootDirectory ?? "")) out.rootDirectory = "Name the folder itself: no * ? [ \\ or quotes.";
  const e = s.entry ?? "";
  if (e && (e.startsWith("/") || e.split("/").some((x) => x === "" || x === "." || x === "..")))
    out.entry = "Write it relative to the fetched files, like index.ts or src/main.ts.";
  return out;
}

/** "github.com/acme/edge@1a2b3c4: workers/hello.ts" or "ghcr.io/acme/hello:1.0@sha256:1a2b3c4d5e6f": where a deployment's fetched code came from. */
export function originLabel(o: Origin): string {
  if (o.kind === "oci") {
    const digest = /@sha256:([0-9a-f]{12})/.exec(o.image ?? o.ref ?? "");
    return `${(o.ref ?? o.image ?? "").replace(/@.*$/, "")}${digest ? `@sha256:${digest[1]}` : ""}`;
  }
  const at = o.commit ? o.commit.slice(0, 7) : o.branch || "default branch";
  return `${(o.repo ?? "").replace(/^https?:\/\//, "")}@${at}: ${o.path || "/"}`;
}

/** The same, to copy: a registry reference with its whole digest, so it can be pulled. */
export const originText = (o: Origin) => (o.kind === "oci" ? (o.image ?? o.ref ?? "") : originLabel(o));

/** The draft after switching the source's kind: every kind's fields are kept, so switching back loses nothing. */
export function switchSource(s: FnSource | null | undefined, kind: SourceKind): FnSource {
  return { ...s, kind };
}

/** The source as it is saved: a registry reference alone, or the repository fields without it (the server refuses a mix). */
export function cleanSource(s: FnSource | null | undefined): FnSource {
  const kind = sourceKind(s);
  if (kind === "oci") return { kind, ref: s?.ref?.trim() };
  const { ref: _r, ...rest } = s ?? {};
  return { ...rest, kind };
}

// ---- Components (f/wasm): the code is one compiled WebAssembly file ----

/** Whether the code is a component instead of files. The runner says so; one that can't be asked (error) leaves what the function already has. */
export function takesComponent(runner: FunctionRunnerView | undefined, spec: Spec, code?: FunctionCode): boolean {
  if (runner && !runner.error) return runner.artifacts;
  return !!(spec.artifact || code?.artifact) || sourceKind(spec.source) === "oci";
}

/** Kild compiles its files to the component the runner takes (f/wasm with a preset, D363). A container's files in the same language are another program. */
export const compiles = (runner: FunctionRunnerView | undefined, spec: Spec): boolean =>
  !!runner?.artifacts && !!spec.preset && spec.tier !== "process" && !!runner.presets?.includes(spec.preset) && !!spec.files?.length && !spec.artifact && sourceKind(spec.source) === "manual";

/** s with a language's first files as its code, in place of its source or component. */
export const withStarter = (s: Spec, preset: string, starter: { entry: string; files: FnFile[] }): Spec => ({ ...s, tier: undefined, source: undefined, origin: undefined, artifact: undefined, preset, entry: starter.entry, files: starter.files });

/** What is saved: a runner of components refuses files, also old ones kept behind a fetched source. */
export function forRunner(s: Spec, component: boolean): Spec {
  return component && s.files?.length && sourceKind(s.source) !== "manual" ? { ...s, files: undefined, entry: undefined, preset: undefined } : s;
}

/** s with the code of `from`: its source, and its files (with their language) or component. */
export const withCode = (s: Spec, from: Spec): Spec => ({ ...s, source: from.source, files: from.files, entry: from.entry, preset: from.preset, artifact: from.artifact });

/** s with an uploaded component as its code, in place of its source and files. */
export const withComponent = (s: Spec, artifact: FnArtifact): Spec => ({ ...s, source: cleanSource({ ...s.source, kind: "manual" }), files: undefined, entry: undefined, preset: undefined, origin: undefined, artifact });

/** The draft once at most the component changed on the server (an upload here or from CI): it takes the new one and keeps your other edits. undefined: more than that changed. */
export function afterUpload(draft: Spec, seen: Spec, now: Spec): Spec | undefined {
  if (specKey(seen) === specKey(now)) return draft; // the same file again: only the revision is new
  return now.artifact && specKey(withCode(seen, now)) === specKey(now) ? withCode(draft, now) : undefined;
}

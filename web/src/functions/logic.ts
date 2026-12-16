// Pure helpers of the function editor: file names and languages, what changed,
// test-invoke inputs, invocation tones and the curl line. Tested in logic.test.ts.
import type { FnFile, FunctionView, Invocation, Spec, Trigger } from "./api";

export type Lang = "ts" | "js" | "py" | "json" | "text";

export function langOf(path: string): Lang {
  const ext = path.slice(path.lastIndexOf(".") + 1).toLowerCase();
  if (ext === "ts" || ext === "mts" || ext === "tsx") return "ts";
  if (ext === "js" || ext === "mjs" || ext === "cjs" || ext === "jsx") return "js";
  if (ext === "py") return "py";
  if (ext === "json") return "json";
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

/** What a save compares: the fields a person edits (tier is the server's). */
export function specKey(s: Spec | undefined): string {
  if (!s) return "";
  const { tier: _t, ...rest } = s;
  const list = <T>(v: T[] | null | undefined) => (v?.length ? v : undefined);
  return JSON.stringify({
    ...rest,
    files: list(rest.files),
    schedules: list(rest.schedules),
    queues: list(rest.queues),
    permissions: { net: list(rest.permissions?.net), env: list(rest.permissions?.env), read: list(rest.permissions?.read), write: list(rest.permissions?.write) },
    limits: { timeoutMs: rest.limits?.timeoutMs || undefined, memoryMb: rest.limits?.memoryMb || undefined, concurrency: rest.limits?.concurrency || undefined },
  });
}

export const isDirty = (draft: Spec | undefined, saved: Spec | undefined) => !!draft && specKey(draft) !== specKey(saved);

/** Renames a file, moving the entry with it. */
export function renameFile(s: Spec, from: string, to: string): Spec {
  return { ...s, entry: s.entry === from ? to : s.entry, files: (s.files ?? []).map((f) => (f.path === from ? { ...f, path: to } : f)) };
}

export function removeFile(s: Spec, path: string): Spec {
  const files = (s.files ?? []).filter((f) => f.path !== path);
  return { ...s, files, entry: s.entry === path ? files[0]?.path : s.entry };
}

export function setContent(s: Spec, path: string, content: string): Spec {
  return { ...s, files: (s.files ?? []).map((f) => (f.path === path ? { ...f, content } : f)) };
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

/** A shell line that calls the function the way an app would. */
export function curlOf(fn: Pick<FunctionView, "spec" | "publicPath" | "invokePath">, origin: string, method = "GET", path = "/", body = ""): string {
  const pub = fn.spec.http?.public;
  const base = (pub ? fn.publicPath : fn.invokePath).replace(/\/$/, "");
  const url = `${origin}${base}${path.startsWith("/") ? path : `/${path}`}`;
  const q = (s: string) => `'${s.replace(/'/g, `'\\''`)}'`;
  const parts = ["curl"];
  if (method !== "GET") parts.push("-X", method);
  if (!pub) parts.push("-H", q("Authorization: Bearer $KILD_TOKEN"));
  if (body) parts.push("--data-raw", q(body));
  parts.push(q(url));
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

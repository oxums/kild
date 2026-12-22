// Pure parts of the coding view: what a state means and what can be done.
import type { ToolUI } from "@/assistant/logic";
import { shownKey } from "@/kv/logic";
import type { CodingTask, LoopEvent, TaskHold, TaskState } from "./api";

export const stateLabel: Record<TaskState, string> = {
  queued: "Queued",
  booting: "Starting sandbox",
  cloning: "Checking out",
  working: "Working",
  idle: "Waiting for you",
  proposing: "Opening pull request",
  held: "Needs your OK",
  done: "Pull request open",
  failed: "Failed",
  cancelled: "Cancelled",
};

export type Tone = "live" | "building" | "queued" | "crashed" | "old" | "staged";

export function stateTone(s: TaskState): Tone {
  switch (s) {
    case "done":
      return "live";
    case "failed":
      return "crashed";
    case "cancelled":
      return "old";
    case "idle":
    case "held":
      return "staged";
    case "queued":
      return "queued";
  }
  return "building";
}

export const terminal = (s: TaskState) => s === "done" || s === "failed" || s === "cancelled";
/** Booting a sandbox (loading.dev trace), versus the agent building (classic). */
export const booting = (s: TaskState) => s === "booting" || s === "cloning";
export const busy = (s: TaskState) => s === "booting" || s === "cloning" || s === "working" || s === "proposing" || s === "queued";

/** Why an action is unavailable (a reason string) or false when it can run. */
export function can(t: CodingTask): Record<"cancel" | "message" | "propose" | "release", string | false> {
  const held = t.state === "held";
  return {
    cancel: terminal(t.state) ? "It already ended" : false,
    message: t.headless ? "Headless tasks take no messages" : held ? "Its change waits for you: open the pull request or drop it" : t.state !== "idle" ? "Wait until it is waiting for you" : false,
    propose: held ? "Read the waiting change first, then open it from there" : t.headless ? "Headless tasks open their pull request themselves" : t.state !== "idle" ? "Wait until it is waiting for you" : !t.changed?.length ? "It changed no files yet" : false,
    release: held && t.hold ? false : "No change waits for you",
  };
}

/** Folds a live event into a transcript (consecutive text joins, like the server stores it). */
export function appendEvent(list: LoopEvent[], e: LoopEvent, max: number): LoopEvent[] {
  const last = list[list.length - 1];
  const next = e.type === "text" && last?.type === "text" ? [...list.slice(0, -1), { ...last, text: (last.text ?? "") + (e.text ?? "") }] : [...list, e];
  return next.length > max ? next.slice(next.length - max) : next;
}

/** owner/name from what people paste: URLs, git@ remotes, .git suffixes. */
export function repoOf(input: string): string {
  let s = input.trim().replace(/\.git$/, "").replace(/\/+$/, "");
  const ssh = /^[\w.-]+@[\w.-]+:(.+)$/.exec(s);
  if (ssh) s = ssh[1] ?? "";
  else s = s.replace(/^[a-z]+:\/\/[^/]+\//i, "");
  const parts = s.split("/").filter(Boolean);
  return parts.length >= 2 ? `${parts[parts.length - 2]}/${parts[parts.length - 1]}` : s;
}

export type Block =
  | { kind: "user" | "text" | "error"; text: string }
  | { kind: "tools"; tools: ToolUI[] };

/** The transcript as blocks: consecutive tool calls form one row of chips, each with its result. */
export function blocksOf(events: LoopEvent[]): Block[] {
  const out: Block[] = [];
  const byId = new Map<string, ToolUI>();
  for (const e of events) {
    if (e.type === "tool_call") {
      const t: ToolUI = { id: e.toolId ?? String(byId.size), name: e.tool ?? "tool", input: e.input, pending: true };
      byId.set(t.id, t);
      const last = out[out.length - 1];
      if (last?.kind === "tools") last.tools.push(t);
      else out.push({ kind: "tools", tools: [t] });
    } else if (e.type === "tool_result") {
      const t = byId.get(e.toolId ?? "");
      if (t) Object.assign(t, { result: e.result, isError: e.isError, pending: false });
      else {
        // Its call is not here (cut off as too old, or missed live): what it said still shows, as a tool of its own.
        const alone: ToolUI = { id: e.toolId ?? `result-${out.length}`, name: e.tool ?? "tool", result: e.result, isError: e.isError, pending: false };
        const last = out[out.length - 1];
        if (last?.kind === "tools") last.tools.push(alone);
        else out.push({ kind: "tools", tools: [alone] });
      }
    } else if ((e.type === "text" || e.type === "user" || e.type === "error") && e.text?.trim()) {
      out.push({ kind: e.type, text: e.text });
    }
  }
  return out;
}

// ---- a change that waits for a person (state held, D354) ----

/**
 * What a reader cannot see, or what reorders the line: control and format characters, tags and variation
 * selectors, odd spaces, a lone carriage return. The emoji selector stays where it follows an emoji.
 * One match is a run of the same character.
 */
// oxlint-disable-next-line no-misleading-character-class -- single code points on purpose, the emoji selector is only named here
const HIDDEN = /(\r(?!\n)|(?<!\p{Extended_Pictographic})\uFE0F|(?![ \n\t\r\uFE0F])[\p{Default_Ignorable_Code_Point}\p{Cc}\p{Cf}\p{Zl}\p{Zp}\p{Zs}\u2800])\1*/gu;

/**
 * Text split so that every odd part names a run of one hidden character ("U+202E", "U+FE01 × 5000"). Past max
 * runs the hidden characters are left out and counted (unmarked): thousands of marks would freeze the page.
 */
export function reveal(text: string, max = Infinity): { parts: string[]; hidden: number; unmarked: number } {
  const parts = [""];
  let hidden = 0;
  let unmarked = 0;
  let at = 0;
  for (const m of text.matchAll(HIDDEN)) {
    const c = m[1]!;
    const n = m[0].length / c.length;
    parts[parts.length - 1] += text.slice(at, m.index);
    at = m.index + m[0].length;
    hidden += n;
    if (parts.length > 2 * max) unmarked += n;
    else parts.push(`U+${c.codePointAt(0)!.toString(16).toUpperCase().padStart(4, "0")}${n > 1 ? ` × ${n}` : ""}`, "");
  }
  parts[parts.length - 1] += text.slice(at);
  return { parts, hidden, unmarked };
}

/** A file's path on one line, with nothing hidden in it. */
export const shownPath = (path: string) => shownKey(reveal(path).parts.join(""));

/** The id of the element that shows a task's waiting change. */
export const changeId = (t: CodingTask) => `held-${t.id}`;

/** Why a change waits, in plain words. */
export function whyHeld(h: TaskHold): string {
  const names = h.files.filter((f) => f.protected).map((f) => shownPath(f.path));
  const rest = names.length - 3;
  const named = `${names.slice(0, 3).join(", ")}${rest > 0 ? ` and ${rest} more` : ""}`;
  if (h.reason === "protected") return `It changes files that run in CI or configure Kild itself: ${named}. They can reach your secrets, so a person opens this pull request.`;
  const why =
    h.reason === "budget"
      ? "The month's budget ended before the agent said it was done, so this change may be incomplete."
      : "The change moved on: its files are not the ones shown before, and nothing was opened. These are the new files, read them again.";
  return names.length ? `${why} It changes files that can run in CI and reach your secrets: ${named}.` : why;
}

// How the server's message begins or ends when it only repeats whyHeld (core/coding: propose, release, keepWork).
const REPEATS = /^It changed files that run in CI|^The files changed after you read them/;
const BUDGET = /Its work so far is kept: read it/;

/** What the server adds to whyHeld: which budget ended, or why the pull request did not open last time. */
export function heldNote(t: CodingTask): { text: string; failed: boolean } | null {
  if (!t.message || REPEATS.test(t.message)) return null;
  return { text: t.message, failed: !BUDGET.test(t.message) };
}

// Pure parts of the coding view: what a state means and what can be done.
import type { SourceRepo } from "@/gen/api/types.gen";
import { shownKey } from "@/kv/logic";
import type { CodingTask, LoopEvent, TaskHold, TaskState } from "./api";

export const stateLabel: Record<TaskState, string> = {
  queued: "Queued",
  booting: "Starting sandbox",
  cloning: "Checking out",
  working: "Working",
  asking: "Needs your OK",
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
    case "asking":
      return "staged";
    case "queued":
      return "queued";
  }
  return "building";
}

export const terminal = (s: TaskState) => s === "done" || s === "failed" || s === "cancelled";
/** Booting a sandbox (loading.dev trace), versus the agent building (classic). */
export const booting = (s: TaskState) => s === "booting" || s === "cloning";
/** Not at rest: what is said now waits in line. */
export const busy = (s: TaskState) => s === "booting" || s === "cloning" || s === "working" || s === "asking" || s === "proposing" || s === "queued";

/** Why an action is unavailable (a reason string) or false when it can run. */
export function can(t: CodingTask): Record<"cancel" | "message" | "stop" | "propose" | "release", string | false> {
  const held = t.state === "held";
  const over = terminal(t.state) && "It already ended";
  return {
    cancel: over,
    message: t.headless ? "Headless tasks take no messages" : held ? "Its change waits for you: open the pull request or drop it" : over || (t.state === "proposing" && "Its pull request is being opened"),
    stop: t.headless ? "A headless task cannot go on after a stop: cancel it" : t.state === "working" || (t.state === "asking" && t.agent) ? false : "The agent is not at work",
    propose: held ? "Read the waiting change first, then open it from there" : t.headless ? "Headless tasks open their pull request themselves" : over || (t.state === "asking" ? "Answer its question first" : t.state !== "idle" ? "Wait until the agent is done" : !t.changed?.length ? "It changed no files yet" : false),
    release: held && t.hold ? false : "No change waits for you",
  };
}

const LONGEST = 20_000; // maxLength in core/coding

/** Why the agent does not get text: there is too much of it. Counted as the server counts, so an emoji is one. */
export function tooLong(text: string, what: "task" | "message"): string | undefined {
  const n = text.length > LONGEST ? [...text].length : 0;
  if (n <= LONGEST) return undefined;
  const rest = what === "task" ? "put the rest into a file of the repository" : "send it in parts";
  return `This has ${n.toLocaleString("en-US")} characters, and a ${what} may have ${LONGEST.toLocaleString("en-US")}. Cut it to what matters, or ${rest}.`;
}

/** Who does the work, in a few words: fx and its version, or Kild's own agent. */
export const agentLabel = (agent: string) => (agent === "kild" ? "Kild's agent" : agent);

/** At most so many events, the newest. What was said outlives what was done for it, as on the server (core/coding trim). */
function trim(list: LoopEvent[], max: number): LoopEvent[] {
  for (const goes of [(e: LoopEvent) => !!e.toolId || e.type === "turn", (e: LoopEvent) => e.type !== "user", () => true]) {
    let over = list.length - max;
    if (over > 0) list = list.filter((e) => !(over > 0 && goes(e) && over--));
  }
  return list;
}

/** Folds a live event into a transcript (consecutive text joins, like the server stores it). */
export function appendEvent(list: LoopEvent[], e: LoopEvent, max: number): LoopEvent[] {
  const last = list[list.length - 1];
  return trim(e.type === "text" && last?.type === "text" ? [...list.slice(0, -1), { ...last, text: (last.text ?? "") + (e.text ?? "") }] : [...list, e], max);
}

/** owner/name from what people paste, for what works with GitHub alone (dev boxes): URLs, git@ remotes, .git suffixes. */
export function repoOf(input: string): string {
  let s = input.trim().replace(/\.git$/, "").replace(/\/+$/, "");
  const ssh = /^[\w.-]+@[\w.-]+:(.+)$/.exec(s);
  if (ssh) s = ssh[1] ?? "";
  else s = s.replace(/^[a-z]+:\/\/[^/]+\//i, "");
  const parts = s.split("/").filter(Boolean);
  return parts.length >= 2 ? `${parts[parts.length - 2]}/${parts[parts.length - 1]}` : s;
}

/** What people paste, as host/owner/name: URLs, git@ remotes, .git suffixes. A name stays as it is. */
const plain = (s: string) =>
  s
    .trim()
    .toLowerCase()
    .replace(/^[a-z]+:\/\/(?:[^/@]*@)?/, "")
    .replace(/^[\w.-]+@([\w.-]+):/, "$1/")
    .replace(/[?#].*$/, "")
    .replace(/\/+$/, "")
    .replace(/\.git$/, "");

type Repo = Pick<SourceRepo, "fullName" | "webUrl" | "instanceId">;

/** The connected repository that a text names or links to, also with the address of a page inside it. source: the one picked, and no other then. */
export function knownRepo<T extends Repo>(text: string, repos: readonly T[], source?: string): T | undefined {
  const t = plain(text);
  if (!t) return undefined;
  const named = repos.filter((r) => r.fullName.toLowerCase() === t);
  return (
    (source ? named.find((r) => r.instanceId === source) : named[0]) ??
    // The longest: of group/sub and group/sub/lib, the second is meant.
    repos.filter((r) => r.webUrl && `${t}/`.startsWith(`${plain(r.webUrl)}/`)).toSorted((a, b) => b.fullName.length - a.fullName.length)[0]
  );
}

/** The repositories a text finds. For a name chosen already: that one, then all others. For its address: that one. */
export function findRepos<T extends Repo & { description?: string }>(text: string, repos: readonly T[], source?: string): T[] {
  const t = plain(text);
  if (!t) return [...repos];
  const known = knownRepo(text, repos, source);
  if (known) return known.fullName.toLowerCase() === t ? [known, ...repos.filter((r) => r !== known)] : [known];
  return repos.filter((r) => t.split(/\s+/).every((w) => `${r.fullName} ${r.description ?? ""}`.toLowerCase().includes(w)));
}

/** The host of a repository, when another source has one of the same name. */
export const twoHosts = (r: Repo | undefined, repos: readonly Repo[]): string | undefined =>
  r && repos.some((o) => o.instanceId !== r.instanceId && o.fullName.toLowerCase() === r.fullName.toLowerCase()) ? plain(r.webUrl ?? "").split("/")[0] || r.instanceId : undefined;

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

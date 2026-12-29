// Pure helpers of the Sandboxes tab: state tones and labels, the countdown,
// the timeout choices, the command history.
import { bootTime } from "@/lib/pull-format";
import type { StateTone } from "@/ui/status";
import type { Sandbox, SandboxState } from "./api";

export const stateLabel: Record<SandboxState, string> = {
  creating: "Booting",
  running: "Running",
  pausing: "Pausing",
  paused: "Paused",
  resuming: "Resuming",
  stopped: "Stopped",
  failed: "Failed",
  lost: "Lost",
};

export function sandboxTone(s: SandboxState): StateTone {
  switch (s) {
    case "running":
      return "live";
    case "creating":
    case "resuming":
      return "building";
    case "pausing":
      return "restarting";
    case "paused":
      return "queued";
    case "failed":
    case "lost":
      return "crashed";
    default:
      return "old";
  }
}

/** What a lost sandbox is, when the server gives no words of its own (D350). */
export const LOST = "Its node was removed from Kild without stopping it, so it may still run on that machine. To stop it, run there: sudo kild agent leave. Forget takes it off this list.";

/** Busy states draw a spinner: booting gets loading.dev's trace (CLAUDE.md), the others the classic one. */
export const busy = (s: SandboxState) => s === "creating" || s === "pausing" || s === "resuming";

/** Time left until the timeout, as "58m 12s", "2h 05m", or "timing out" once past. */
export function timeLeft(timeoutAt: string, now: number): { ms: number; text: string } {
  return leftText(Date.parse(timeoutAt) - now);
}

function leftText(ms: number): { ms: number; text: string } {
  if (!(ms > 0)) return { ms: 0, text: "timing out" };
  const s = Math.floor(ms / 1000);
  if (s < 60) return { ms, text: `${s}s` };
  const m = Math.floor(s / 60);
  if (m < 60) return { ms, text: `${m}m ${String(s % 60).padStart(2, "0")}s` };
  const h = Math.floor(m / 60);
  if (h < 48) return { ms, text: `${h}h ${String(m % 60).padStart(2, "0")}m` };
  return { ms, text: `${Math.floor(h / 24)}d ${h % 24}h` };
}

/** "15, 60, 240" → [15, 60, 240] minutes: positive, unique, sorted; bad entries are skipped. */
export function parseMinutes(s: string): number[] {
  const out = s
    .split(",")
    .map((x) => Number(x.trim()))
    .filter((n) => Number.isFinite(n) && n > 0);
  return [...new Set(out)].sort((a, b) => a - b);
}

/** 90 → "1h 30m", 15 → "15 min", 240 → "4 hours". */
export function minutesLabel(m: number): string {
  if (m < 60) return `${m} min`;
  if (m % 60 === 0) return m === 60 ? "1 hour" : `${m / 60} hours`;
  return `${Math.floor(m / 60)}h ${m % 60}m`;
}

/** What a sandbox can do now, with the reason when it can't (menus show disabled rows with it). */
export function can(s: Sandbox) {
  const no = (why: string) => why;
  const ended = s.state === "failed" || s.state === "stopped" ? no("Delete it and create another") : s.state === "lost" ? no("It is lost: only forgetting it is left") : false;
  return {
    pause: s.state === "running" ? (s.canCheckpoint ? false : no(`${s.backend} cannot checkpoint: use c/gvisor or c/microvm (sandbox.backend)`)) : no(`It is ${stateLabel[s.state].toLowerCase()}`),
    resume: s.state === "paused" ? false : no(s.state === "running" ? "It is already running" : `It is ${stateLabel[s.state].toLowerCase()}`),
    snapshot: s.metadata?.["kild.devbox"] ? no("A dev box has none: its owner's sign-ins are in it") : s.state === "running" ? (s.canCheckpoint ? false : no(`${s.backend} cannot checkpoint: use c/gvisor or c/microvm (sandbox.backend)`)) : no(s.state === "paused" ? "Resume it first" : `It is ${stateLabel[s.state].toLowerCase()}`),
    exec: s.state === "running" ? false : no(s.state === "paused" ? "Resume it first" : `It is ${stateLabel[s.state].toLowerCase()}`),
    extend: ended || (s.runForever ? no("It runs forever") : false),
    forever: ended || (Object.keys(s.metadata ?? {}).some((k) => k.startsWith("kild.")) ? no("Its dev box or coding task ends it") : false),
  } as const;
}

/** The server says why it started cold only when there was a template, and "it" in its words is that template. */
export const coldNote = (note: string) => `not from its template: ${note}`;

/** An image without its registry, path and digest: "ghcr.io/acme/boxes:alpine" is "boxes:alpine". */
export const imageName = (image: string) => image.replace(/(.)@.*$/, "$1").split("/").pop() || image;

/** How it last started, in words: "Started from a snapshot in 0.2 s". "" where its backend does not say. */
export function startWords(s: Pick<Sandbox, "startedFrom" | "startMs" | "startNote">): string {
  const time = s.startMs ? ` in ${bootTime(s.startMs)}` : "";
  switch (s.startedFrom) {
    case "snapshot":
      return `Started from a snapshot${time}`;
    case "pool":
      return `Started on a machine that was waiting${time}`;
    case "resume":
      return `Resumed from its own memory${time}`;
    case "cold":
      return `Started cold${time}${s.startNote ? `, ${coldNote(s.startNote)}` : ""}`;
  }
  return "";
}

/** The server refused to resume its memory and said that its files are all there (c/microvm, D359). */
export const filesRemain = (why: string | null | undefined) => /from its files instead/.test(why ?? "");

/** A command history: newest last, no repeats of the last entry, at most `max`. */
export function pushHistory(list: string[], cmd: string, max: number): string[] {
  const c = cmd.trim();
  if (!c || max <= 0) return list.slice(-Math.max(0, max));
  const next = list[list.length - 1] === c ? list : [...list, c];
  return next.slice(-max);
}

/** Keeps the last `max` characters of output, cut at a line start when it can. */
export function clip(text: string, max: number): string {
  if (text.length <= max) return text;
  const cut = text.slice(text.length - max);
  const nl = cut.indexOf("\n");
  return nl >= 0 && nl < 200 ? cut.slice(nl + 1) : cut;
}

/**
 * A backend's message as prose and the commands it quotes in backticks, so a
 * command gets its own line and copy button. Only quotes with a space are
 * commands: `sandbox.command` and other names stay in the prose.
 */
export function messageParts(text: string): { text: string; command?: true }[] {
  const out: { text: string; command?: true }[] = [];
  let prose = "";
  const flush = () => {
    // After a command, the sentence's own ". " or ": " would start the line.
    const t = (out.length ? prose.replace(/^[\s.,;:]+/, "") : prose).trim();
    if (t) out.push({ text: t });
    prose = "";
  };
  const bits = text.split("`");
  bits.forEach((bit, i) => {
    const quoted = i % 2 === 1 && i < bits.length - 1; // an odd bit with no closing backtick is prose
    if (quoted && /\s/.test(bit.trim())) {
      flush();
      out.push({ text: bit.trim(), command: true });
    } else prose += i % 2 === 1 ? "`" + bit + (quoted ? "`" : "") : bit;
  });
  flush();
  return out;
}

/**
 * A sandbox's time left at `now` (D151): it counts down only while its timer ticks; otherwise
 * it stands at what is left, with why ("Terminal attached", "Held, resumes after 1 hour
 * without requests"). An older server without a timer always ticks.
 */
export function sandboxLeft(s: Pick<Sandbox, "timeoutAt" | "timer"> & { runForever?: boolean }, now: number): { ms: number; text: string; why?: string } {
  if (s.runForever) return { ms: Infinity, text: "Forever", why: "No timeout, until you delete it" };
  const t = s.timer;
  if (!t || t.state === "ticking") return timeLeft(s.timeoutAt, now);
  const why =
    t.state === "terminal" ? "Terminal attached" : t.state === "held" ? `Held, resumes after ${minutesLabel(Math.max(1, Math.round(t.holdIdleMs / 60_000)))} without requests` : "Paused";
  return { ...leftText(t.leftMs), why };
}

/** "Added 10 min" or, past sandbox.extra_max, what was really added. */
export function addedLabel(r: { addedMs: number; clipped: boolean; maxMs: number }, asked: number): string {
  const added = minutesLabel(Math.round(r.addedMs / 60_000));
  if (!r.clipped) return `Added ${minutesLabel(asked)}`;
  const most = minutesLabel(Math.round(r.maxMs / 60_000));
  return r.addedMs > 0 ? `Added ${added}, not ${minutesLabel(asked)}: added time stops at ${most} (sandbox.extra_max)` : `Nothing added: it already has the most added time, ${most} (sandbox.extra_max)`;
}

/** Base and added time left at `now`: added time runs down first (D151). Relative to timeoutAt, so clock skew cancels out. */
export function timeSplit(s: Pick<Sandbox, "timeoutAt" | "timer">, now: number): { baseMs: number; extraMs: number } | undefined {
  const t = s.timer;
  if (!t) return undefined;
  const left = sandboxLeft(s, now).ms;
  const used = Math.max(0, t.leftMs - left);
  const extraMs = Math.max(0, t.extraLeftMs - used);
  return { baseMs: Math.max(0, left - extraMs), extraMs };
}

/** "20m 00s"; "0s" when none is left. */
export const spanText = (ms: number) => (ms > 0 ? leftText(ms).text : "0s");

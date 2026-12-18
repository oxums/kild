// Pure helpers of the Sandboxes tab: state tones and labels, the countdown,
// the timeout choices, the command history.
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
      return "crashed";
    default:
      return "old";
  }
}

/** Busy states draw a spinner: booting gets loading.dev's trace (CLAUDE.md), the others the classic one. */
export const busy = (s: SandboxState) => s === "creating" || s === "pausing" || s === "resuming";

/** Time left until the timeout, as "58m 12s", "2h 05m", or "timing out" once past. */
export function timeLeft(timeoutAt: string, now: number): { ms: number; text: string } {
  const ms = Date.parse(timeoutAt) - now;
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
  return {
    pause: s.state === "running" ? (s.canCheckpoint ? false : no(`${s.backend} cannot checkpoint: use c/gvisor (sandbox.backend)`)) : no(`It is ${stateLabel[s.state].toLowerCase()}`),
    resume: s.state === "paused" ? false : no(s.state === "running" ? "It is already running" : `It is ${stateLabel[s.state].toLowerCase()}`),
    snapshot: s.state === "running" ? (s.canCheckpoint ? false : no(`${s.backend} cannot checkpoint: use c/gvisor`)) : no(s.state === "paused" ? "Resume it first" : `It is ${stateLabel[s.state].toLowerCase()}`),
    exec: s.state === "running" ? false : no(s.state === "paused" ? "Resume it first" : `It is ${stateLabel[s.state].toLowerCase()}`),
    extend: s.state === "failed" || s.state === "stopped" ? no("Delete it and create another") : false,
  } as const;
}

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

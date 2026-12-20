// Pure helpers for secret rotation (D205): the age badge's text, the five
// visual steps of a run (Create, Switch, Redeploy, Verify, Retire old) read
// from the server's finer steps, the interval presets setting, the cross
// service reference and what a cancel would do at each point.
import type { Rotator, RunView } from "./api";

// ---- age ----

/**
 * An age in at most 5 characters so the badge's fixed slot never moves:
 * "<1d", "12d", "8mo", "3y"; atLeast (the history read ended first) adds "≥".
 */
export function ageLabel(days: number, atLeast = false): string {
  const d = Math.max(0, Math.floor(Number.isFinite(days) ? days : 0));
  const core = d < 1 ? "<1d" : d < 60 ? `${d}d` : d < 730 ? `${Math.floor(d / 30.44)}mo` : `${Math.floor(d / 365.25)}y`;
  return atLeast && d >= 1 ? `≥${core}` : core;
}

/** A day count in words: "1 day", "90 days". */
export const daysWords = (n: number) => `${n} ${n === 1 ? "day" : "days"}`;

// ---- interval presets ----

/** ui.rotation.interval_presets' default, in days. */
export const DEFAULT_INTERVALS = "30,60,90,180,365";

/** "30,60,90" (a trailing d is fine) as whole days, in order, without repeats; nothing valid: the fallback. */
export function parseIntervals(text: string | null | undefined, fallback = DEFAULT_INTERVALS): number[] {
  const read = (t: string) => {
    const out: number[] = [];
    for (const raw of t.split(",")) {
      const m = /^\s*(\d{1,5})\s*d?\s*$/i.exec(raw);
      const n = m ? Number(m[1]) : 0;
      if (n > 0 && !out.includes(n)) out.push(n);
    }
    return out;
  };
  const got = read(text ?? "");
  return got.length ? got : read(fallback);
}

/** A preset's short label: "30d", "1y" for 365. */
export const intervalLabel = (days: number) => (days % 365 === 0 ? `${days / 365}y` : `${days}d`);

// ---- references ----

/** The reference other services write to read this value: ${{ Postgres.POSTGRES_PASSWORD }} or ${{ shared.API_KEY }}. */
export function referenceOf(owner: string, ownerName: string, name: string): string {
  return `\${{ ${owner === "shared" ? "shared" : ownerName}.${name} }}`;
}

// ---- rotators ----

/** The rotator a variable with none configured starts with: database for a password on a database, else random. */
export function defaultRotator(name: string, ownerKind: string | undefined): Rotator {
  return ownerKind === "database" && /PASSWORD$/i.test(name) ? "database" : "random";
}

/** The login variable the server assumes when none is set (core/domain VariableRotation.UserVar). */
export function defaultUserVar(name: string): string {
  if (/_ROOT_PASSWORD$/i.test(name)) return "root";
  return /PASSWORD/i.test(name) ? name.replace(/PASSWORD/i, "USER") : `${name}_USER`;
}

// ---- runs ----

export const ENDED = new Set<RunView["state"]>(["succeeded", "failed", "rolled-back", "cancelled"]);
export const isActive = (r: Pick<RunView, "state"> | undefined | null) => !!r && !ENDED.has(r.state);

export type VisualKey = "create" | "switch" | "redeploy" | "verify" | "retire";
export type VisualState = "pending" | "active" | "waiting" | "done" | "failed" | "cancelled";

export interface VisualStep {
  key: VisualKey;
  label: string;
  state: VisualState;
  /** Redeploy: the wave running now (1-based) of all waves. */
  wave?: { n: number; m: number };
}

const VISUAL: { key: VisualKey; label: string }[] = [
  { key: "create", label: "Create" },
  { key: "switch", label: "Switch" },
  { key: "redeploy", label: "Redeploy" },
  { key: "verify", label: "Verify" },
  { key: "retire", label: "Retire old" },
];

const FORWARD = new Set(["create", "set", "test", "switch", "verify", "finish"]);

/**
 * Which visual step a server step is. The server's verify covers redeploying
 * each wave and checking it runs healthy; the last wave has nothing left to
 * deploy, so it reads as Verify, earlier ones as Redeploy.
 */
export function phaseOf(step: string, r: Pick<RunView, "wave" | "waves">): number {
  switch (step) {
    case "create":
    case "set":
    case "test":
      return 0;
    case "switch":
      return 1;
    case "verify": {
      const m = r.waves?.length ?? 0;
      return m > 1 && r.wave < m - 1 ? 2 : 3;
    }
    case "finish":
      return 4;
    default:
      return -1;
  }
}

/** Where a run stopped or is undoing from: the last failed forward step in its log, else the last forward step. */
function stoppedAt(r: RunView): number {
  const log = (r.steps ?? []).filter((s) => FORWARD.has(s.step));
  const failed = log.findLast((s) => s.state === "failed");
  const at = failed ?? log.at(-1);
  if (at) return phaseOf(at.step, r);
  return r.step === "rollback" ? 3 : 0;
}

/** The five steps of the stepper, from a run as the server reports it. */
export function stepperOf(r: RunView): VisualStep[] {
  const m = r.waves?.length ?? 0;
  const wave = m > 0 ? { n: Math.min(r.wave + 1, m), m } : undefined;
  const out = (idx: number, at: VisualState, after: VisualState = "pending") =>
    VISUAL.map((v, i) => ({ ...v, state: i < idx ? "done" : i === idx ? at : after, ...(v.key === "redeploy" && wave ? { wave } : {}) }) as VisualStep);

  if (r.state === "succeeded") {
    // Cancelled while waiting to retire: it ends well, but the old value was left valid.
    return out(4, r.cancelAsked ? "cancelled" : "done");
  }
  if (FORWARD.has(r.step) && (r.state === "running" || r.state === "waiting")) return out(phaseOf(r.step, r), r.state === "waiting" ? "waiting" : "active");
  // undo, rollback, or an ended run: the step it stopped at.
  const stopped = r.cancelAsked || r.state === "cancelled" ? "cancelled" : "failed";
  return out(stoppedAt(r), stopped);
}

/** The server step in words, for the tooltip of a running rotation. */
export function stepWords(r: RunView): string {
  if (r.step === "undo") return "taking back the new value";
  if (r.step === "rollback") return "putting the old value back";
  const s = stepperOf(r).find((v) => v.state === "active" || v.state === "waiting");
  if (!s) return r.state;
  if (s.key === "redeploy" && s.wave) return `redeploying, wave ${s.wave.n} of ${s.wave.m}`;
  return s.state === "waiting" ? `waiting at ${s.label.toLowerCase()}` : s.label.toLowerCase();
}

/** Why Cancel is not possible now, or false. */
export function cancelBlocked(r: RunView): string | false {
  if (!isActive(r)) return "The rotation already ended";
  if (r.step === "undo" || r.step === "rollback") return "It is already undoing itself";
  if (r.cancelAsked) return "Cancel already asked for: it stops at the next safe point";
  return false;
}

/** What cancelling does at the run's current point (the server's rules, core/rotation step). */
export function cancelNote(r: RunView): string {
  if (r.step === "finish") return "Every service already uses the new value. The old value stays valid until the next rotation instead of being retired.";
  if (r.step === "verify" || (r.step === "switch" && r.switchedAt)) return "The old value is put back and the services that already redeployed redeploy again with it.";
  return "Nothing has changed yet: the new value is dropped and every service keeps the current one.";
}

/** A run's length in short words: "42s", "3m 05s", "2h 10m", "1d 4h". Running runs count to now. */
export function runDuration(r: Pick<RunView, "createdAt" | "finishedAt">, now = Date.now()): string {
  const end = r.finishedAt ? Date.parse(r.finishedAt) : now;
  const s = Math.max(0, Math.round((end - Date.parse(r.createdAt)) / 1000));
  if (!Number.isFinite(s)) return "";
  const pad = (n: number) => String(n).padStart(2, "0");
  if (s < 60) return `${s}s`;
  if (s < 3600) return `${Math.floor(s / 60)}m ${pad(s % 60)}s`;
  if (s < 86_400) return `${Math.floor(s / 3600)}h ${pad(Math.floor((s % 3600) / 60))}m`;
  return `${Math.floor(s / 86_400)}d ${Math.floor((s % 86_400) / 3600)}h`;
}

export const STATE_LABEL: Record<RunView["state"], string> = {
  running: "Running",
  waiting: "Waiting",
  succeeded: "Rotated",
  failed: "Failed",
  "rolled-back": "Rolled back",
  cancelled: "Cancelled",
};

export const ROTATOR_HELP: Record<Rotator, string> = {
  random: "Kild makes a new random value. Anything signed or encrypted with the old one stops working.",
  database: "Kild changes the login's password in the database, with a second login so nothing drops.",
  hook: "Your webhook or function makes the new value and puts it in place; Kild switches and redeploys.",
};

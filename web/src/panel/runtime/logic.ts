// When Run now, Sleep now and Wake now are possible, and why not (the reason
// is shown on the disabled menu entry, palette row and button).
import type { DeploymentState, Resource } from "@/api/types";
import { heldByGroup } from "@/data/ha/parts";
import { isWakingMessage } from "@/lib/wake";
import { stateLabel } from "@/ui/status";

/** The service's cron schedule, or "" when it runs always-on. */
export const scheduleOf = (r: Resource | undefined): string => {
  const s = r?.config?.cronSchedule;
  return typeof s === "string" ? s.trim() : "";
};

export const isCron = (r: Resource | undefined) => r?.kind === "service" && !!scheduleOf(r);

/** Sleeping, and a wake is under way (the server's "Waking up: …" message, or ours while Wake now waits). */
export const isWaking = (r: Resource | undefined) => isWakingMessage(r?.status?.state, r?.status?.message);

/** A status message after the word the strip shows itself: "Sleeping: no traffic" gives ": no traffic.", another text all of it after a colon. */
export function restOf(message: string | undefined, lead: string): string {
  const m = (message ?? "").trim();
  const rest = m.toLowerCase().startsWith(lead.toLowerCase()) ? m.slice(lead.length) : m && `: ${m}`;
  return /[.!?]$/.test(rest) ? rest : `${rest}.`;
}

export function cannotRunCron(r: Resource | undefined): string | false {
  if (!r) return "Select a service first";
  if (!isCron(r)) return "Not a cron job: set a schedule in Settings › Schedule";
  if (!r.status) return "Deploy it first: a run uses the deployed image";
  return false;
}

export function cannotSleep(r: Resource | undefined): string | false {
  if (!r) return "Select a service first";
  if (r.kind !== "service") return "Only services can sleep";
  if (r.ha) return heldByGroup(r);
  if (isCron(r)) return "A cron job has no process to put to sleep: it only runs on its schedule";
  const s = r.status;
  if (!s) return "Not deployed yet";
  if (s.state === "sleeping") return "Already sleeping";
  if (s.restarting) return "Wait for the restart to finish";
  if (s.state !== "active") return `Only a running service can sleep (this one is ${stateLabel(s.state).replace(/…$/, "").toLowerCase()})`;
  return false;
}

export function cannotWake(r: Resource | undefined): string | false {
  if (!r) return "Select a service first";
  if (r.status?.state !== "sleeping") return "It isn't sleeping";
  if (isWaking(r)) return "Already waking up";
  return false;
}

// ---- pause / resume (a service or function stopped by hand; only Resume starts it) ----

const pausable = (r: Resource) => r.kind === "service" || r.kind === "function";

/** Paused, and a resume is under way (ours, "Resuming: …", while Resume waits for it to serve). */
export const isResuming = (r: Resource | undefined) => r?.status?.state === "paused" && /^resuming/i.test(r.status.message ?? "");

export function cannotPause(r: Resource | undefined): string | false {
  if (!r) return "Select a service first";
  if (!pausable(r)) return "Only services and functions can be paused";
  if (r.ha) return heldByGroup(r);
  if (isCron(r)) return "A cron job has no process to pause: it only runs on its schedule";
  const s = r.status;
  if (!s) return "Not deployed yet";
  if (s.state === "paused") return "Already paused";
  if (s.restarting) return "Wait for the restart to finish";
  if (s.state !== "active" && s.state !== "sleeping") return `Only a running service can be paused (this one is ${stateLabel(s.state).replace(/…$/, "").toLowerCase()})`;
  return false;
}

export function cannotResume(r: Resource | undefined): string | false {
  if (!r) return "Select a service first";
  if (!pausable(r)) return "Only services and functions can be paused";
  if (r.status?.state !== "paused") return "It isn't paused";
  if (isResuming(r)) return "Already resuming";
  return false;
}

/** Which of Pause or Resume a deployment offers (sheet button, card menu), or none when it never served. */
export function pauseModeOf(state: DeploymentState): "pause" | "resume" | null {
  if (state === "paused") return "resume";
  return state === "active" || state === "sleeping" ? "pause" : null;
}

/**
 * The deployment sheet's Pause/Resume button for `d`: Resume on the paused deployment,
 * Pause on the serving one, a disabled Pause (with why) on any other; none for kinds
 * that can't pause (databases, cron jobs).
 */
export function pauseButtonOf(d: { state: DeploymentState }, r: Resource | undefined): { mode: "pause" | "resume"; disabled: string | false } | null {
  if (!r || !pausable(r) || isCron(r)) return null;
  const mode = pauseModeOf(d.state);
  // Resume asks the server only about the resource: a deploy that landed paused is resumable too.
  if (mode === "resume") return { mode, disabled: isResuming(r) ? "Already resuming" : false };
  if (mode === "pause") return { mode, disabled: cannotPause(r) };
  return { mode: "pause", disabled: "Only the live deployment can be paused" };
}

/** The sheet's paused callout: the server's "Paused by …" (or why a deploy landed paused), and that new deploys stay paused. A machine is off instead. */
export function pausedNote(message?: string, machine = false): string {
  const m = message?.trim().replace(/\.?$/, ".") || (machine ? "The machine is off." : "Paused.");
  if (/resume it|start it/i.test(m)) return m;
  return machine ? `${m} It stays off, also after a new deployment, until you start it.` : `${m} It serves a “Paused” page, and new deploys stay paused until you resume.`;
}

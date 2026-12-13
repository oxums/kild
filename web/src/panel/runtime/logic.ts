// When Run now, Sleep now and Wake now are possible, and why not (the reason
// is shown on the disabled menu entry, palette row and button).
import type { Resource } from "@/api/types";
import { stateLabel } from "@/ui/status";

/** The service's cron schedule, or "" when it runs always-on. */
export const scheduleOf = (r: Resource | undefined): string => {
  const s = r?.config?.cronSchedule;
  return typeof s === "string" ? s.trim() : "";
};

export const isCron = (r: Resource | undefined) => r?.kind === "service" && !!scheduleOf(r);

/** Sleeping, and a wake is under way (the server's "Waking up: …" message, or ours while Wake now waits). */
export const isWaking = (r: Resource | undefined) => r?.status?.state === "sleeping" && /^waking/i.test(r.status.message ?? "");

export function cannotRunCron(r: Resource | undefined): string | false {
  if (!r) return "Select a service first";
  if (!isCron(r)) return "Not a cron job: set a schedule in Settings › Schedule";
  if (!r.status) return "Deploy it first: a run uses the deployed image";
  return false;
}

export function cannotSleep(r: Resource | undefined): string | false {
  if (!r) return "Select a service first";
  if (r.kind !== "service") return "Only services can sleep";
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

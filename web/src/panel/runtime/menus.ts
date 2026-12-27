// The service node's runtime entries, by its state: Run now on a schedule
// (with Cron runs), Wake now while it sleeps, Resume while paused, else Sleep
// now and Pause. A function has Pause or Resume only.
import { actionItem } from "@/actions/registry";
import { qk } from "@/api/queries";
import type { Deployment, EnvironmentView, Resource } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import type { MenuEntry } from "@/ui/menu-types";
import { isCron, pauseModeOf } from "./logic";

const find = (envId: string, id: string) => queryClient.getQueryData<EnvironmentView>(qk.env(envId))?.resources.find((x) => x.id === id);

export function runtimeMenu(envId: string, id: string): MenuEntry[] {
  const r = find(envId, id);
  if (r?.kind !== "service" && r?.kind !== "function") return [];
  const t = { targets: [id] };
  if (isCron(r)) return [actionItem("service.runCron", t, "Run now"), actionItem("service.cronRuns", t, "Cron runs")];
  if (r.kind === "function" || r.status?.state === "paused") return [pauseItem(envId, r)];
  return r.status?.state === "sleeping" ? [actionItem("service.wake", t, "Wake now")] : [actionItem("service.sleep", t, "Sleep now"), pauseItem(envId, r)];
}

/** Pause, or Resume while paused (disabled with the reason when neither applies). */
export function pauseItem(envId: string, r: Resource): MenuEntry {
  const c = { envId, targets: [r.id] };
  return r.status?.state === "paused" ? actionItem("service.resume", c, "Resume") : actionItem("service.pause", c, "Pause");
}

/** A deployment card's Pause or Resume (a machine's Stop or Start): only on the deployment that serves (or is paused). */
export function pauseMenu(envId: string, d: Deployment): MenuEntry[] {
  const mode = pauseModeOf(d.state);
  if (!mode) return [];
  const c = { envId, targets: [d.resourceId] };
  if (find(envId, d.resourceId)?.kind === "vm") return [actionItem(mode === "resume" ? "vm.start" : "vm.stop", c)];
  return [mode === "resume" ? actionItem("service.resume", c, "Resume") : actionItem("service.pause", c, "Pause")];
}

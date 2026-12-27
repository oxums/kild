// The service node's runtime entries: Run now (disabled with the reason on an
// always-on service, so the feature is discoverable), Cron runs for scheduled
// services, Sleep now or Wake now, and Pause or Resume, whichever applies.
// Functions get Pause or Resume only.
import { actionItem } from "@/actions/registry";
import { qk } from "@/api/queries";
import type { Deployment, EnvironmentView, Resource } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import type { MenuEntry } from "@/ui/menu-types";
import { isCron, pauseModeOf } from "./logic";

const find = (envId: string, id: string) => queryClient.getQueryData<EnvironmentView>(qk.env(envId))?.resources.find((x) => x.id === id);

export function runtimeMenu(envId: string, id: string): MenuEntry[] {
  const r = find(envId, id);
  if (r?.kind === "function") return [pauseItem(envId, r)];
  if (r?.kind !== "service") return [];
  const t = { targets: [id] };
  return [
    actionItem("service.runCron", t, "Run now"),
    ...(isCron(r) ? [actionItem("service.cronRuns", t, "Cron runs")] : []),
    r.status?.state === "sleeping" ? actionItem("service.wake", t, "Wake now") : actionItem("service.sleep", t, "Sleep now"),
    ...(isCron(r) ? [] : [pauseItem(envId, r)]),
  ];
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

// The service node's runtime entries: Run now (disabled with the reason on an
// always-on service, so the feature is discoverable), Cron runs for scheduled
// services, and Sleep now or Wake now, whichever applies.
import { actionItem } from "@/actions/registry";
import { qk } from "@/api/queries";
import type { EnvironmentView } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import type { MenuEntry } from "@/ui/menu-types";
import { isCron } from "./logic";

export function runtimeMenu(envId: string, id: string): MenuEntry[] {
  const r = queryClient.getQueryData<EnvironmentView>(qk.env(envId))?.resources.find((x) => x.id === id);
  if (r?.kind !== "service") return [];
  const t = { targets: [id] };
  return [
    actionItem("service.runCron", t, "Run now"),
    ...(isCron(r) ? [actionItem("service.cronRuns", t, "Cron runs")] : []),
    r.status?.state === "sleeping" ? actionItem("service.wake", t, "Wake now") : actionItem("service.sleep", t, "Sleep now"),
  ];
}

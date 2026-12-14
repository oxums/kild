// Router actions for the palette and shortcuts (registered from shell/actions.ts):
// open the certificates page, and switch maintenance mode for the selected service.
import { Construction, ShieldCheck } from "lucide-react";
import { registerActions, type ActionCtx } from "@/actions/registry";
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";
import { errorText } from "@/panel/ops";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { routerApi, type MaintenanceView } from "./api";

const needProject = (c: ActionCtx) => (c.projectId ? false : "Open a project first");
const one = (c: ActionCtx) => (c.targets.length === 1 ? false : "Select one service");

async function toggleMaintenance(id: string) {
  const cur = await routerApi.maintenance(id);
  const on = !cur.enabled;
  if (on && !(await confirm({ title: "Put this service into maintenance?", body: "Visitors outside its bypass list get the maintenance page (503) instead of the app, starting now.", confirmLabel: "Start maintenance", danger: true })))
    return;
  try {
    const v = await routerApi.setMaintenance(id, { ...cur, enabled: on, startsAt: on ? undefined : cur.startsAt }, true);
    queryClient.setQueryData<MaintenanceView>(["router.maintenance", id], v);
    toast({ tone: "success", title: on ? "Maintenance is on" : "Maintenance is off" });
  } catch (e) {
    toast({ tone: "danger", title: "Couldn't change maintenance mode", description: errorText(e) });
  }
}

registerActions([
  {
    id: "nav.certificates",
    title: "Certificates and error pages",
    group: "Navigate",
    icon: ShieldCheck,
    keywords: ["tls", "ssl", "https", "upload certificate", "csr", "signing request", "custom error page", "502", "maintenance page"],
    disabled: needProject,
    run: (c) => void router.navigate({ to: "/p/$projectId/certificates", params: { projectId: c.projectId! } }),
  },
  {
    id: "service.maintenance",
    title: "Switch maintenance mode…",
    group: "Service",
    icon: Construction,
    keywords: ["maintenance", "offline", "503", "downtime", "router"],
    when: (c) => c.targets.length > 0,
    disabled: one,
    run: (c) => toggleMaintenance(c.targets[0]!),
  },
]);

// Router actions for the palette and shortcuts (registered from shell/actions.ts):
// open the certificates page, switch maintenance mode for the selected service,
// and open it past the maintenance page as a team member (D66).
import { Construction, DoorOpen, Shield, ShieldCheck } from "lucide-react";
import { registerActions, type ActionCtx } from "@/actions/registry";
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";
import { canvasHandle } from "@/canvas/handle";
import { errorText } from "@/panel/ops";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { routerApi, toMaintenance, type MaintenanceView } from "./api";
import { maintenanceKey, openAsTeamMember, teamOpenBlocked } from "./teamLink";

const needProject = (c: ActionCtx) => (c.projectId ? false : "Open a project first");
const one = (c: ActionCtx) => (c.targets.length === 1 ? false : "Select one service");

async function toggleMaintenance(id: string) {
  const cur = await routerApi.maintenance(id);
  const on = !cur.enabled;
  if (on && !(await confirm({ title: "Put this service into maintenance?", body: "Visitors outside its bypass list get the maintenance page (503) instead of the app, starting now.", confirmLabel: "Start maintenance", danger: true })))
    return;
  try {
    const v = await routerApi.setMaintenance(id, { ...toMaintenance(cur), enabled: on, startsAt: on ? undefined : cur.startsAt }, true);
    queryClient.setQueryData<MaintenanceView>(maintenanceKey(id), v);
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
    id: "service.waf",
    title: "WAF: managed firewall rules",
    group: "Service",
    icon: Shield,
    keywords: ["waf", "firewall", "owasp", "core rule set", "sql injection", "xss", "block attacks", "exclusion"],
    disabled: one,
    run: (c) => canvasHandle.get()?.openResource(c.targets[0]!, "waf"),
  },
  {
    id: "service.maintenance",
    title: (c) => (c.targets.length === 1 && queryClient.getQueryData<MaintenanceView>(maintenanceKey(c.targets[0]!))?.enabled ? "Switch maintenance off" : "Switch maintenance mode…"),
    group: "Service",
    icon: Construction,
    keywords: ["maintenance", "offline", "503", "downtime", "router"],
    when: (c) => c.targets.length > 0,
    disabled: one,
    run: (c) => toggleMaintenance(c.targets[0]!),
  },
  {
    id: "service.maintenanceOpen",
    title: "Open as team member",
    group: "Service",
    icon: DoorOpen,
    keywords: ["maintenance", "bypass", "team", "preview", "get through", "503"],
    // Palette: only while the service is known to be in maintenance.
    when: (c) => c.targets.length === 1 && !!queryClient.getQueryData<MaintenanceView>(maintenanceKey(c.targets[0]!))?.enabled,
    disabled: (c) => one(c) || teamOpenBlocked(c.targets[0]!),
    run: (c) => openAsTeamMember(c.targets[0]!),
  },
]);

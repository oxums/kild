// Dashboard actions for the palette and the service menu. Registered from
// shell/actions.ts.
import { LayoutDashboard } from "lucide-react";
import { registerActions, type ActionCtx } from "@/actions/registry";
import { router } from "@/app/router";

const needProject = (c: ActionCtx) => (c.projectId ? false : "Open a project first");

registerActions([
  {
    id: "nav.dashboards",
    title: "Dashboards",
    group: "Navigate",
    icon: LayoutDashboard,
    keywords: ["charts", "graphs", "panels", "overview", "metrics", "grafana"],
    disabled: needProject,
    run: (c) =>
      void (c.envId
        ? router.navigate({ to: "/p/$projectId/e/$envId/metrics", params: { projectId: c.projectId!, envId: c.envId }, search: { section: "dashboards" } })
        : router.navigate({ to: "/p/$projectId/dashboards", params: { projectId: c.projectId! } })),
  },
  {
    id: "service.dashboard",
    title: "Dashboard",
    group: "Service",
    icon: LayoutDashboard,
    keywords: ["charts", "graphs", "overview"],
    disabled: (c) => (!c.projectId ? "Open a project first" : c.targets.length !== 1 ? "Pick one service" : false),
    run: (c) => void router.navigate({ to: "/p/$projectId/dashboards/$dashboardId", params: { projectId: c.projectId!, dashboardId: `builtin-service-${c.targets[0]}` }, search: { env: c.envId } }),
  },
]);

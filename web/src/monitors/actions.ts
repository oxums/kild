// Monitor actions for the palette and the service menu. Registered from
// shell/actions.ts.
import { Bell, BellPlus } from "lucide-react";
import { registerActions, type ActionCtx } from "@/actions/registry";
import { router } from "@/app/router";

const needProject = (c: ActionCtx) => (c.projectId ? false : "Open a project first");

registerActions([
  {
    id: "nav.monitors",
    title: "Monitors",
    group: "Navigate",
    icon: Bell,
    keywords: ["alerts", "alerting", "firing", "uptime", "thresholds", "on call", "silence"],
    disabled: needProject,
    run: (c) => void router.navigate({ to: "/p/$projectId/monitors", params: { projectId: c.projectId! }, search: { env: c.envId } }),
  },
  {
    id: "monitors.new",
    title: "New monitor…",
    group: "Monitors",
    icon: BellPlus,
    keywords: ["alert", "create", "threshold", "uptime", "error spike"],
    disabled: needProject,
    run: (c) => void router.navigate({ to: "/p/$projectId/monitors", params: { projectId: c.projectId! }, search: { new: "metric", env: c.envId } }),
  },
  {
    id: "service.newMonitor",
    title: "New monitor…",
    group: "Service",
    icon: BellPlus,
    keywords: ["alert", "threshold"],
    disabled: (c) => (!c.projectId ? "Open a project first" : c.targets.length !== 1 ? "Pick one service" : false),
    run: (c) => void router.navigate({ to: "/p/$projectId/monitors", params: { projectId: c.projectId! }, search: { new: "metric", service: c.targets[0], env: c.envId } }),
  },
]);

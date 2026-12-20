// Right-sizing and capacity actions (D214). Imported once by shell/actions.ts.
import { Gauge, Server } from "lucide-react";
import { registerActions } from "@/actions/registry";
import { router } from "@/app/router";

registerActions([
  {
    id: "nav.capacity",
    title: "Open capacity",
    group: "Navigate",
    icon: Server,
    keywords: ["nodes", "memory", "cpu", "disk", "fit", "forecast", "overcommit", "planner"],
    run: () => void router.navigate({ to: "/capacity" }),
  },
  {
    id: "nav.rightsizing",
    title: "Show right-sizing suggestions",
    group: "Navigate",
    icon: Gauge,
    keywords: ["right-size", "rightsizing", "limits", "memory", "cpu", "replicas", "sleep", "suggestions", "save"],
    disabled: (c) => (c.projectId && c.envId ? false : "Open an environment first"),
    run: (c) => void router.navigate({ to: "/p/$projectId/e/$envId/metrics", params: { projectId: c.projectId!, envId: c.envId! }, search: { svc: "*" } }), // "*": scroll to the section, open no row
  },
]);

// Palette and keyboard: nav.errors, a service's own errors (D375), and how it
// takes those of SDKs (D384).
import { Bug, Plug } from "lucide-react";
import { registerActions, type ActionCtx } from "@/actions/registry";
import { router } from "@/app/router";
import { canvasHandle } from "@/canvas/handle";
import { getPanel } from "@/panel/panel-store";
import { queryClient } from "@/app/queryClient";
import { envQuery } from "@/api/queries";
import { RUNS } from "./sdk";
import { openSdk } from "./sdk-store";

const runs = (c: ActionCtx) => c.targets.length === 1 && !!c.envId && RUNS.has(queryClient.getQueryData(envQuery(c.envId).queryKey)?.resources.find((r) => r.id === c.targets[0])?.kind ?? "");
const needProject = (c: ActionCtx) => (c.projectId ? false : "Open a project first");
const keywords = ["error", "errors", "exception", "stack trace", "crash", "issue", "bug", "sentry"];

registerActions([
  {
    id: "nav.errors",
    title: "Go to errors",
    group: "Navigate",
    icon: Bug,
    shortcut: ["g", "e"],
    keywords,
    disabled: needProject,
    run: (c) => void router.navigate({ to: "/p/$projectId/errors", params: { projectId: c.projectId! }, search: {} }),
  },
  {
    id: "service.errors",
    title: "Errors of this service",
    group: "Service",
    icon: Bug,
    keywords,
    disabled: (c) => (c.targets.length === 1 ? false : "Select one service on the canvas first"),
    run: (c) => canvasHandle.get()?.openResource(c.targets[0]!, "errors"),
  },
  {
    id: "service.errors.sdk",
    title: "Errors from SDKs…",
    group: "Service",
    icon: Plug,
    keywords: ["sentry", "dsn", "browser errors", "source maps", "frontend", ...keywords],
    disabled: (c) => (runs(c) ? false : "Select one service that runs code of yours on the canvas first"),
    run: (c) => {
      canvasHandle.get()?.openResource(c.targets[0]!, "errors");
      openSdk({ envId: c.envId!, serviceId: c.targets[0]! });
    },
  },
  {
    id: "panel.tab.errors",
    title: "Show errors",
    group: "Panel",
    icon: Bug,
    keywords,
    when: () => !!getPanel(),
    run: () => getPanel()?.setTab("errors"),
  },
]);

// Palette and keyboard: nav.errors, and a service's own errors (D375).
import { Bug } from "lucide-react";
import { registerActions, type ActionCtx } from "@/actions/registry";
import { router } from "@/app/router";
import { canvasHandle } from "@/canvas/handle";
import { getPanel } from "@/panel/panel-store";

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
    id: "panel.tab.errors",
    title: "Show errors",
    group: "Panel",
    icon: Bug,
    keywords,
    when: () => !!getPanel(),
    run: () => getPanel()?.setTab("errors"),
  },
]);

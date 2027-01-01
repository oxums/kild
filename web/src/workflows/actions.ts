// Palette and keyboard: the page of workflows, those of a service, and starting one (D380).
import { Play, Workflow } from "lucide-react";
import { registerActions, type ActionCtx } from "@/actions/registry";
import { envQuery } from "@/api/queries";
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";
import { canvasHandle } from "@/canvas/handle";
import { getPanel } from "@/panel/panel-store";

export const hasWorkflows = (envId: string | undefined, id: string | undefined) => !!envId && !!queryClient.getQueryData(envQuery(envId).queryKey)?.resources.find((r) => r.id === id)?.config?.workflows;
const on = (c: ActionCtx) => c.targets.length === 1 && hasWorkflows(c.envId, c.targets[0]);
const needProject = (c: ActionCtx) => (c.projectId ? false : "Open a project first");
const keywords = ["workflow", "workflows", "durable", "run", "runs", "step", "steps", "retry", "sleep", "background job", "temporal", "inngest"];

registerActions([
  {
    id: "nav.workflows",
    title: "Go to workflows",
    group: "Navigate",
    icon: Workflow,
    shortcut: ["g", "w"],
    keywords,
    disabled: needProject,
    run: (c) => void router.navigate({ to: "/p/$projectId/workflows", params: { projectId: c.projectId! }, search: {} }),
  },
  {
    id: "workflows.start",
    title: "Run a workflow…",
    group: "Project",
    icon: Play,
    keywords,
    disabled: needProject,
    run: (c) => void router.navigate({ to: "/p/$projectId/workflows", params: { projectId: c.projectId! }, search: { start: true } }),
  },
  {
    id: "service.workflows",
    title: "Workflows of this service",
    group: "Service",
    icon: Workflow,
    keywords,
    disabled: (c) => (on(c) ? false : "Select one service that has Workflows turned on in its settings"),
    run: (c) => canvasHandle.get()?.openResource(c.targets[0]!, "workflows"),
  },
  {
    id: "panel.tab.workflows",
    title: "Show workflows",
    group: "Panel",
    icon: Workflow,
    keywords,
    when: () => hasWorkflows(getPanel()?.envId, getPanel()?.resourceId),
    run: () => getPanel()?.setTab("workflows"),
  },
]);

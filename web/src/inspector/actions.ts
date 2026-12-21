// Webhook inspector actions for the palette (registered from shell/actions.ts):
// open the project's capture URLs, and a service's Webhooks tab (D210).
import { Webhook } from "lucide-react";
import { registerActions, type ActionCtx } from "@/actions/registry";
import { router } from "@/app/router";
import { canvasHandle } from "@/canvas/handle";

const needProject = (c: ActionCtx) => (c.projectId ? false : "Open a project first");

registerActions([
  {
    id: "nav.captureUrls",
    title: "Capture URLs: record and forward webhooks",
    group: "Navigate",
    icon: Webhook,
    keywords: ["webhook", "webhooks", "capture", "inspector", "request bin", "replay", "stripe", "github", "hookdeck", "forward"],
    disabled: needProject,
    run: (c) => void router.navigate({ to: "/p/$projectId/capture-urls", params: { projectId: c.projectId! } }),
  },
  {
    id: "service.webhooks",
    title: "Webhooks: recorded requests",
    group: "Service",
    icon: Webhook,
    keywords: ["webhook", "inspector", "record", "replay", "requests", "capture"],
    disabled: (c) => (c.targets.length === 1 ? false : "Select one service on the canvas first"),
    run: (c) => canvasHandle.get()?.openResource(c.targets[0]!, "webhooks"),
  },
]);

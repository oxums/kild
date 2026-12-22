// Palette and keyboard: nav.automations and automation.new (D354).
import { Plus, Workflow } from "lucide-react";
import { registerActions, type ActionCtx } from "@/actions/registry";
import { router } from "@/app/router";

const needProject = (c: ActionCtx) => (c.projectId ? false : "Open a project first");

registerActions([
  {
    id: "nav.automations",
    title: "Go to automations",
    group: "Navigate",
    icon: Workflow,
    shortcut: ["g", "u"],
    keywords: ["automation", "trigger", "agent", "schedule", "cron", "pull request", "fix", "incoming", "ai"],
    disabled: needProject,
    run: (c) => void router.navigate({ to: "/p/$projectId/automations", params: { projectId: c.projectId! } }),
  },
  {
    id: "automation.new",
    title: "New automation…",
    group: "Automations",
    icon: Plus,
    keywords: ["automation", "create", "trigger", "agent", "schedule", "when", "ai"],
    disabled: needProject,
    run: (c) => void router.navigate({ to: "/p/$projectId/automations", params: { projectId: c.projectId! }, search: { new: true } }),
  },
]);

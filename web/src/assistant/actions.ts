// Assistant actions (assistant.*): one behaviour for the palette, the top
// bar button and the keyboard. Imported once by shell/actions.ts.
import { MessageSquarePlus, Stethoscope } from "lucide-react";
import { AgentIcon } from "./AgentIcon";
import { registerActions, type ActionCtx } from "@/actions/registry";
import { qk } from "@/api/queries";
import type { Deployment, Project } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { hintFor } from "@/fixes/logic";
import { reportOf } from "@/fixes/runs";
import { closeDeployment } from "@/panel/panel-store";
import { assistantOff, hereMention, projectMention, resourceMention } from "./mention-menu";
import { askAssistant, getAssistant, mention, newConversation, openAssistant, toggleAssistant } from "./store";

const failedStates = new Set(["failed", "crashed"]);

function deploymentOf(c: ActionCtx): Deployment | undefined {
  const rid = c.subject?.resourceId;
  return rid ? queryClient.getQueryData<Deployment[]>(qk.deployments(rid))?.find((d) => d.id === c.subject?.deploymentId) : undefined;
}

/** Where the focus was when it opened; closing it from the keyboard gives it back. */
let from: HTMLElement | null = null;

registerActions([
  {
    id: "assistant.toggle",
    title: () => (getAssistant().open && !getAssistant().minimized ? "Close the assistant" : "Ask the assistant"),
    group: "Assistant",
    icon: AgentIcon,
    shortcut: ["mod", "j"],
    also: ["ui.shortcuts.assistant"],
    keywords: ["ai", "chat", "claude", "help", "ask", "copilot", "agent"],
    toggle: true,
    run: () => {
      const open = getAssistant().open && !getAssistant().minimized;
      if (!open) from = document.activeElement as HTMLElement | null;
      toggleAssistant();
      if (open && from?.isConnected) from.focus({ preventScroll: true });
    },
  },
  {
    id: "assistant.new",
    title: "New assistant conversation",
    group: "Assistant",
    icon: MessageSquarePlus,
    keywords: ["ai", "chat", "new chat"],
    run: newConversation,
  },
  {
    id: "assistant.mention",
    title: (c) => (c.targets.length > 1 ? `Mention ${c.targets.length} selected to agent` : "Mention to agent"),
    group: "Assistant",
    icon: AgentIcon,
    keywords: ["ai", "assistant", "ask about", "@"],
    disabled: (c) => assistantOff() || (c.projectId ? false : "Open a project first"),
    // What is selected on the canvas, else the environment, else the project.
    run: (c) => mention(...(c.targets.length ? c.targets.map((id) => resourceMention(c.envId!, id)) : [c.envId ? hereMention(c.envId) : projectMention(c.projectId!, queryClient.getQueryData<{ projects: Project[] }>(qk.projects)?.projects.find((p) => p.id === c.projectId)?.name ?? c.projectId!)])),
  },
  {
    id: "assistant.addDatabase",
    title: "Ask the assistant to add a database",
    group: "Assistant",
    icon: AgentIcon,
    keywords: ["postgres", "mysql", "redis", "ai"],
    disabled: (c) => (c.envId ? false : "Open an environment first"),
    run: () => openAssistant("Add a Postgres database and connect it to the services that need one."),
  },
  {
    // Diagnose (D162, Railway's "Diagnose" on a failed deploy): a new conversation about this deployment, sent at once.
    id: "deployment.diagnose",
    title: "Diagnose with the assistant",
    group: "Deployment",
    icon: Stethoscope,
    keywords: ["why", "failed", "crashed", "fix", "explain", "ai"],
    when: (c) => !!c.subject?.deploymentId,
    disabled: (c) => {
      const d = deploymentOf(c);
      return d && !failedStates.has(d.state) ? "Only a failed or crashed deployment can be diagnosed" : false;
    },
    run: (c) => {
      const d = deploymentOf(c);
      const id = c.subject!.deploymentId!;
      const report = reportOf({ deployment: id }, hintFor(d?.message)); // what was run or pasted under "How to fix" (D399)
      closeDeployment(); // the sheet would cover the assistant at work
      const what = `deployment ${id}${d ? ` "${d.title}"` : ""} of resource ${c.subject!.resourceId} (${d?.state ?? "failed"})`;
      void askAssistant(
        `Why did this deployment fail? Diagnose it from its build and runtime logs${report ? ", and from what the attached commands printed on its machine," : ""} and tell me how to fix it.`,
        what,
        { environmentId: c.subject?.envId || c.envId || undefined, projectId: c.projectId || undefined },
        report,
      );
    },
  },
]);

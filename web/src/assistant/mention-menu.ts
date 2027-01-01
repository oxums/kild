// "Mention to agent" (D453): one entry with the same words and icon in every context menu, and the shapes of what can
// be mentioned. The entry opens the assistant if it is closed and adds the thing at the end of what is written there.
import { qk } from "@/api/queries";
import type { Environment, EnvironmentView } from "@/api/types";
import { getAppContext } from "@/app/context";
import { queryClient } from "@/app/queryClient";
import { volumeIn } from "@/canvas/attach";
import type { MenuEntry } from "@/ui/menu-types";
import { toast } from "@/ui/toast";
import { AgentIcon } from "./AgentIcon";
import type { Workflow, WorkflowRun } from "@/workflows/types";
import type { AiStatus } from "./api";
import { ASSISTANT_OFF } from "./logic";
import type { Mention } from "./mentions";
import { mention, qks } from "./store";

/** Why the assistant can't be asked here, or false. The top bar's button keeps the answer loaded. */
export function assistantOff(): string | false {
  const c = getAppContext();
  const s = queryClient.getQueryData<AiStatus>(qks.status(c.envId || undefined, c.projectId || undefined));
  return s && !s.assistant ? ASSISTANT_OFF : false;
}

/** The menu entry. Several things are mentioned together. */
export function mentionItem(...things: Mention[]): MenuEntry {
  return {
    kind: "item",
    id: "assistant.mention",
    label: "Mention to agent",
    icon: AgentIcon,
    disabled: assistantOff(),
    onSelect: () => {
      const off = assistantOff(); // turned off since the menu was built
      if (off) toast({ title: "The assistant is off", description: off, tone: "danger" });
      else mention(...things);
    },
  };
}

/** Something on the canvas by its id: a volume, or else a service of any kind. name: when the environment may not be loaded here. */
export function resourceMention(envId: string, id: string, name?: string, kind?: string): Mention {
  const v = queryClient.getQueryData<EnvironmentView>(qk.env(envId));
  const r = v?.resources.find((x) => x.id === id);
  const vol = volumeIn(v, id)?.volume;
  return { kind: vol || kind === "volume" ? "volume" : "service", id, name: vol?.name ?? r?.name ?? name ?? id, environmentId: envId };
}

/** An environment by its id alone. */
export const hereMention = (envId: string): Mention => environmentMention(envId, queryClient.getQueryData<{ environments: Environment[] }>(qk.projects)?.environments.find((e) => e.id === envId)?.name ?? envId);

export const projectMention = (id: string, name: string): Mention => ({ kind: "project", id, name, projectId: id });
export const environmentMention = (id: string, name: string, projectId?: string): Mention => ({ kind: "environment", id, name, environmentId: id, projectId });
/** Its name alone goes along, never the value. No resourceId: one the environment shares. */
export const variableMention = (name: string, environmentId: string, resourceId?: string, resource?: string): Mention => ({ kind: "variable", id: name, name, environmentId, resourceId, resource });
export const traceMention = (projectId: string, t: { traceId: string; name?: string; environmentId?: string }): Mention => ({ kind: "trace", id: t.traceId, name: t.name || `Trace ${t.traceId.slice(0, 8)}`, projectId, environmentId: t.environmentId });
export const errorMention = (projectId: string, i: { id: string; type?: string; message: string; environmentId?: string }): Mention => ({ kind: "error", id: i.id, name: [i.type, i.message].filter(Boolean).join(": "), projectId, environmentId: i.environmentId });
/** A workflow by its name and service, or one of its runs by its id. */
export const workflowMention = (projectId: string, w: Pick<WorkflowRun, "id" | "workflow" | "environmentId"> | Pick<Workflow, "name" | "serviceId" | "serviceName" | "environmentId">): Mention =>
  "workflow" in w
    ? { kind: "workflow", id: w.id, name: `${w.workflow} ${w.id.slice(-6)}`, projectId, environmentId: w.environmentId }
    : { kind: "workflow", id: w.name, name: w.name, projectId, environmentId: w.environmentId, resourceId: w.serviceId, resource: w.serviceName };
export const monitorMention = (m: { id: string; name: string; projectId: string; environmentId?: string }): Mention => ({ kind: "monitor", id: m.id, name: m.name, projectId: m.projectId, environmentId: m.environmentId });
export const dashboardMention = (projectId: string, d: { id: string; name: string }): Mention => ({ kind: "dashboard", id: d.id, name: d.name, projectId });
/** A chart that is no dashboard's: its query says what it shows. */
export const chartMention = (name: string, query: string, at: { projectId?: string; environmentId?: string; resourceId?: string; range?: string }): Mention => ({ kind: "metric", name, query, ...at });

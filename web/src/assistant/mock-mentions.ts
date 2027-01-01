// ?mock=1: what the @ menu finds on the server, read from the demo data of the other pages.
import { api } from "@/api/api";
import { dashboardsApi } from "@/dashboards/api";
import { savedApi } from "@/explorer/saved";
import { issuesApi } from "@/issues/api";
import { monitorsApi } from "@/monitors/api";
import { telemetry } from "@/traces/api";
import { workflowsApi } from "@/workflows/api";
import type { AssistantApi } from "./api";
import type { Mention } from "./mentions";

export const mockMentions: AssistantApi["mentions"] = async ({ q = "", projectId, environmentId, kinds }) => {
  const wants = (k: Mention["kind"]) => !kinds?.length || kinds.includes(k);
  const has = (s: string) => s.toLowerCase().includes(q.toLowerCase());
  const view = environmentId ? await api.environmentView(environmentId) : undefined;
  const project = projectId ?? view?.environment.projectId;
  const found: Mention[] = [];
  const add = (kind: Mention["kind"], list: Omit<Mention, "kind">[]) => found.push(...list.filter((m) => has(m.name ?? "")).slice(0, 6).map((m) => ({ projectId: project, ...m, kind })));
  const no = (): never[] => []; // a demo without that page
  if (view && wants("variable")) add("variable", (await Promise.all(view.resources.map(async (r) => (await api.variables(r.id).catch(no)).map((v) => ({ id: v.name, name: v.name, environmentId, resourceId: r.id, resource: r.name }))))).flat());
  if (project && wants("dashboard")) add("dashboard", (await dashboardsApi.list(project).catch(no)).map((d) => ({ id: d.id, name: d.name })));
  if (project && wants("query")) add("query", (await savedApi.list(project).catch(no)).map((s) => ({ id: s.id, name: s.name, query: s.query, range: s.range, environmentId })));
  if (project && wants("error")) add("error", (await issuesApi.list(project, {}).then((p) => p.items, no)).map((i) => ({ id: i.id, name: [i.type, i.message].filter(Boolean).join(": "), environmentId: i.environmentId })));
  if (project && wants("monitor")) add("monitor", (await monitorsApi.list(project).catch(no)).map((m) => ({ id: m.id, name: m.name })));
  if (project && wants("workflow")) add("workflow", (await workflowsApi.overview(project).then((o) => o.workflows, no)).map((w) => ({ id: w.name, name: w.name, environmentId: w.environmentId, resourceId: w.serviceId, resource: w.serviceName })));
  if (project && wants("trace")) add("trace", (await telemetry.traces(project, {}).catch(no)).map((t) => ({ id: t.traceId, name: t.rootName, summary: `${Math.round(t.durationUs / 1000)} ms` })));
  return found;
};

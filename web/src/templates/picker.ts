// The Add picker's server-side types: a quick-add database, a gallery template
// and a pasted Compose file are rendered by the server (a live, debounced
// preview) and staged with deploy-template. Other types keep the client plan.
import { useQuery } from "@tanstack/react-query";
import { useAppContext } from "@/app/context";
import { envQuery } from "@/api/queries";
import type { Plan, Draft } from "@/canvas/add/plan";
import { place } from "@/canvas/add/stage";
import { engines, type AddTypeId } from "@/canvas/add/catalog";
import type { EnvironmentView, Icon } from "@/api/types";
import { canvasHandle } from "@/canvas/handle";
import * as ops from "@/canvas/ops";
import { errorText } from "@/panel/ops";
import { getSetting, useSetting } from "@/settings/store";
import { changedValues, csv, guessConnectKey, templateIcon, pickerPlan, placementItems, validateInputs, versionInput } from "./logic";
import { deployTemplate } from "./ops";
import { DOKPLOY } from "./ComposeEnv";
import { useTemplatePreview, useTemplates } from "./queries";
import type { DeployTemplateInput, TemplatePlan, TemplateView } from "./types";

export interface ServerPlan {
  plan: Plan;
  /** Stages it; resolves to the new services' ids (first first). Throws after a toast. */
  stage(): Promise<string[]>;
}

/** Quick-add templates, in order; what cannot run on this server's machines last. */
export const quickAdds = (list: TemplateView[] | undefined) => (list ?? []).filter((t) => t.quickAdd).sort((a, b) => Number(!!a.unavailable) - Number(!!b.unavailable) || (a.order ?? 0) - (b.order ?? 0));

/** Can this resource take a connection variable? */
const isClient = (kind?: string) => !!kind && kind !== "database" && kind !== "volume" && kind !== "bucket" && kind !== "vm";

/** Database "Connect to": the draft's choice, else (ui.templates.connect_selected) the one selected service of `v`. */
export function useConnectTo(envId: string, d: Draft, v: EnvironmentView | undefined): string {
  const on = useSetting("ui.templates.connect_selected");
  const sel = useAppContext().selection;
  if (d.connectTo !== undefined) return d.connectTo;
  if (!on) return "";
  const r = sel.length === 1 ? ops.resourceOf(envId, sel[0]!, v) : undefined;
  return r && isClient(r.kind) ? r.id : "";
}

const isRun = (text: string) => /^\s*docker\s/.test(text);

/** What the server would render for this draft, or why nothing can be asked yet. */
export function inputFor(type: AddTypeId, d: Draft, list: TemplateView[] | undefined): { input: DeployTemplateInput; template?: TemplateView } | { error: string; loading?: boolean } | null {
  switch (type) {
    case "database": {
      const qa = quickAdds(list);
      if (!list) return { error: "Loading the databases…", loading: true };
      const t = qa.find((x) => x.id === d.engine) ?? qa[0];
      if (!t) return { error: "This server offers no quick-add databases (templates.gallery.enabled is off). Paste a Compose file instead." };
      const vi = versionInput(t);
      const values = vi && d.version ? changedValues(t, { [vi.name]: d.version }) : undefined;
      return { input: { templateId: t.id, ...(values && { values }), ...(d.name.trim() && { name: d.name.trim() }) }, template: t };
    }
    case "template": {
      if (!list) return { error: "Loading the gallery…", loading: true };
      const t = list.find((x) => x.id === d.template);
      if (!t) return { error: "Pick a template from the gallery." };
      const bad = Object.values(validateInputs(t, d.values));
      if (bad.length) return { error: `${bad[0]}.` };
      const values = changedValues(t, d.values);
      return { input: { templateId: t.id, ...(values && { values }), ...(d.name.trim() && { name: d.name.trim() }) }, template: t };
    }
    case "compose": {
      if (!d.text.trim() || isRun(d.text)) return null; // docker run keeps the client plan
      const { [DOKPLOY]: dokployConfig, ...rest } = d.envFiles;
      const files = Object.keys(rest).length ? rest : undefined;
      return { input: { source: d.text, ...(dokployConfig && { dokployConfig }), ...(d.skip.length && { skip: d.skip }), ...(files && { envFiles: files }), ...(d.name.trim() && { name: d.name.trim() }) } };
    }
    default:
      return null;
  }
}

/** The server's plan for the picker's current draft; null when this type keeps the client plan. */
export function useServerPlan(envId: string, type: AddTypeId, d: Draft, local: Plan): ServerPlan | null {
  const list = useTemplates();
  const req = inputFor(type, d, list.data ?? (list.error ? [] : undefined));
  const input = req && "input" in req ? req.input : null;
  const q = useTemplatePreview(envId, input);
  const v = useQuery({ ...envQuery(envId), enabled: !!envId }).data;
  const connectTo = useConnectTo(envId, d, v);
  if (!req) return null;
  if ("error" in req) return { plan: { items: [], lines: [], error: list.error ? errorText(list.error) : req.error, loading: req.loading }, stage: () => Promise.resolve([]) };

  const connect = type === "database" ? connectTo : "";
  const target = connect ? ops.resourceOf(envId, connect, v) : undefined;
  const busy = q.isFetching || q.settling;
  const data: TemplatePlan | undefined = q.data;
  const current = !!data && !busy && !q.isPlaceholderData;
  let plan: Plan;
  if (q.error && !busy) plan = { items: [], lines: [], error: errorText(q.error) };
  else if (data) {
    const first = data.resources.find((r) => r.kind !== "volume");
    const key = first?.meta?.connect?.[0] ?? (first ? guessConnectKey({ source: { image: first.image }, icon: first.icon }) : "");
    plan = { ...pickerPlan(data, target ? { target: target.name, names: [key] } : undefined), loading: busy };
  } else if (type === "compose" && local.items.length) plan = { ...local, loading: true };
  else plan = { items: [], lines: [], error: "Working out what it adds…", loading: true };

  const stage = async () => {
    const at = current ? place(placementItems(data)) : place([{ name: "_", kind: "service", icon: { kind: "lucide", value: "box" } }]);
    const pos = current ? { positions: at } : { position: at._! };
    const label = req.template?.title ?? (type === "compose" ? "the Compose file" : undefined);
    const out = await deployTemplate(envId, { ...req.input, ...pos, ...(connect && { connectTo: connect }) }, label);
    const ids = out.plan.resources.filter((r) => r.kind !== "volume").map((r) => out.ids[r.key]).filter((x): x is string => !!x);
    return ids.length ? ids : Object.values(out.ids);
  };
  return { plan, stage };
}

/** One-click database from the empty canvas: the template's defaults, centred in view. */
export async function quickAdd(envId: string, templateId: string, title?: string): Promise<string[]> {
  const c = canvasHandle.get()?.center() ?? { x: 0, y: 0 };
  const position = { x: Math.round(c.x - getSetting("ui.canvas.node.width") / 2), y: Math.round(c.y - getSetting("ui.canvas.node.height") / 2) };
  const out = await deployTemplate(envId, { templateId, position }, title);
  return out.plan.resources.filter((r) => r.kind !== "volume").map((r) => out.ids[r.key]!).filter(Boolean);
}

/** The empty canvas's one-click databases (ui.templates.starters), from the gallery; the built-in engines stand in until it loads. */
export function useStarters(): { id: string; title: string; icon: Icon }[] {
  const ids = csv(useSetting("ui.templates.starters"));
  const list = useTemplates().data;
  return ids.flatMap((id) => {
    const t = list?.find((x) => x.id === id);
    if (t) return [{ id, title: t.title, icon: templateIcon(t) }];
    const e = !list ? engines.find((x) => x.id === id) : undefined;
    return e ? [{ id, title: e.label, icon: e.icon }] : [];
  });
}

// Template operations shared by the Add picker, menus, the palette and the
// .env dialog. Each stages in the caller's draft, refreshes the canvas, and
// toasts with an Undo that discards exactly the changes it staged.
import { api } from "@/api/api";
import { qk } from "@/api/queries";
import type { Changeset, EnvironmentView, ID } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { errorText } from "@/panel/ops";
import { catalogKey } from "@/panel/vars/catalog";
import { syncReferenceWires } from "@/panel/vars/wires";
import { toast } from "@/ui/toast";
import { templatesApi } from "./api";
import { newChanges } from "./logic";
import type { DeployTemplateInput, ImportEnvInput, ImportEnvResult, StagedTemplate } from "./types";

const view = (envId: ID) => queryClient.getQueryData<EnvironmentView>(qk.env(envId));
const nameOf = (envId: ID, id: ID) => view(envId)?.resources.find((r) => r.id === id)?.name ?? "the service";

function setChangeset(envId: ID, cs: Changeset | null | undefined) {
  queryClient.setQueryData<EnvironmentView>(qk.env(envId), (v) => (v ? { ...v, changeset: cs && cs.state !== "applied" && cs.changes.length ? cs : null } : v));
}

/** Staged resources aren't broadcast: refetch the view (and what reads variables) so they show. */
async function refresh(envId: ID, rids: ID[] = []) {
  void queryClient.invalidateQueries({ queryKey: catalogKey(envId) });
  for (const rid of rids) void queryClient.invalidateQueries({ queryKey: qk.variables(rid) });
  await queryClient.invalidateQueries({ queryKey: qk.env(envId) });
}

/** Discards what an operation staged; the canvas refreshes after. */
function undoer(envId: ID, before: Changeset | null | undefined, after: Changeset | null | undefined, rids: ID[] = []) {
  const changes = newChanges(before, after);
  if (!changes.length) return undefined;
  return async () => {
    let cs: Changeset | null = null;
    try {
      for (const c of changes) cs = await api.discardChange(envId, c.id);
    } catch (e) {
      toast({ title: "Couldn't undo", description: `${errorText(e)}. Discard the rest in Review (the canvas bar).`, tone: "danger" });
    }
    setChangeset(envId, cs);
    await refresh(envId, rids);
  };
}

const plural = (n: number, one: string, many = `${one}s`) => `${n} ${n === 1 ? one : many}`;

/** Stages a template or Compose import. Throws (after a toast) when the server refuses. */
export async function deployTemplate(envId: ID, input: DeployTemplateInput, label?: string): Promise<StagedTemplate> {
  const before = view(envId)?.changeset;
  let out: StagedTemplate;
  try {
    out = await templatesApi.deploy(envId, input);
  } catch (e) {
    toast({ title: `Couldn't add ${label ?? "the template"}`, description: errorText(e), tone: "danger" });
    throw e;
  }
  setChangeset(envId, out.changeset);
  await refresh(envId, input.connectTo ? [input.connectTo] : []);
  const services = out.plan.resources.filter((r) => r.kind !== "volume");
  const first = services[0]?.name ?? label ?? "template";
  const connected = input.connectTo && out.connected?.length ? ` · ${nameOf(envId, input.connectTo)} gets ${out.connected.map((c) => c.name).join(", ")}` : "";
  toast({
    title: services.length > 1 ? `Added ${label ?? first}: ${plural(services.length, "service")}` : `Added ${first}`,
    description: `Staged until you deploy${connected}`,
    tone: "success",
    undo: undoer(envId, before, out.changeset, input.connectTo ? [input.connectTo] : []),
  });
  return out;
}

/** Stages `to`'s connection variables to `from` (D42: the reference draws the wire); `variables` names them (name → `from`'s key), else the server picks. */
export async function connectTo(envId: ID, from: ID, to: ID, variables?: Record<string, string>): Promise<boolean> {
  const before = view(envId)?.changeset;
  try {
    const out = await templatesApi.connect(envId, { from, to, ...(variables ? { variables } : {}) });
    setChangeset(envId, out.changeset);
    const refs = new Set(view(envId)?.resources.find((r) => r.id === to)?.references ?? []);
    syncReferenceWires(envId, to, refs, new Set([...refs, from]));
    void refresh(envId, [to]);
    toast({
      title: `${nameOf(envId, to)} now uses ${nameOf(envId, from)}`,
      description: out.variables.map((v) => `${v.name} = ${v.value}`).join(" · "),
      tone: "success",
      undo: undoer(envId, before, out.changeset, [to]),
    });
    return true;
  } catch (e) {
    toast({ title: `Couldn't connect ${nameOf(envId, to)} to ${nameOf(envId, from)}`, description: errorText(e), tone: "danger" });
    return false;
  }
}

/** Imports a .env on a resource or as shared variables. Throws (after a toast) when the server refuses. */
export async function importEnv(envId: ID, input: ImportEnvInput): Promise<ImportEnvResult> {
  const before = view(envId)?.changeset;
  const where = input.resourceId ? nameOf(envId, input.resourceId) : "shared variables";
  let out: ImportEnvResult;
  try {
    out = await templatesApi.importEnv(envId, input);
  } catch (e) {
    toast({ title: `Couldn't import the .env into ${where}`, description: errorText(e), tone: "danger" });
    throw e;
  }
  if (out.changeset !== undefined) setChangeset(envId, out.changeset);
  const rids = input.resourceId ? [input.resourceId] : (view(envId)?.resources.map((r) => r.id) ?? []);
  void refresh(envId, rids);
  const done = out.added.length + out.updated.length;
  const parts = [out.added.length && `${out.added.length} added`, out.updated.length && `${out.updated.length} replaced`, out.skipped.length && `${out.skipped.length} left as they were`].filter(Boolean);
  toast({
    title: done ? `Imported ${plural(done, "variable")} into ${where}` : `Nothing new to import into ${where}`,
    description: done ? `${parts.join(", ")}. Staged until you deploy.` : `Every name already exists (${out.skipped.join(", ")}). Turn on Overwrite to replace them.`,
    tone: done ? "success" : "info",
    undo: done ? undoer(envId, before, out.changeset, rids) : undefined,
  });
  return out;
}

// Operations shared by the panel, its tabs, the review sheet and their actions:
// staging with optimistic updates and rollback, discarding with undo, copying.
import { api, ApiError, type ResourcePatch } from "@/api/api";
import { qk } from "@/api/queries";
import type { Changeset, EnvironmentView, Resource, StagedChange } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { withGroups } from "@/data/ha/delete";
import { machinesKept } from "@/vm/kept";
import { writeClipboard } from "@/lib/clipboard";
import { slugLabel } from "@/lib/dns";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { flushPendingUploads } from "./upload";
import { flushStaticUploads } from "@/static/deploy";
import { mergeBindings } from "./backend-logic";
import { askApproval } from "@/envs/store";
import * as sdk from "@/gen/api/sdk.gen";
import { o } from "@/traces/http";

export function errorText(e: unknown): string {
  if (e instanceof ApiError) return e.detail ? `${e.message}: ${e.detail}` : e.message;
  return e instanceof Error ? e.message : String(e);
}

function setChangeset(envId: string, cs: Changeset | null) {
  queryClient.setQueryData<EnvironmentView>(qk.env(envId), (v) =>
    v ? { ...v, changeset: cs && cs.state === "draft" && cs.changes.length ? cs : null } : v,
  );
}

/**
 * Stages an edit in the environment's draft changeset. Name, icon and config
 * show at once (optimistic); on failure they roll back and a toast says why.
 */
export async function stage(envId: string, resourceId: string, patch: ResourcePatch, what = "change"): Promise<Changeset | null> {
  const key = qk.env(envId);
  const before = queryClient.getQueryData<EnvironmentView>(key)?.resources.find((r) => r.id === resourceId);
  const visible: Partial<Resource> = {};
  if (patch.name !== undefined) visible.name = patch.name;
  if (patch.icon !== undefined) visible.icon = patch.icon;
  if (patch.config !== undefined) visible.config = Object.fromEntries(Object.entries(patch.config).filter(([, v]) => v !== null)); // null: back to the default
  // "Starts after" reads resource.dependsOn: without this the list didn't change until a refetch.
  if (patch.dependsOn !== undefined) visible.dependsOn = patch.dependsOn;
  if (patch.bindings !== undefined && before) visible.bindings = mergeBindings(before.bindings, patch.bindings);
  if (patch.hostname) Object.assign(visible, { hostname: patch.hostname, hostnameAuto: false, internalHost: `${patch.hostname}.internal` });
  else if (patch.hostname === "" && before) {
    // Back to auto; best guess until the server's event (it may add a -2 suffix on a clash).
    const h = slugLabel(patch.name ?? before.name);
    Object.assign(visible, { hostname: h, hostnameAuto: true, internalHost: `${h}.internal` });
  }
  const patchResource = (fields: Partial<Resource>) =>
    queryClient.setQueryData<EnvironmentView>(key, (v) =>
      v ? { ...v, resources: v.resources.map((r) => (r.id === resourceId ? { ...r, ...fields } : r)) } : v,
    );
  if (before && Object.keys(visible).length) patchResource(visible);
  try {
    const cs = await api.stageUpdate(envId, resourceId, patch);
    setChangeset(envId, cs);
    if (patch.bindings !== undefined) void queryClient.invalidateQueries({ queryKey: qk.backends(resourceId) });
    return cs;
  } catch (e) {
    if (before && Object.keys(visible).length)
      patchResource(Object.fromEntries(Object.keys(visible).map((k) => [k, before[k as keyof Resource]])) as Partial<Resource>);
    toast({ title: `Couldn't stage the ${what}`, description: errorText(e), tone: "danger" });
    return null;
  }
}

/**
 * Applies the draft. When it deletes resources the server wants an explicit
 * confirmation (428 confirmation_required): ask, then repeat with
 * confirmDestructive. Resolves null when the user backs out.
 */
export async function applyStaged(envId: string, input: { message?: string; deploy: boolean; resources?: string[] }) {
  const out = await applyOrConfirm(envId, input);
  // Folders picked for services that were only staged go up now that the services exist.
  if (out && input.deploy) {
    flushPendingUploads(envId, input.resources);
    flushStaticUploads(envId, input.resources); // folders dropped for static sites (web/src/static)
  }
  return out;
}

async function applyOrConfirm(envId: string, input: { message?: string; deploy: boolean; resources?: string[] }) {
  try {
    return await api.applyChangeset(envId, input);
  } catch (e) {
    // Protected environment that needs an approval: ask for one instead (src/envs RequestsSheet).
    if (e instanceof ApiError && e.code === "approval_required") {
      askApproval(envId, input.deploy);
      return null;
    }
    if (!(e instanceof ApiError && e.code === "confirmation_required")) throw e;
    // The typed confirmation is asked here, when the delete takes effect, not when it is staged (owner's call).
    const v = queryClient.getQueryData<EnvironmentView>(qk.env(envId));
    const raw = (v?.changeset?.changes ?? []).filter((c) => c.op === "delete" && (!input.resources || input.resources.includes(c.resourceId))).map((c) => c.resourceName);
    const names = raw.map((n) => `“${n}”`);
    const ok = await confirm({
      title: names.length === 1 ? `Delete ${names[0]}?` : `Delete ${names.length || "these"} items?`,
      body: withGroups(`${names.length > 1 ? `${names.join(", ")} are` : "It is"} removed when the changes apply: deployments stop and attached data is gone for good.${machinesKept(v, input.resources)}`, v, input.resources),
      confirmLabel: input.deploy ? "Delete and deploy" : "Delete and apply",
      danger: true,
      typeToConfirm: raw.length === 1 ? raw[0] : `delete ${raw.length}`,
    });
    return ok ? api.applyChangeset(envId, { ...input, confirmDestructive: true }) : null;
  }
}

/**
 * Undoes an optimistic edit by putting back the view from before it. Live events that landed
 * meanwhile (its seq moved: a status change, someone's deploy) would be undone with it, so then
 * the view is refetched as well.
 */
export function restoreView(envId: string, before: EnvironmentView) {
  const key = qk.env(envId);
  const moved = queryClient.getQueryData<EnvironmentView>(key)?.seq !== before.seq;
  queryClient.setQueryData(key, before);
  if (moved) void queryClient.invalidateQueries({ queryKey: key });
}

/** Refetches the env view after the draft changes shape. The server merges your draft into
 *  view.resources, so discarding an added resource (or restaging one) changes the resource
 *  list, not only view.changeset; patching the changeset alone left undeletable ghosts. */
export function refreshEnv(envId: string) {
  return queryClient.invalidateQueries({ queryKey: qk.env(envId) });
}

/** Discards one staged change; the toast's Undo stages it again. */
export async function discard(envId: string, change: StagedChange): Promise<void> {
  try {
    [change] = (await wholeChanges(envId, [change])) as [StagedChange]; // before it is gone: Undo puts it back
    const cs = await api.discardChange(envId, change.id);
    setChangeset(envId, cs);
    void refreshEnv(envId);
    toast({
      title: "Change discarded",
      description: change.summary,
      undo: async () => {
        await restage(envId, change);
        await refreshEnv(envId);
      },
    });
  } catch (e) {
    toast({ title: "Couldn't discard the change", description: errorText(e), tone: "danger" });
  }
}

/** list with what is in its files: the view names that by digest only (D455). */
export async function wholeChanges(envId: string, list: readonly StagedChange[]): Promise<StagedChange[]> {
  if (!list.some((c) => c.partial)) return [...list];
  const cs = (await sdk.getChangeset({ ...o, path: { id: envId } })).data;
  const by = new Map(((cs?.changes ?? []) as StagedChange[]).map((c) => [c.id, c]));
  return list.map((c) => (c.partial ? (by.get(c.id) ?? c) : c));
}

/** Stages a previously discarded change again from its "after" value. */
export async function restage(envId: string, c: StagedChange) {
  if (c.partial) throw new Error(`${c.resourceName}: what was in its files is not known here any more. Make this change again.`);
  const [root, ...rest] = c.path.split(".");
  const sub = rest.join(".");
  if (root === "variables") return stage(envId, c.resourceId, { variables: { [sub]: c.op === "delete" ? null : String(c.after ?? "") } }, "variable");
  if (root === "name") return stage(envId, c.resourceId, { name: String(c.after) }, "name");
  if (root === "hostname") return stage(envId, c.resourceId, { hostname: String(c.after ?? "") }, "hostname");
  if (root === "icon") return stage(envId, c.resourceId, { icon: c.after as never }, "icon");
  if (root === "bindings" && sub) return stage(envId, c.resourceId, { bindings: { [sub]: c.after == null ? null : String(c.after) } }, sub === "volumeDriver" ? "volume driver" : "container backend");
  if (root === "config") {
    const cur = queryClient.getQueryData<EnvironmentView>(qk.env(envId))?.resources.find((r) => r.id === c.resourceId)?.config ?? {};
    return stage(envId, c.resourceId, { config: sub ? { ...cur, [sub]: c.after } : (c.after as Record<string, unknown>) }, "setting");
  }
  return Promise.resolve(null);
}

export async function copy(text: string, what: string) {
  try {
    await writeClipboard(text);
    toast({ title: `Copied ${what}`, tone: "success", duration: 1600 });
  } catch {
    toast({ title: `Couldn't copy ${what}`, description: "The browser blocked clipboard access. Allow it for this site, or select the text and press Ctrl+C.", tone: "danger" });
  }
}

/** `ref={focusOnMount}`: focuses an element once when it mounts (instead of autoFocus). */
export function focusOnMount(el: HTMLElement | null) {
  el?.focus();
}

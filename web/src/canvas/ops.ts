// Canvas operations shared by actions, context menus, the floating bar and
// drag and drop. Wires are derived, never edited here (D42). Every edit is staged (docs/12-ui-ux.md: nothing is destructive
// without a preview) and applied optimistically to the qk.env cache, rolled
// back with a toast if the server refuses.
import { api, ApiError, type NewServiceInput, type ResourcePatch } from "@/api/api";
import { qk } from "@/api/queries";
import type { Changeset, EnvironmentView, ID, Icon, Impact, Resource, Volume } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { askCache } from "@/cache/service";
import { heldByGroup } from "@/data/ha/parts";
import { applyStaged, errorText, restoreView } from "@/panel/ops";
import { bytes } from "@/lib/format";
import { getSetting } from "@/settings/store";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { cleanMountPath, freeMountPath, mountPathError, volumeIn } from "./attach";
import { dependentsFirst, dependentsOf, type DependentRow } from "./dependents";
import { confirmDependents } from "./DependentsPrompt";
import { confirmQueueDeletes } from "@/queues/delete";
import { confirmKVDeletes } from "@/kv/delete";
import { sizeChoices } from "./volume-sizes";

// Reads of the cached view. Called in render, pass `v` from a query hook (useEnvironmentView): the
// React Compiler memoizes a call by its arguments, so without it the answer would never change.
export const view = (envId: ID) => queryClient.getQueryData<EnvironmentView>(qk.env(envId));
export const resourceOf = (envId: ID, id: ID, v = view(envId)) => v?.resources.find((r) => r.id === id);
// volumeIn: an attached volume (a tab, not a resource of the view) still has a name.
const names = (envId: ID, ids: ID[]) => ids.map((id) => resourceOf(envId, id)?.name ?? volumeIn(view(envId), id)?.volume.name ?? id);

function patch(envId: ID, f: (v: EnvironmentView) => EnvironmentView) {
  queryClient.setQueryData<EnvironmentView>(qk.env(envId), (v) => (v ? f(v) : v));
}

const setChangeset = (envId: ID, cs: Changeset | null) => patch(envId, (v) => ({ ...v, changeset: cs }));

function fail(title: string, e: unknown) {
  toast({ title, description: errorText(e), tone: "danger" });
}

/** Stage an edit with an optimistic cache patch; rolls back on failure. */
async function staged(envId: ID, title: string, run: () => Promise<Changeset>, optimistic?: (v: EnvironmentView) => EnvironmentView) {
  const before = view(envId);
  if (optimistic) patch(envId, optimistic);
  try {
    const cs = await run();
    setChangeset(envId, cs);
    return cs;
  } catch (e) {
    if (before) restoreView(envId, before);
    fail(title, e);
    throw e;
  }
}

const mapRes = (v: EnvironmentView, id: ID, f: (r: Resource) => Resource): EnvironmentView => ({
  ...v,
  resources: v.resources.map((r) => (r.id === id ? f(r) : r)),
});

export function stageUpdate(envId: ID, id: ID, p: ResourcePatch, title = "Couldn't stage the change") {
  return staged(envId, title, () => api.stageUpdate(envId, id, p), (v) =>
    mapRes(v, id, (r) => ({ ...r, ...(p.name != null && { name: p.name }), ...(p.icon && { icon: p.icon }) })),
  );
}

export function rename(envId: ID, id: ID, name: string) {
  const r = resourceOf(envId, id);
  const next = name.trim();
  if (!r || !next || next === r.name) return;
  return stageUpdate(envId, id, { name: next }, "Couldn't rename").catch(() => {});
}

export function setIcon(envId: ID, id: ID, icon: Icon) {
  return stageUpdate(envId, id, { icon }, "Couldn't change the icon").catch(() => {});
}

// ---- volumes (D46): attached volumes are tabs under their service, not nodes ----

const DEFAULT_VOLUME_LIMIT = 3;
/** limits.service.volumes, as the server sent it with the view. */
export const volumeLimit = (envId: ID, v = view(envId)) => v?.limits?.serviceVolumes ?? DEFAULT_VOLUME_LIMIT;
const mounts = (vs: Volume[]) => vs.map((v) => ({ volume: v.id, mountPath: v.mountPath }));

/** The service a volume is attached to, with the volume as that service shows it. */
export function attachedVolume(envId: ID, volumeId: ID): { owner: Resource; volume: Volume } | undefined {
  const a = volumeIn(view(envId), volumeId);
  return a?.owner ? { owner: a.owner, volume: a.volume } : undefined;
}

/** A volume as the panel shows it: attached (with its service) or standalone (a node of its own). */
export const volumeOf = (envId: ID, volumeId: ID, v = view(envId)) => volumeIn(v, volumeId);

/** Why a service can't take another volume, or false. */
export function cannotAttach(envId: ID, serviceId: ID, v = view(envId)): string | false {
  const r = resourceOf(envId, serviceId, v);
  if (!r) return "Select a service first";
  if (r.ha) return heldByGroup(r, v?.resources);
  if (r.kind === "volume" || r.kind === "bucket") return `A ${r.kind} can't have volumes`;
  if (r.kind === "vm") return "A machine has a disk of its own: make it bigger in Settings › Resources";
  const max = volumeLimit(envId, v);
  return r.volumes.length >= max ? `At the limit of ${max} volumes` : false;
}

/** Volumes of the environment that are not attached anywhere (canvas nodes of kind volume). */
export const freeVolumes = (envId: ID) => (view(envId)?.resources ?? []).filter((r) => r.kind === "volume" && !r.ha);

/** Attach a standalone volume to a service at the first free default mount path. Offers Undo. */
export async function attachVolume(envId: ID, serviceId: ID, volumeId: ID, at?: string) {
  const r = resourceOf(envId, serviceId);
  const v = resourceOf(envId, volumeId);
  if (!r || v?.kind !== "volume") return;
  const has = r.volumes.find((x) => x.id === volumeId);
  if (has) return void toast({ title: `${v.name} is already attached to ${r.name}`, description: `Mounted at ${has.mountPath}. Nothing to change.`, tone: "info" });
  const no = cannotAttach(envId, serviceId);
  if (no) return void toast({ title: `Can't attach ${v.name}`, description: no, tone: "danger" });
  const mountPath =
    at ||
    freeMountPath(
      r.volumes.map((x) => x.mountPath),
      getSetting("ui.canvas.attach.mount_path"),
    );
  const tab: Volume = { id: v.id, name: v.name, usedBytes: v.usedBytes ?? 0, usage: v.usage, sizeBytes: v.sizeBytes ?? 0, mountPath, ...(v.sizeGroup && { sizeGroup: v.sizeGroup }) };
  const next = [...r.volumes, tab];
  try {
    await staged(envId, `Couldn't attach ${v.name}`, () => api.stageUpdate(envId, serviceId, { volumes: mounts(next) }), (cur) => ({
      ...cur,
      resources: cur.resources.filter((x) => x.id !== volumeId).map((x) => (x.id === serviceId ? { ...x, volumes: next } : x)),
    }));
  } catch {
    return;
  }
  toast({
    title: `${v.name} attached to ${r.name}`,
    description: `Mounted at ${mountPath}. Staged. Deploy to apply.`,
    tone: "success",
    undo: () => detachVolume(envId, volumeId, { confirmFirst: false }),
  });
}

/** Detach a volume from its service; it stays, as a node next to the service. Confirms first. */
export async function detachVolume(envId: ID, volumeId: ID, o: { confirmFirst?: boolean } = {}) {
  const a = attachedVolume(envId, volumeId);
  if (!a) return;
  const { owner, volume } = a;
  if (o.confirmFirst !== false) {
    const ok = await confirm({
      title: `Detach ${volume.name} from ${owner.name}?`,
      body: `${owner.name} loses ${volume.mountPath} when you deploy. The volume and its data stay, on the canvas on its own.`,
      confirmLabel: "Detach",
      danger: true,
    });
    if (!ok) return;
  }
  const next = owner.volumes.filter((v) => v.id !== volumeId);
  // It reappears as a node: just under its old service.
  savePositions(envId, { [volumeId]: { x: owner.position.x, y: owner.position.y + getSetting("ui.canvas.node.height") + getSetting("ui.canvas.layout.gap_y") + owner.volumes.length * getSetting("ui.canvas.node.volume_height") } });
  await staged(envId, `Couldn't detach ${volume.name}`, () => api.stageUpdate(envId, owner.id, { volumes: mounts(next) }), (cur) => mapRes(cur, owner.id, (x) => ({ ...x, volumes: next }))).catch(() => {});
  await queryClient.invalidateQueries({ queryKey: qk.env(envId) });
}

/** Change where a volume is mounted in its service (unique per service, absolute). */
export async function setMountPath(envId: ID, volumeId: ID, path: string): Promise<string | undefined> {
  const a = attachedVolume(envId, volumeId);
  if (!a) return;
  const p = cleanMountPath(path);
  const bad = mountPathError(p, a.owner.volumes.filter((v) => v.id !== volumeId).map((v) => v.mountPath), a.owner.name);
  if (bad) return bad;
  if (p === a.volume.mountPath) return;
  const next = a.owner.volumes.map((v) => (v.id === volumeId ? { ...v, mountPath: p } : v));
  try {
    await staged(envId, "Couldn't change the mount path", () => api.stageUpdate(envId, a.owner.id, { volumes: mounts(next) }), (cur) => mapRes(cur, a.owner.id, (x) => ({ ...x, volumes: next })));
  } catch (e) {
    return errorText(e);
  }
}

/** Grow a volume (never shrink: the server refuses, data could be lost). */
export async function resizeVolume(envId: ID, volumeId: ID, sizeBytes: number) {
  const cur = volumeOf(envId, volumeId);
  if (!cur || sizeBytes <= cur.volume.sizeBytes) return;
  await staged(envId, "Couldn't resize the volume", () => api.stageUpdate(envId, volumeId, { config: { sizeBytes } }), (v) => ({
    ...v,
    resources: v.resources.map((r) =>
      r.id === volumeId ? { ...r, sizeBytes } : r.volumes.some((x) => x.id === volumeId) ? { ...r, volumes: r.volumes.map((x) => (x.id === volumeId ? { ...x, sizeBytes } : x)) } : r,
    ),
  })).catch(() => {});
}

// ---- size groups (D48): a shared quota; a member has no size of its own ----

/** The env's size groups, or undefined when the server has none (older server). */
export const sizeGroups = (envId: ID) => view(envId)?.sizeGroups;

const setVolume = (v: EnvironmentView, volumeId: ID, f: (x: { sizeBytes?: number; sizeGroup?: ID }) => { sizeBytes?: number; sizeGroup?: ID }): EnvironmentView => ({
  ...v,
  resources: v.resources.map((r) =>
    r.id === volumeId ? { ...r, ...f(r) } : r.volumes.some((x) => x.id === volumeId) ? { ...r, volumes: r.volumes.map((x) => (x.id === volumeId ? { ...x, ...f(x), sizeBytes: f(x).sizeBytes ?? 0 } : x)) } : r,
  ),
});

const refreshEnv = (envId: ID) => queryClient.invalidateQueries({ queryKey: qk.env(envId) });

/** Stage a new size group; resolves to its id (from the refreshed view), or to an error message (shown inline by the caller). */
export async function createSizeGroup(envId: ID, name: string, maxBytes: number): Promise<{ id: ID } | { error: string }> {
  try {
    await api.stageGroup(envId, { name, maxBytes });
    await refreshEnv(envId);
    const g = sizeGroups(envId)?.find((x) => x.name.toLowerCase() === name.toLowerCase());
    return g ? { id: g.id } : { error: `${name} was staged, but the server didn't list it. Reload the page, then pick it in the list.` };
  } catch (e) {
    return { error: errorText(e) };
  }
}

/** Move a volume into a size group (staged). */
export async function joinSizeGroup(envId: ID, volumeId: ID, groupId: ID) {
  const g = sizeGroups(envId)?.find((x) => x.id === groupId);
  await staged(envId, `Couldn't move it into ${g?.name ?? "the group"}`, () => api.stageUpdate(envId, volumeId, { volumeGroup: groupId }), (v) =>
    setVolume(v, volumeId, () => ({ sizeGroup: groupId, sizeBytes: 0 })),
  ).catch(() => {});
  void refreshEnv(envId);
}

/** Take a volume out of its group with a size of its own (staged). */
export async function leaveSizeGroup(envId: ID, volumeId: ID, sizeBytes: number) {
  await staged(envId, "Couldn't take it out of its group", () => api.stageUpdate(envId, volumeId, { volumeGroup: "", config: { sizeBytes } }), (v) =>
    setVolume(v, volumeId, () => ({ sizeGroup: undefined, sizeBytes })),
  ).catch(() => {});
  void refreshEnv(envId);
}

/** The smallest offered size (ui.add.volume_sizes) that holds `used`, else `used` rounded up to a GiB. */
export function sizeToHold(used: number): number {
  const fit = sizeChoices(getSetting("ui.add.volume_sizes")).find((b) => b >= used);
  return fit ?? Math.max(2 ** 30, Math.ceil(used / 2 ** 30) * 2 ** 30);
}

/** Change a group's max (staged); resolves to an error message (e.g. below what it uses), or undefined. */
export async function setSizeGroupMax(envId: ID, groupId: ID, maxBytes: number): Promise<string | undefined> {
  try {
    const cs = await api.stageGroup(envId, { id: groupId, maxBytes });
    patch(envId, (v) => ({ ...v, changeset: cs, sizeGroups: v.sizeGroups?.map((x) => (x.id === groupId ? { ...x, maxBytes } : x)) }));
    void refreshEnv(envId);
  } catch (e) {
    return errorText(e);
  }
}

/** Delete a size group (staged). With volumes in it, asks first: each keeps the group's max as its own size. */
export async function deleteSizeGroup(envId: ID, groupId: ID) {
  const g = sizeGroups(envId)?.find((x) => x.id === groupId);
  if (!g) return;
  const n = g.volumes.length;
  if (n) {
    const ok = await confirm({
      title: `Delete size group ${g.name}?`,
      body: `${n === 1 ? "Its volume keeps" : `Its ${n} volumes each keep`} ${bytes(g.maxBytes)}, the group's max, as ${n === 1 ? "its" : "their"} own size. Their data stays. Staged, so you can discard it in Review.`,
      confirmLabel: "Delete group",
      danger: true,
    });
    if (!ok) return;
  }
  try {
    const cs = await api.stageGroup(envId, { id: groupId, delete: true, confirm: n > 0 });
    patch(envId, (v) => ({ ...v, changeset: cs, sizeGroups: v.sizeGroups?.filter((x) => x.id !== groupId) }));
  } catch (e) {
    fail(`Couldn't delete ${g.name}`, e);
  }
  void refreshEnv(envId);
}

/**
 * The one question before a delete: whether those that wait for it stop waiting, and that what was never deployed has
 * no delete to stage and so no Undo: it goes at once. True without asking when neither is so.
 */
export async function confirmDelete(envId: ID, ids: ID[], dependents: DependentRow[] = []): Promise<boolean> {
  const created = new Set(view(envId)?.changeset?.changes.filter((c) => c.op === "create").map((c) => c.resourceId));
  const fresh = ids.filter((id) => created.has(id));
  const one = fresh.length === 1;
  const atOnce =
    fresh.length &&
    `${one ? `${names(envId, fresh)[0]} was` : `${fresh.length === ids.length ? "The" : `${fresh.length} of the`} ${ids.length} you delete were`} never deployed, so ${one ? "it goes" : "they go"} at once, with every setting. This can't be undone.`;
  if (dependents.length) return confirmDependents(names(envId, ids), dependents, atOnce || undefined);
  if (!atOnce) return true;
  const what = ids.every((id) => volumeOf(envId, id)) ? "volume" : "service";
  return confirm({
    title: ids.length === 1 ? `Delete ${names(envId, ids)[0]}?` : `Delete ${ids.length} ${what}s?`,
    body: atOnce,
    confirmLabel: ids.length === 1 ? `Delete ${what}` : `Delete ${what}s`,
    danger: true,
  });
}

/**
 * Delete a volume (staged), with Undo, like services: nothing is erased until Deploy, which asks
 * for the typed confirmation (panel/ops applyOrConfirm). Detaches it first, in the same draft.
 */
export async function deleteVolume(envId: ID, volumeId: ID) {
  const cur = volumeOf(envId, volumeId);
  if (!cur) return;
  const { volume, owner } = cur;
  if (!(await confirmDelete(envId, [volumeId]))) return;
  let cs: Changeset;
  try {
    cs = await staged(envId, `Couldn't delete ${volume.name}`, () => api.stageDelete(envId, volumeId), (v) => ({
      ...v,
      resources: v.resources.map((r) => (r.volumes.some((x) => x.id === volumeId) ? { ...r, volumes: r.volumes.filter((x) => x.id !== volumeId) } : r)),
    }));
  } catch {
    return;
  }
  const changeIds = cs.changes.filter((c) => c.op === "delete" && c.resourceId === volumeId).map((c) => c.id);
  if (!changeIds.length) {
    void queryClient.invalidateQueries({ queryKey: qk.env(envId) });
    toast({ title: `${volume.name} removed`, description: "It was never deployed, so it is gone at once." });
    return;
  }
  toast({
    title: `${volume.name} will be deleted`,
    description: `${owner ? `Detached from ${owner.name}. ` : ""}Its data is erased when you deploy.`,
    undo: async () => {
      let back: Changeset | null = null;
      for (const c of changeIds) back = await api.discardChange(envId, c);
      setChangeset(envId, back);
      void queryClient.invalidateQueries({ queryKey: qk.env(envId) });
    },
  });
}

/** Stage a new volume; attached to a service when given. Resolves to its id. */
export async function createVolume(envId: ID, o: { name: string; sizeBytes: number; attachTo?: ID; position: { x: number; y: number } }): Promise<ID | undefined> {
  const id = await create({ environmentId: envId, name: o.name, kind: "volume", icon: { kind: "lucide", value: "hard-drive" }, config: { sizeBytes: o.sizeBytes }, position: o.position }).catch(() => undefined);
  if (id && o.attachTo) await attachVolume(envId, o.attachTo, id);
  return id;
}

/**
 * Stage deleting resources, with Undo. No confirmation for what is deployed: nothing is lost
 * until Deploy, which asks for the typed confirmation (panel/ops applyOrConfirm).
 * When others wait for one of them (dependsOn), asks first whether to drop that
 * dependency too (else the deploy would fail); Undo restores both, but not what was never deployed.
 */
export async function remove(envId: ID, ids: ID[]) {
  if (!ids.length) return;
  const list = names(envId, ids);
  const one = ids.length === 1;
  const resources = view(envId)?.resources ?? [];
  const dependents = dependentsOf(resources, ids);
  if (!(await confirmDelete(envId, ids, dependents))) return;
  if (!(await confirmQueueDeletes(resources, ids))) return; // a queue says what it holds and how long it is kept
  if (!(await confirmKVDeletes(resources, ids))) return; // so does a key-value store
  let last: Changeset | null = null;
  for (const id of dependentsFirst(resources, ids)) {
    try {
      last = await staged(envId, "Couldn't stage the delete", () => api.stageDelete(envId, id, { removeDependencies: dependents.length > 0 }));
    } catch {
      return;
    }
  }
  const changeIds = (last?.changes ?? []).filter((c) => c.op === "delete" && ids.includes(c.resourceId)).map((c) => c.id);
  // One never deployed has no delete to stage: the server drops its staged create, so its card goes now.
  const dropped = ids.filter((id) => !(last?.changes ?? []).some((c) => c.op === "delete" && c.resourceId === id));
  if (dropped.length) {
    patch(envId, (v) => ({ ...v, resources: v.resources.filter((r) => !dropped.includes(r.id)) }));
    void queryClient.invalidateQueries({ queryKey: qk.env(envId) });
  }
  if (last && dropped.length === ids.length) {
    toast({ title: one ? `${list[0]} removed` : `${ids.length} services removed`, description: one ? "It was never deployed, so it is gone at once." : "They were never deployed, so they are gone at once." });
    return;
  }
  const n = dependents.length;
  // Their dependency arrows go; a deleted attached volume is detached from its service server-side.
  if (n || ids.some((id) => attachedVolume(envId, id))) void queryClient.invalidateQueries({ queryKey: qk.env(envId) });
  toast({
    title: one ? `${list[0]} will be deleted` : `${ids.length} services will be deleted`,
    description: n ? `${n === 1 ? dependents[0]!.resource.name : `${n} services`} no longer ${n === 1 ? "waits" : "wait"} for ${one ? "it" : "them"}. Staged. Deploy to apply.` : "Staged. Deploy to apply.",
    undo: changeIds.length
      ? async () => {
          let cs: Changeset | null = null;
          for (const c of changeIds) cs = await api.discardChange(envId, c);
          // Then the dependencies, as they were, on what exists again: not on one that was never deployed.
          for (const d of dependents) cs = await api.stageUpdate(envId, d.resource.id, { dependsOn: d.before.filter((x) => !dropped.includes(x.service)) });
          setChangeset(envId, cs);
          void queryClient.invalidateQueries({ queryKey: qk.env(envId) }); // the draft is merged into resources: refetch them too
        }
      : undefined,
  });
}

function uniqueName(envId: ID, base: string) {
  const taken = new Set(view(envId)?.resources.map((r) => r.name) ?? []);
  if (!taken.has(base)) return base;
  for (let i = 2; ; i++) if (!taken.has(`${base} ${i}`)) return `${base} ${i}`;
}

/** Stage a new service, then refetch so it appears; resolves to its id when found. */
export async function create(input: Omit<NewServiceInput, "name"> & { name: string }): Promise<ID | undefined> {
  const envId = input.environmentId;
  const before = new Set(view(envId)?.resources.map((r) => r.id) ?? []);
  const name = uniqueName(envId, input.name);
  try {
    const cs = await api.stageCreate({ ...input, name });
    setChangeset(envId, cs);
  } catch (e) {
    fail(`Couldn't add ${name}`, e);
    throw e;
  }
  await queryClient.invalidateQueries({ queryKey: qk.env(envId) });
  return view(envId)?.resources.find((r) => !before.has(r.id))?.id;
}

export async function duplicate(envId: ID, ids: ID[]): Promise<ID[]> {
  const off = getSetting("ui.canvas.duplicate_offset");
  const made: ID[] = [];
  for (const id of ids) {
    const r = resourceOf(envId, id);
    if (!r) continue;
    const nid = await create({
      environmentId: envId,
      name: `${r.name} copy`,
      kind: r.kind,
      icon: r.icon,
      source: r.source,
      position: { x: r.position.x + off, y: r.position.y + off },
    }).catch(() => undefined);
    if (nid) made.push(nid);
  }
  return made;
}

// ---- positions: never staged; debounced and optimistic ----

const pending = new Map<ID, Map<ID, { x: number; y: number }>>();
let timer: ReturnType<typeof setTimeout> | undefined;

export function savePositions(envId: ID, positions: Record<ID, { x: number; y: number }>) {
  patch(envId, (v) => ({ ...v, resources: v.resources.map((r) => (positions[r.id] ? { ...r, position: positions[r.id]! } : r)) }));
  let m = pending.get(envId);
  if (!m) pending.set(envId, (m = new Map()));
  for (const [id, p] of Object.entries(positions)) m.set(id, p);
  clearTimeout(timer);
  timer = setTimeout(flushPositions, getSetting("ui.canvas.save_delay"));
}

export function flushPositions() {
  clearTimeout(timer);
  for (const [envId, m] of pending) {
    pending.delete(envId);
    api.savePositions(envId, Object.fromEntries(m)).catch((e) => {
      fail("Couldn't save the layout", e);
      void queryClient.invalidateQueries({ queryKey: qk.env(envId) });
    });
  }
}

// ---- runtime operations (not staged: they don't change the environment's spec) ----

/** `without`: the ones to build without the cache; not given, a failed build asks. */
export async function redeploy(envId: ID, ids: ID[], without?: ID[]) {
  const fresh = without ?? (await askCache(envId, ids));
  if (!fresh) return;
  const list = names(envId, ids);
  return toast.promise(Promise.all(ids.map((id) => api.redeploy(id, fresh.includes(id)))), {
    loading: ids.length === 1 ? `Redeploying ${list[0]}…` : `Redeploying ${ids.length} services…`,
    success: ids.length === 1 ? `${list[0]} is redeploying${fresh.length ? " without the cache" : ""}` : `${ids.length} services are redeploying`,
    error: ids.length === 1 ? `Couldn't redeploy ${list[0]}` : "Couldn't redeploy",
  });
}

export function restart(envId: ID, ids: ID[]) {
  const list = names(envId, ids);
  return toast.promise(Promise.all(ids.map((id) => api.restart(id))), {
    loading: ids.length === 1 ? `Restarting ${list[0]}…` : `Restarting ${ids.length} services…`,
    success: ids.length === 1 ? `${list[0]} restarted` : `${ids.length} services restarted`,
    // Nothing running (a failed deploy): restarting can't help, redeploying can, one click away.
    error: (e) => ({
      title: ids.length === 1 ? `Couldn't restart ${list[0]}` : "Couldn't restart",
      ...(e instanceof ApiError && e.code === "not_running" ? { action: { label: "Redeploy", onClick: () => void redeploy(envId, ids) } } : {}),
    }),
  });
}

const wasLive = new Set(["active", "removed", "draining", "sleeping", "paused"]);

export async function rollback(envId: ID, id: ID) {
  const r = resourceOf(envId, id);
  if (!r) return;
  let deps;
  try {
    deps = await queryClient.fetchQuery({ queryKey: qk.deployments(id), queryFn: () => api.deployments(id) });
  } catch (e) {
    return fail("Couldn't load deployments", e);
  }
  const sorted = [...deps].sort((a, b) => Date.parse(b.createdAt) - Date.parse(a.createdAt));
  const cur = sorted.findIndex((d) => d.id === r.status?.deploymentId);
  const prev = sorted.slice(cur + 1).find((d) => wasLive.has(d.state));
  if (!prev) return void toast({ title: "Nothing to roll back to", description: `${r.name} has no earlier successful deployment.`, tone: "info" });
  const ok = await confirm({
    title: `Roll ${r.name} back?`,
    body: `Deploys “${prev.title}” again, without rebuilding.`,
    confirmLabel: "Roll back",
  });
  if (!ok) return;
  await toast.promise(api.rollback(prev.id), { loading: `Rolling back ${r.name}…`, success: `${r.name} is rolling back`, error: `Couldn't roll back ${r.name}` });
}

export function deploy(envId: ID, impact: Impact = view(envId)?.changeset?.impact ?? "deploy") {
  // applyStaged asks for confirmation when the draft deletes services (the server answers 428).
  return applyStaged(envId, { deploy: true }).then(
    (res) => {
      if (!res) return;
      const n = `${res.deployments.length} ${res.deployments.length === 1 ? "service" : "services"}`;
      toast(
        impact === "none"
          ? { title: "Applied", description: `Revision ${res.revision}: nothing needed a restart.`, tone: "success" }
          : impact === "restart"
            ? { title: "Restarting", description: `Revision ${res.revision}: ${n} restarting with the new settings, no rebuild.`, tone: "success" }
            : { title: "Deploying", description: `Revision ${res.revision}: ${n} rolling out.`, tone: "success" },
      );
      return queryClient.invalidateQueries({ queryKey: qk.env(envId) });
    },
    (e) => fail("Couldn't deploy", e),
  );
}

export function copyText(text: string, what: string) {
  navigator.clipboard.writeText(text).then(
    () => toast({ title: `Copied ${what}`, description: text, tone: "success", duration: 2000 }),
    (e) => fail("Couldn't copy", e),
  );
}

// File mount operations (D24, D46), shared by the file tab's context menu, the
// command palette, the file panel and the Files tab. Every edit is
// staged: a service's whole file list goes back in one ResourcePatch.files
// (existing files by id, content omitted so the server keeps it), shared
// files through the change op "files". Failures toast the server's problem
// detail, or come back as a string for the panel to show inline.
import { api } from "@/api/api";
import { qk } from "@/api/queries";
import type { Changeset, EnvironmentView, FileMountInput, FileView, ID, Resource, SharedFileInput } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { canvasHandle } from "@/canvas/handle";
import { resourceOf, view } from "@/canvas/ops";
import { heldByGroup, isPart } from "@/data/ha/parts";
import { bytes } from "@/lib/format";
import { errorText, restoreView } from "@/panel/ops";
import { getSetting } from "@/settings/store";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import {
  cannotShare,
  cannotUnshare,
  cleanFilePath,
  decodeBytes,
  DEFAULT_FILE_LIMIT,
  DEFAULT_FILE_MAX_BYTES,
  detachPlan,
  filePathError,
  keepInput,
  replaceInput,
  sharePlan,
  sizeError,
  unsharePlan,
  toBase64,
  undoDetachPlan,
  type FileContent,
  textDigest,
} from "./logic";

// shortcut: a constant until the server has a ui.files.default_dir setting (asked of the runtime agent); then getSetting it.
export const DEFAULT_DIR = "/config";

/** A mounted file with its service and its place in the tab order. */
export function fileIn(v: EnvironmentView | undefined, fileId: ID): { file: FileView; owner: Resource; index: number } | undefined {
  for (const owner of v?.resources ?? []) {
    const index = owner.files?.findIndex((f) => f.id === fileId) ?? -1;
    if (index >= 0) return { file: owner.files![index]!, owner, index };
  }
}

export const fileOf = (envId: ID, fileId: ID) => fileIn(view(envId), fileId);
export const sharedFiles = (envId: ID) => view(envId)?.sharedFiles ?? [];
// In render pass `v` from useEnvironmentView (see canvas/ops view).
export const fileLimit = (envId: ID, v = view(envId)) => v?.limits?.serviceFiles ?? DEFAULT_FILE_LIMIT;
export const fileDir = (envId: ID, v = view(envId)) => v?.limits?.fileDefaultDir || DEFAULT_DIR;
export const fileMaxBytes = (envId: ID) => view(envId)?.limits?.fileMaxBytes ?? DEFAULT_FILE_MAX_BYTES;
const nameOf = (envId: ID, id: ID) => resourceOf(envId, id)?.name ?? "a service";

/** Why a service can't mount another file, or false. */
export function cannotMount(envId: ID, rid: ID, v = view(envId)): string | false {
  const r = resourceOf(envId, rid, v);
  if (!r) return "Select a service first";
  if (isPart(r)) return heldByGroup(r, v?.resources);
  if (r.kind === "volume" || r.kind === "bucket") return `A ${r.kind} has no process to mount files into`;
  if (r.kind === "vm") return "Files can't be mounted into a machine: write them with cloud-init, or copy them over SSH";
  if (!r.files) return "This server doesn't support file mounts yet: update Kild (P2)";
  const max = fileLimit(envId, v);
  return r.files.length >= max ? `At the limit of ${max} files (limits.service.files)` : false;
}

/** What the server would refuse about a path for this service (`self`: the file being moved, excluded). */
export function pathProblem(r: Resource, path: string, self?: ID): string | undefined {
  return filePathError(path, { taken: (r.files ?? []).filter((f) => f.id !== self).map((f) => f.path), volumes: r.volumes.map((v) => v.mountPath), service: r.name });
}

/** A free path in DEFAULT_DIR for a file name: /config/nginx.conf, /config/nginx-2.conf… */
export function freeFilePath(r: Resource, name: string, dir = DEFAULT_DIR): string {
  const taken = new Set((r.files ?? []).map((f) => f.path));
  const dot = name.lastIndexOf(".");
  const [stem, ext] = dot > 0 ? [name.slice(0, dot), name.slice(dot)] : [name, ""];
  for (let i = 1; ; i++) {
    const p = `${dir.replace(/\/+$/, "")}/${i === 1 ? name : `${stem}-${i}${ext}`}`;
    if (!taken.has(p) && !pathProblem(r, p)) return p;
  }
}

function patchView(envId: ID, f: (v: EnvironmentView) => EnvironmentView) {
  queryClient.setQueryData<EnvironmentView>(qk.env(envId), (v) => (v ? f(v) : v));
}
const setChangeset = (envId: ID, cs: Changeset | null) => patchView(envId, (v) => ({ ...v, changeset: cs?.changes.length ? cs : null }));
const refresh = (envId: ID) => queryClient.invalidateQueries({ queryKey: qk.env(envId) });

/**
 * Stages a service's whole file list. `optimistic` shows the result at once (rolled back on failure);
 * the view is refetched after, so new files get their ids and sizes. Resolves to an error message, or undefined.
 */
export async function stageFiles(envId: ID, rid: ID, files: FileMountInput[], optimistic?: (cur: FileView[]) => FileView[]): Promise<string | undefined> {
  const before = view(envId);
  if (optimistic) patchView(envId, (v) => ({ ...v, resources: v.resources.map((r) => (r.id === rid ? { ...r, files: optimistic(r.files ?? []) } : r)) }));
  try {
    setChangeset(envId, await api.stageUpdate(envId, rid, { files }));
  } catch (e) {
    if (before) restoreView(envId, before);
    return errorText(e);
  }
  await refresh(envId);
}

/** Stages shared file edits (null deletes one and unmounts it everywhere). Resolves to an error message, or undefined. */
export async function stageShared(envId: ID, files: Record<string, SharedFileInput | null>): Promise<string | undefined> {
  try {
    setChangeset(envId, await api.stageSharedFiles(envId, files));
  } catch (e) {
    return errorText(e);
  }
  await refresh(envId);
}

const fail = (title: string, description: string) => void toast({ title, description, tone: "danger" });

/** Opens a file's panel (selects its tab on the canvas). */
export function openFile(fileId: ID) {
  canvasHandle.get()?.select([fileId]);
}

/**
 * A file about to leave the canvas hands its selection to its service, so the side panel slides to the
 * service instead of flashing "This service is gone". Reads the URL (`sel`) because the router imports this module.
 */
function leave(envId: ID, fileIds: readonly ID[], to: ID) {
  const sel = new URLSearchParams(window.location.search).get("sel");
  if (sel && fileIds.includes(sel) && canvasHandle.get()?.envId === envId) canvasHandle.get()?.select([to]);
}

/** Mounts a new file into a service and opens it. Offers Undo. Resolves to its id. */
export async function mountFile(envId: ID, rid: ID, input: Omit<FileMountInput, "id" | "path"> & { path?: string; name?: string }, o: { open?: boolean } = {}): Promise<ID | undefined> {
  const r = resourceOf(envId, rid);
  if (!r) return;
  const no = cannotMount(envId, rid);
  const { name: wanted, path: at, ...src } = input;
  const label = wanted ?? at?.split("/").pop() ?? "the file";
  if (no) return void fail(`Can't mount ${label}`, no);
  const path = at ? cleanFilePath(at) : freeFilePath(r, wanted ?? "untitled.conf", fileDir(envId));
  const bad = pathProblem(r, path);
  if (bad) return void fail(`Can't mount ${label}`, bad);
  const err = await stageFiles(envId, rid, [...(r.files ?? []).map(keepInput), { ...src, path }]);
  if (err) return void fail(`Couldn't mount ${label}`, err);
  const id = resourceOf(envId, rid)?.files?.find((f) => f.path === path)?.id;
  if (id && o.open !== false) openFile(id);
  toast({
    title: `${path.split("/").pop()} mounted in ${r.name}`,
    description: `At ${path}. Staged. Deploy to apply.`,
    tone: "success",
    undo: id ? () => removeFile(envId, id) : undefined,
  });
  return id;
}

/** Takes a file out of its service's list, no questions (Undo of a mount). */
async function removeFile(envId: ID, fileId: ID) {
  const a = fileOf(envId, fileId);
  if (!a) return;
  const err = await stageFiles(envId, a.owner.id, replaceInput(a.owner.files ?? [], fileId, null), (cur) => cur.filter((f) => f.id !== fileId));
  if (err) fail(`Couldn't remove ${a.file.name}`, err);
}

/**
 * Changes one file: `next` replaces its fields (a new source drops the old one). Resolves to an error message
 * (the panel shows it inline), or undefined.
 */
export async function updateFile(envId: ID, fileId: ID, next: Partial<FileMountInput>): Promise<string | undefined> {
  const a = fileOf(envId, fileId);
  if (!a) return "This file is gone: it was unmounted or the draft was discarded";
  const input: FileMountInput = { ...keepInput(a.file), ...next };
  if (next.content !== undefined || next.variable || next.shared) {
    if (next.content === undefined) delete input.content;
    if (!next.variable) delete input.variable;
    if (!next.shared) delete input.shared;
    if (next.variable || next.shared) delete input.sealed;
    if (next.content === undefined) delete input.encoding;
  }
  if (input.path !== a.file.path) {
    const bad = pathProblem(a.owner, input.path, fileId);
    if (bad) return bad;
    input.path = cleanFilePath(input.path);
  }
  const shown: Partial<FileView> = {};
  if (next.path) Object.assign(shown, { path: input.path, name: input.path.split("/").pop() });
  if (next.mode) shown.mode = next.mode;
  if (next.template !== undefined) shown.template = next.template;
  if (next.onChange) Object.assign(shown, { onChange: next.onChange, reloadSignal: input.reloadSignal, reloadCommand: input.reloadCommand }); // P2b live reload
  if (next.content !== undefined && !next.sealed && next.encoding !== "base64") Object.assign(shown, { content: next.content, digest: textDigest(next.content), sizeBytes: new TextEncoder().encode(next.content).length });
  return stageFiles(envId, a.owner.id, replaceInput(a.owner.files ?? [], fileId, input), (cur) => cur.map((f) => (f.id === fileId ? { ...f, ...shown } : f)));
}

/** Moves a file within its service; resolves to why not, or undefined. */
export function setFilePath(envId: ID, fileId: ID, path: string): Promise<string | undefined> {
  const a = fileOf(envId, fileId);
  if (!a) return Promise.resolve("This file is gone");
  if (cleanFilePath(path) === a.file.path) return Promise.resolve(undefined);
  return updateFile(envId, fileId, { path });
}

/** Why a file's content can't be read back (copied or downloaded as stored), or false. */
export function cannotRead(f: FileView | undefined): string | false {
  if (!f) return "Select a file first";
  return f.sealed ? "Secret: write-only. Replace its content in the file panel" : false;
}

/** The content as stored (inline when the view has it, else fetched): text, or base64 for uploads. */
export async function readContent(envId: ID, fileId: ID): Promise<FileContent> {
  const a = fileOf(envId, fileId);
  if (!a) throw new Error("This file is gone");
  if (a.file.content !== undefined) return { content: a.file.content, encoding: "", size: a.file.sizeBytes };
  const buf = new Uint8Array(await (await api.fileContent(a.owner.id, fileId)).arrayBuffer());
  return a.file.binary ? { content: toBase64(buf), encoding: "base64", size: buf.length } : decodeBytes(buf);
}

/** Copies a text file's content (variable files: the value as it would be mounted, secrets masked). */
export async function copyContent(envId: ID, fileId: ID) {
  const a = fileOf(envId, fileId);
  if (!a) return;
  if (a.file.binary) return fail(`Can't copy ${a.file.name}`, "It is a binary file. Download it instead.");
  try {
    const text = a.file.source === "variable" ? await (await api.fileContent(a.owner.id, fileId, { rendered: true })).text() : (await readContent(envId, fileId)).content;
    await navigator.clipboard.writeText(text);
    toast({ title: `Copied ${a.file.name}`, description: `${bytes(new TextEncoder().encode(text).length)} of ${a.file.source === "variable" ? `${a.file.variable}'s value` : "text"}.`, tone: "success", duration: getSetting("ui.feedback.copied_duration") });
  } catch (e) {
    fail(`Couldn't copy ${a.file.name}`, errorText(e));
  }
}

/** Saves the file as the browser downloads it; `rendered` fills ${{ }} as a deployment would (secrets masked). */
export async function downloadFile(envId: ID, fileId: ID, rendered = false) {
  const a = fileOf(envId, fileId);
  if (!a) return;
  try {
    const blob = await api.fileContent(a.owner.id, fileId, { rendered });
    const url = URL.createObjectURL(blob);
    const link = Object.assign(document.createElement("a"), { href: url, download: a.file.name });
    link.click();
    setTimeout(() => URL.revokeObjectURL(url), 1000);
  } catch (e) {
    fail(`Couldn't download ${a.file.name}`, errorText(e));
  }
}

/**
 * Detach (D46): a shared mount is only unmounted; an own file keeps its content as a new shared file
 * (staged first), then leaves the service. Both offer Undo.
 */
export async function detachFile(envId: ID, fileId: ID) {
  const a = fileOf(envId, fileId);
  if (!a) return;
  const { file: f, owner, index } = a;
  leave(envId, [fileId], owner.id);
  if (f.source === "shared") {
    const err = await stageFiles(envId, owner.id, replaceInput(owner.files ?? [], fileId, null), (cur) => cur.filter((x) => x.id !== fileId));
    if (err) return fail(`Couldn't detach ${f.name}`, err);
    return void toast({
      title: `${f.name} unmounted from ${owner.name}`,
      description: `The shared file ${f.shared} stays for the services that mount it. Staged.`,
      undo: () => mountFile(envId, owner.id, { path: f.path, mode: f.mode, shared: f.shared }, { open: false }),
    });
  }
  if (f.source === "variable") {
    const err = await stageFiles(envId, owner.id, replaceInput(owner.files ?? [], fileId, null), (cur) => cur.filter((x) => x.id !== fileId));
    if (err) return fail(`Couldn't detach ${f.name}`, err);
    return void toast({
      title: `${f.name} unmounted from ${owner.name}`,
      description: `Its content stays in the variable ${f.variable}. Staged.`,
      undo: () => mountFile(envId, owner.id, { path: f.path, mode: f.mode, variable: f.variable }, { open: false }),
    });
  }
  let content: FileContent;
  try {
    content = await readContent(envId, fileId);
  } catch (e) {
    return fail(`Couldn't read ${f.name} to keep it`, `${errorText(e)}. Download it first, then Delete instead.`);
  }
  const plan = detachPlan(owner.files ?? [], f, content, sharedFiles(envId).map((s) => s.name));
  const err1 = await stageShared(envId, plan.shared);
  if (err1) return fail(`Couldn't keep ${f.name} as a shared file`, err1);
  const err2 = await stageFiles(envId, owner.id, plan.files, (cur) => cur.filter((x) => x.id !== fileId));
  if (err2) {
    await stageShared(envId, { [plan.name]: null });
    return fail(`Couldn't detach ${f.name}`, err2);
  }
  toast({
    title: `${f.name} detached from ${owner.name}`,
    description: `Kept as the shared file ${plan.name}: mount it again from any service's Mount file menu. Staged.`,
    tone: "success",
    undo: async () => {
      const cur = resourceOf(envId, owner.id);
      if (!cur) return;
      const back = undoDetachPlan(cur.files ?? [], index, f, content, plan.name);
      const e = await stageFiles(envId, owner.id, back.files);
      if (e) return fail(`Couldn't put ${f.name} back`, e);
      // Mounted somewhere in the meantime: keep the shared copy.
      if (!sharedFiles(envId).find((s) => s.name === plan.name)?.mountedBy.length) await stageShared(envId, back.shared);
    },
  });
}

/**
 * Make shared (D46): an own file's content becomes a new shared file and the file mounts it, same path and place,
 * so other services can mount it too. Offers Undo (own content back, the shared copy removed if nothing else mounts it).
 */
export async function shareFile(envId: ID, fileId: ID) {
  const a = fileOf(envId, fileId);
  if (!a || a.file.source === "shared") return;
  const { file: f, owner } = a;
  const no = cannotShare(f);
  if (no) return fail(`Can't share ${f.name}`, no);
  let content: FileContent;
  try {
    content = await readContent(envId, fileId);
  } catch (e) {
    return fail(`Couldn't read ${f.name} to share it`, `${errorText(e)}. Check the file still exists, then try again.`);
  }
  const plan = sharePlan(f, content, sharedFiles(envId).map((s) => s.name));
  const err1 = await stageShared(envId, plan.shared);
  if (err1) return fail(`Couldn't make ${f.name} shared`, err1);
  const err2 = await updateFile(envId, fileId, plan.mount);
  if (err2) {
    await stageShared(envId, { [plan.name]: null });
    return fail(`Couldn't make ${f.name} shared`, err2);
  }
  toast({
    title: `${f.name} is now shared`,
    description: `${owner.name} mounts the shared file ${plan.name} at ${f.path}. Mount it in other services from their Files tab. Staged.`,
    tone: "success",
    undo: async () => {
      const e = await updateFile(envId, fileId, { content: content.content, encoding: content.encoding, sealed: f.sealed, ...(content.encoding === "" && { template: f.template }) });
      if (e) return fail(`Couldn't put ${f.name} back`, e);
      if (!sharedFiles(envId).find((s) => s.name === plan.name)?.mountedBy.length) await stageShared(envId, { [plan.name]: null });
    },
  });
}

/** Unshare: a shared mount becomes this service's own copy of the content (same path and place); the shared file stays for the others. Offers Undo. */
export async function unshareFile(envId: ID, fileId: ID) {
  const a = fileOf(envId, fileId);
  if (!a || a.file.source !== "shared" || !a.file.shared) return;
  const { file: f, owner } = a;
  const name = f.shared!;
  const sf = sharedFiles(envId).find((s) => s.name === name);
  const no = cannotUnshare(sf);
  if (no || !sf) return fail(`Can't unshare ${f.name}`, no || "The shared file is gone");
  let content: FileContent;
  try {
    content = sf.content !== undefined ? { content: sf.content, encoding: "", size: sf.sizeBytes } : await readContent(envId, fileId);
  } catch (e) {
    return fail(`Couldn't read ${name} to copy it`, `${errorText(e)}. Check the shared file still exists, then try again.`);
  }
  const err = await updateFile(envId, fileId, unsharePlan(sf, content));
  if (err) return fail(`Couldn't unshare ${f.name}`, err);
  const others = sf.mountedBy.filter((id) => id !== owner.id).map((id) => nameOf(envId, id));
  toast({
    title: `${f.name} is now ${owner.name}'s own copy`,
    description: `${others.length ? `${others.join(", ")} keep${others.length === 1 ? "s" : ""} mounting ${name}` : `The shared file ${name} stays, mounted nowhere`}. Edits here no longer reach other services. Staged.`,
    tone: "success",
    undo: async () => {
      const e = await updateFile(envId, fileId, { shared: name });
      if (e) fail(`Couldn't mount ${name} again`, e);
    },
  });
}

/** Delete: an own file leaves with its content (confirmed); a shared mount deletes the shared file everywhere (typed when others mount it). */
export async function deleteFile(envId: ID, fileId: ID) {
  const a = fileOf(envId, fileId);
  if (!a) return;
  const { file: f, owner, index } = a;
  if (f.source === "shared" && f.shared) return deleteShared(envId, f.shared);
  const ok = await confirm({
    title: `Delete ${f.name}?`,
    body: `${owner.name} stops seeing ${f.path}${f.source === "variable" ? ` (the variable ${f.variable} stays)` : " and its content is gone"} when you deploy. Staged, so you can still discard it in Review.`,
    confirmLabel: "Delete file",
    danger: true,
  });
  if (!ok) return;
  leave(envId, [fileId], owner.id);
  // Read first (best effort) so Undo can put the content back.
  const content = f.source === "variable" || f.sealed ? undefined : await readContent(envId, fileId).catch(() => undefined);
  const err = await stageFiles(envId, owner.id, replaceInput(owner.files ?? [], fileId, null), (cur) => cur.filter((x) => x.id !== fileId));
  if (err) return fail(`Couldn't delete ${f.name}`, err);
  const back: FileMountInput | undefined =
    f.source === "variable" ? { path: f.path, mode: f.mode, variable: f.variable } : content && { path: f.path, mode: f.mode, ...content, ...(content.encoding === "" && { template: f.template }) };
  toast({
    title: `${f.name} will be deleted`,
    description: "Staged. Deploy to apply.",
    undo: back
      ? async () => {
          const cur = resourceOf(envId, owner.id);
          const list = (cur?.files ?? []).map(keepInput);
          list.splice(index, 0, back);
          const e = await stageFiles(envId, owner.id, list);
          if (e) fail(`Couldn't put ${f.name} back`, e);
        }
      : undefined,
  });
}

/** Deletes a shared file and unmounts it from every service; typed confirmation naming the services that mount it. */
export async function deleteShared(envId: ID, name: string) {
  const sf = sharedFiles(envId).find((s) => s.name === name);
  if (!sf) return;
  const users = sf.mountedBy.map((id) => nameOf(envId, id));
  const ok = await confirm({
    title: `Delete the shared file ${name}?`,
    body: users.length
      ? `It is unmounted from ${users.join(", ")} and its content is gone when you deploy. Staged, so you can still discard it in Review.`
      : "Nothing mounts it. Its content is gone when you deploy. Staged, so you can still discard it in Review.",
    confirmLabel: "Delete shared file",
    danger: true,
    // ui.feedback.typed_confirm off: confirm() asks for a hold instead.
    typeToConfirm: users.length ? name : undefined,
  });
  if (!ok) return;
  for (const r of view(envId)?.resources ?? []) {
    const ids = (r.files ?? []).filter((x) => x.source === "shared" && x.shared === name).map((x) => x.id);
    if (ids.length) leave(envId, ids, r.id);
  }
  const err = await stageShared(envId, { [name]: null });
  if (err) return fail(`Couldn't delete ${name}`, err);
  toast({ title: `${name} will be deleted`, description: users.length ? `Unmounted from ${users.join(", ")}. Staged.` : "Staged. Deploy to apply." });
}

/** Reads a dropped or picked file for mounting: text stays text, anything else goes as base64. Refuses files over the limit. */
export async function readUpload(envId: ID, file: File): Promise<FileContent | { error: string }> {
  const max = fileMaxBytes(envId);
  const big = sizeError(file.name, file.size, max, (n) => bytes(n, 1));
  if (big) return { error: big };
  try {
    return decodeBytes(new Uint8Array(await file.arrayBuffer()));
  } catch (e) {
    return { error: `Couldn't read ${file.name}: ${errorText(e)}. Check that the file still exists and you can open it.` };
  }
}

/** Mounts an uploaded or dropped file as a new file of the service, at `path` or DEFAULT_DIR/<its name>. */
export async function mountUpload(envId: ID, rid: ID, file: File, path?: string) {
  const c = await readUpload(envId, file);
  if ("error" in c) return fail(`Can't mount ${file.name}`, c.error);
  return mountFile(envId, rid, { name: file.name, path, content: c.content, encoding: c.encoding });
}

/** Opens the browser's file picker and mounts what was picked. */
export function pickAndMount(envId: ID, rid: ID) {
  const input = Object.assign(document.createElement("input"), { type: "file" });
  input.onchange = () => {
    const f = input.files?.[0];
    if (f) void mountUpload(envId, rid, f);
  };
  input.click();
}

// Bucket operations shared by the node, its menu, the panel and the palette.
// Spec changes (add, delete, restore, max size, public read, rotate) are
// staged like every edit; object and key operations act at once, and the
// dangerous ones confirm first with a typed name (GitHub's repo-delete pattern).
import { useSyncExternalStore } from "react";
import { api } from "@/api/api";
import { qk } from "@/api/queries";
import type { Changeset, EnvironmentView, ID } from "@/api/types";
import { runAction } from "@/actions/registry";
import { queryClient } from "@/app/queryClient";
import { stagePlan } from "@/canvas/add/stage";
import { canvasHandle, startRename } from "@/canvas/handle";
import { copyText, resourceOf } from "@/canvas/ops";
import { bytes } from "@/lib/format";
import { errorText, stage } from "@/panel/ops";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { buckets } from "./api";
import { accessOf, publicObjectUrl, widening, type AccessConfig } from "./access";
import { count } from "./logic";
import { bucketOf, qkb, refreshBuckets, refreshObjects } from "./queries";
import { snippet, type SnippetId } from "./snippets";
import type { BucketKey, NewBucketKey } from "./types";

export const BUCKET_ICON = { kind: "lucide", value: "archive" } as const;

const fail = (title: string, e: unknown) => toast({ title, description: errorText(e), tone: "danger" });
const nameOf = (envId: ID, id: ID) => resourceOf(envId, id)?.name ?? bucketOf(envId, id)?.name ?? "the bucket";
const refreshEnv = (envId: ID) => queryClient.invalidateQueries({ queryKey: qk.env(envId) });
const setChangeset = (envId: ID, cs: Changeset | null) =>
  queryClient.setQueryData<EnvironmentView>(qk.env(envId), (v) => (v ? { ...v, changeset: cs && cs.changes.length ? cs : null } : v));

/** Config of the bucket resource (draft first): maxBytes and its access (public read, listing, folders, CORS). */
export function configOf(envId: ID, id: ID): { maxBytes: number } & AccessConfig {
  const c = (resourceOf(envId, id)?.config ?? {}) as { maxBytes?: number };
  return { ...c, maxBytes: c.maxBytes ?? 0, ...accessOf(c) };
}

/** Stages a new bucket where you are looking (or right-clicked), selects it and starts renaming it on the canvas. */
export async function addBucket(envId: ID, o: { name?: string; maxBytes?: number; publicRead?: boolean } = {}) {
  let ids: string[];
  try {
    ids = await stagePlan(envId, [{ name: o.name ?? "bucket", kind: "bucket", icon: { ...BUCKET_ICON }, config: { maxBytes: o.maxBytes ?? 0, publicRead: !!o.publicRead } }]);
  } catch {
    return; // ops showed why
  }
  const id = ids[0];
  if (!id) return;
  canvasHandle.get()?.select([id]);
  startRename(id);
  toast({
    title: `${nameOf(envId, id)} staged`,
    description: "Deploy to create the bucket, its first key and its variables (BUCKET, ENDPOINT, ACCESS_KEY_ID…).",
    tone: "success",
    action: { label: "Review", onClick: () => void runAction("canvas.review") },
  });
}

/** Stages deleting a bucket after a typed confirmation that explains the grace period. Offers Undo. */
export async function deleteBucket(envId: ID, id: ID) {
  const name = nameOf(envId, id);
  const b = bucketOf(envId, id);
  const data = b?.usage ? `its ${count(b.usage.objects)} objects (${bytes(b.usage.bytes, 1)})` : "its objects";
  const ok = await confirm({
    title: `Delete ${name}?`,
    body: b
      ? `When you deploy, S3 clients get NoSuchBucket at once and its keys stop working, but ${data} are kept for the grace period (s3.buckets.delete_grace, 7 days by default), so you can restore it from the canvas menu. After that the data is erased for good. Staged, so you can still discard it in Review.`
      : "It was never deployed, so there is no data: this only removes it from your draft.",
    confirmLabel: "Delete bucket",
    danger: true,
    typeToConfirm: b ? name : undefined,
  });
  if (!ok) return;
  let cs: Changeset;
  try {
    cs = await api.stageDelete(envId, id);
  } catch (e) {
    return fail(`Couldn't delete ${name}`, e);
  }
  setChangeset(envId, cs);
  const change = cs.changes.find((c) => c.op === "delete" && c.resourceId === id);
  toast({
    title: `${name} will be deleted`,
    description: "Staged. Deploy to apply; its data stays restorable for the grace period.",
    undo: change
      ? async () => {
          setChangeset(envId, await api.discardChange(envId, change.id));
          await refreshEnv(envId);
        }
      : undefined,
  });
}

/** Deletes every object after typing the bucket's name. Immediate, not staged: says so. */
export async function emptyBucket(envId: ID, id: ID) {
  const name = nameOf(envId, id);
  const b = bucketOf(envId, id);
  const what = b?.usage ? `all ${count(b.usage.objects)} objects (${bytes(b.usage.bytes, 1)})` : "every object";
  const ok = await confirm({
    title: `Empty ${name}?`,
    body: `This erases ${what} now. It isn't staged and there is no grace period: only a backup brings them back. The bucket, its keys and its variables stay.`,
    confirmLabel: "Empty bucket",
    danger: true,
    typeToConfirm: name,
  });
  if (!ok) return;
  // The server deletes up to s3.api.bulk_max objects per call and says when more remain.
  const all = async () => {
    let n = 0;
    for (;;) {
      const r = await buckets.empty(envId, id, name);
      n += r.deleted;
      if (!r.truncated || !r.deleted) return n;
    }
  };
  await toast
    .promise(all(), {
      loading: `Emptying ${name}…`,
      success: (n) => ({ title: `${name} is empty`, description: `${count(n)} objects deleted.` }),
      error: (e) => ({ title: `Couldn't empty ${name}`, description: errorText(e) }),
    })
    .catch(() => {});
  void refreshBuckets(envId);
  refreshObjects(envId, id);
}

/** Erases a deleted bucket's data now instead of at the end of its grace period, after typing its S3 name. */
export async function eraseBucket(envId: ID, id: ID) {
  const b = bucketOf(envId, id);
  if (!b?.deletedAt) return toast({ title: "Only deleted buckets can be erased", description: "Delete the bucket and deploy first; to remove just its objects, use Empty bucket.", tone: "info" });
  const what = b.usage ? `its ${count(b.usage.objects)} objects (${bytes(b.usage.bytes, 1)}) and keys` : "its objects and keys";
  const ok = await confirm({
    title: `Erase ${b.name} now?`,
    body: `This erases ${what} for good, without waiting for the grace period${b.restoreUntil ? ` (until ${new Date(b.restoreUntil).toLocaleString()})` : ""}. It can't be restored afterwards; only a backup brings the data back.`,
    confirmLabel: "Erase for good",
    danger: true,
    typeToConfirm: b.s3Name,
  });
  if (!ok) return;
  try {
    await buckets.erase(envId, id, b.s3Name);
    toast({ title: `${b.name} erased`, description: `${b.s3Name} and its data are gone.`, tone: "success" });
  } catch (e) {
    fail(`Couldn't erase ${b.name}`, e);
  }
  void refreshBuckets(envId);
}

/** Re-stages a bucket deleted within its grace period (same id, same data). */
export async function restoreBucket(envId: ID, id: ID) {
  const name = nameOf(envId, id);
  try {
    await buckets.restore(envId, id);
  } catch (e) {
    return fail(`Couldn't restore ${name}`, e);
  }
  await Promise.all([refreshEnv(envId), refreshBuckets(envId)]);
  toast({ title: `${name} restore staged`, description: "Deploy to bring it back with its objects and keys.", tone: "success", action: { label: "Review", onClick: () => void runAction("canvas.review") } });
}

/** Stages a new max size (0 = no limit). */
export async function setMaxBytes(envId: ID, id: ID, maxBytes: number) {
  const cs = await stage(envId, id, { config: { ...configOf(envId, id), maxBytes } }, "max size");
  await refreshEnv(envId); // a bucket staged but never deployed lives in the draft: the optimistic patch can miss it
  return cs;
}

/**
 * Stages a change to public access or CORS rules (D164). Anything that
 * exposes more than before asks first and says exactly what becomes
 * reachable; narrowing never asks. Resolves false when cancelled.
 */
export async function setAccess(envId: ID, id: ID, change: Partial<AccessConfig>, what = "access setting"): Promise<boolean> {
  const cur = configOf(envId, id);
  const next = { ...cur, ...change };
  const ask = widening(nameOf(envId, id), cur, next);
  if (ask && !(await confirm({ ...ask, danger: true }))) return false;
  await stage(envId, id, { config: next }, what); // a refusal is toasted by stage, with the server's why and fix
  await refreshEnv(envId); // a bucket staged but never deployed lives in the draft: the optimistic patch can miss it
  return true;
}

/** Public read on (asks first, saying what becomes reachable) or off. */
export const setPublic = (envId: ID, id: ID, on: boolean) => setAccess(envId, id, { publicRead: on }, on ? "public read" : "private bucket");

/** Copies an object's public URL (the bucket's first public base URL), or says why there is none. */
export async function copyPublicUrl(envId: ID, id: ID, key: string) {
  const base = bucketOf(envId, id)?.publicUrls?.[0];
  if (!base) return toast({ title: "Not public yet", description: "Make the bucket public in its Access tab and deploy; until then use a presigned link.", tone: "info" });
  await copyText(publicObjectUrl(base, key), "Public URL");
}

// ---- keys ----

type Revealed = { bucketId: ID; envId: ID; key: NewBucketKey; rotated?: boolean };
let revealed: Revealed | null = null;
const listeners = new Set<() => void>();
const emit = () => listeners.forEach((f) => f());

/** The key whose secret is on screen (shown once). */
export function useRevealed() {
  return useSyncExternalStore(
    (f) => {
      listeners.add(f);
      return () => listeners.delete(f);
    },
    () => revealed,
  );
}
export function reveal(r: Revealed | null) {
  revealed = r;
  emit();
}

export async function createKey(envId: ID, id: ID, input: { name: string; permission: BucketKey["permission"]; expiresAt?: string }): Promise<string | undefined> {
  try {
    const key = await buckets.createKey(envId, id, input);
    void queryClient.invalidateQueries({ queryKey: qkb.keys(envId, id) });
    void refreshBuckets(envId);
    reveal({ envId, bucketId: id, key });
  } catch (e) {
    return errorText(e);
  }
}

export async function revokeKey(envId: ID, id: ID, k: BucketKey) {
  const ok = await confirm({
    title: `Revoke ${k.name}?`,
    body: `${k.accessKeyId} stops working at once: anything still using it gets AccessDenied. This can't be undone; make a new key if you need one again.`,
    confirmLabel: "Revoke key",
    danger: true,
  });
  if (!ok) return;
  try {
    await buckets.revokeKey(envId, id, k.id);
    toast({ title: `Revoked ${k.name}`, description: k.accessKeyId, tone: "success" });
  } catch (e) {
    fail(`Couldn't revoke ${k.name}`, e);
  }
  void queryClient.invalidateQueries({ queryKey: qkb.keys(envId, id) });
  void refreshBuckets(envId);
}

/** New key staged into the bucket's variables; the old one keeps working until revoked. Opens the Keys tab to show the secret. */
export async function rotateKeys(envId: ID, id: ID) {
  const name = nameOf(envId, id);
  const ok = await confirm({
    title: `Rotate ${name}'s keys?`,
    body: "A new key is made and staged into the bucket's variables (ACCESS_KEY_ID, SECRET_ACCESS_KEY and their AWS_ twins), so services pick it up on the next deploy. The old key keeps working until you revoke it, so nothing breaks in between.",
    confirmLabel: "Rotate",
  });
  if (!ok) return;
  canvasHandle.get()?.openResource(id, "keys");
  try {
    const key = await buckets.rotateKeys(envId, id);
    reveal({ envId, bucketId: id, key, rotated: true });
  } catch (e) {
    return fail(`Couldn't rotate ${name}'s keys`, e);
  }
  void queryClient.invalidateQueries({ queryKey: qkb.keys(envId, id) });
  void refreshEnv(envId);
}

// ---- copy ----

/** The bucket's current key (the one its variables hold), fetched when not cached. */
async function currentKey(envId: ID, id: ID): Promise<BucketKey | undefined> {
  const keys = await queryClient.fetchQuery({ queryKey: qkb.keys(envId, id), queryFn: () => buckets.keys(envId, id), staleTime: 30_000 });
  return keys.find((k) => k.current) ?? keys[0];
}

export async function copyField(envId: ID, id: ID, field: "s3Name" | "endpoint" | "accessKeyId" | "publicUrl") {
  const b = bucketOf(envId, id);
  if (!b) return toast({ title: "Not deployed yet", description: "The bucket gets its S3 name, endpoint and keys when you deploy it.", tone: "info" });
  if (field === "accessKeyId") {
    try {
      const k = await currentKey(envId, id);
      if (!k) return toast({ title: "No keys", description: "This bucket has no key. Make one in the Keys tab.", tone: "info" });
      return copyText(k.accessKeyId, "ACCESS_KEY_ID");
    } catch (e) {
      return fail("Couldn't load the keys", e);
    }
  }
  if (field === "publicUrl") {
    const u = b.publicUrls?.[0];
    if (!u) return toast({ title: "Not public", description: "Make the bucket public in its Access tab and deploy; until then share objects with presigned links.", tone: "info" });
    return copyText(u, "public URL");
  }
  copyText(b[field], field === "s3Name" ? "S3 name" : "endpoint");
}

export async function copySnippet(envId: ID, id: ID, which: SnippetId) {
  const b = bucketOf(envId, id);
  if (!b) return toast({ title: "Not deployed yet", description: "Snippets need the bucket's endpoint and key, which it gets when you deploy it.", tone: "info" });
  let k: BucketKey | undefined;
  try {
    k = await currentKey(envId, id);
  } catch (e) {
    return fail("Couldn't load the keys", e);
  }
  copyText(snippet(which, { endpoint: b.endpoint, region: b.region, bucket: b.s3Name, accessKeyId: k?.accessKeyId ?? "<access key id>" }, b.name.toLowerCase().replace(/[^a-z0-9]+/g, "-")), "snippet");
}

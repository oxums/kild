// Key-value operations shared by the card, its menus, the panel and the
// palette. Adding and deleting a store are staged like every edit; key
// operations act at once. Dangerous ones confirm first (Clear namespace and
// Rotate tokens by typing the store's name, GitHub's repo-delete pattern;
// deleting keys with a confirmation that names them).
import { runAction } from "@/actions/registry";
import { ApiError } from "@/api/api";
import type { ID } from "@/api/types";
import { stagePlan } from "@/canvas/add/stage";
import { canvasHandle, startRename } from "@/canvas/handle";
import { copyText, resourceOf } from "@/canvas/ops";
import { copyText as copyLater } from "@/panel/CopyButton";
import { errorText } from "@/panel/ops";
import { connectTo } from "@/templates/ops";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { kvApi } from "./api";
import { compact, connectVariables, countdown, downloadName, exportName, keyText, nsLabel, shownKey, valueBytes, valueText } from "./logic";
import { dropKeys, kvOf, notFound, patchRow, refreshKV } from "./queries";
import type { ImportResult, KVRotation, KVValue, PutInput, PutResult } from "./types";

export const KV_ICON = { kind: "lucide", value: "key-round" } as const;

const fail = (title: string, e: unknown) => toast({ title, description: errorText(e), tone: "danger" });
const nameOf = (envId: ID, id: ID) => resourceOf(envId, id)?.name ?? kvOf(id)?.name ?? "the store";
const plural = (n: number, one: string, many = `${one}s`) => `${compact(n)} ${n === 1 ? one : many}`;
const quoted = (keys: readonly string[], max = 3) => keys.slice(0, max).map(shownKey).map((k) => `“${k.length > 60 ? `${k.slice(0, 59)}…` : k}”`).join(", ") + (keys.length > max ? ` and ${keys.length - max} more` : "");

/** A version check failed: the key changed (or appeared, or went) since it was read. */
export const isConflict = (e: unknown) => e instanceof ApiError && e.status === 412;
/** The version the server has now, from a 412 problem; 0: the key is absent; undefined: not said. */
export const conflictVersion = (e: unknown) => {
  const v = e instanceof ApiError ? e.problem?.currentVersion : undefined;
  return typeof v === "number" ? v : undefined;
};

/** Opens the store's panel on a tab (the canvas selects it). */
export const openKV = (id: ID, tab = "keys") => canvasHandle.get()?.openResource(id, tab);

/** Stages a new key-value store where you are looking, selects it and starts renaming it on the canvas. */
export async function addKV(envId: ID, name = "kv") {
  let ids: string[];
  try {
    ids = await stagePlan(envId, [{ name, kind: "kv", icon: { ...KV_ICON }, config: {} }]);
  } catch {
    return; // stagePlan showed why
  }
  const id = ids[0];
  if (!id) return;
  canvasHandle.get()?.select([id]);
  startRename(id);
  toast({
    title: `${nameOf(envId, id)} staged`,
    description: "Deploy to create the store and its variables (KV_URL, KV_TOKEN). Then connect services to it from their menu: Connect to key-value.",
    tone: "success",
    action: { label: "Review", onClick: () => void runAction("canvas.review") },
  });
}

/** Writes a value. Resolves the result, or throws the ApiError so the editor can explain a 412 in place. */
export async function putValue(id: ID, input: PutInput): Promise<PutResult> {
  const out = await kvApi.put(id, input);
  patchRow(id, input.key, { version: out.version, expiresAt: out.expiresAt });
  void refreshKV(id);
  return out;
}

/**
 * Deletes keys after a confirmation that names them. One key carries the
 * version the list showed: when someone changed it since, it asks again.
 */
export async function deleteKeys(envId: ID, id: ID, ns: string, keys: string[], ifVersion?: number): Promise<boolean> {
  if (!keys.length) return false;
  const name = nameOf(envId, id);
  const ok = await confirm({
    title: keys.length === 1 ? `Delete ${quoted(keys)}?` : `Delete ${plural(keys.length, "key")}?`,
    body: `${keys.length === 1 ? "It goes" : `${quoted(keys)} go`} from ${name}${ns ? ` (namespace ${ns})` : ""} for good: services reading ${keys.length === 1 ? "it" : "them"} get “not found” at once. Export first if you may need ${keys.length === 1 ? "it" : "them"} back.`,
    confirmLabel: keys.length === 1 ? "Delete key" : `Delete ${compact(keys.length)} keys`,
    danger: true,
  });
  if (!ok) return false;
  const go = async (v?: number): Promise<boolean> => {
    try {
      const n = await kvApi.remove(id, ns, keys, keys.length === 1 ? v : undefined);
      dropKeys(id, keys);
      void refreshKV(id);
      toast({
        title: n ? `${plural(n, "key")} deleted from ${name}` : "Nothing to delete",
        description: n ? undefined : "Those keys were already gone: they expired, or someone else deleted them.",
        tone: n ? "success" : "info",
      });
      return true;
    } catch (e) {
      if (isConflict(e) && v !== undefined) {
        const now = conflictVersion(e);
        if (now === 0) {
          dropKeys(id, keys);
          toast({ title: "Already gone", description: `${quoted(keys)} was deleted or expired since the list loaded.`, tone: "info" });
          return true;
        }
        const again = await confirm({
          title: "It changed since you looked",
          body: `Someone wrote ${quoted(keys)} after the list loaded${now ? ` (now version ${now})` : ""}. Delete the new value too?`,
          confirmLabel: "Delete anyway",
          danger: true,
        });
        return again ? go(undefined) : false;
      }
      fail(`Couldn't delete from ${name}`, e);
      return false;
    }
  };
  return go(ifVersion);
}

/** Sets or removes a key's expiry (ttlMs 0: never). */
export async function expireKey(envId: ID, id: ID, ns: string, key: string, ttlMs: number): Promise<boolean> {
  try {
    const out = await kvApi.expire(id, ns, key, ttlMs);
    patchRow(id, key, { version: out.version, expiresAt: out.expiresAt });
    void refreshKV(id);
    toast({ title: ttlMs ? `“${shownKey(key)}” expires in ${countdown(ttlMs)}` : `“${shownKey(key)}” never expires now`, tone: "success", duration: 2500 });
    return true;
  } catch (e) {
    if (notFound(e)) {
      dropKeys(id, [key]);
      toast({ title: `“${shownKey(key)}” is gone`, description: "It expired or was deleted before the new expiry reached it. Nothing to change.", tone: "info" });
      return false;
    }
    fail(`Couldn't set the expiry of “${shownKey(key)}” in ${nameOf(envId, id)}`, e);
    return false;
  }
}

/** Deletes every key of one namespace; the dialog has already checked the typed name (the server checks it again). */
export async function clearNamespace(envId: ID, id: ID, ns: string, typed: string): Promise<boolean> {
  const name = nameOf(envId, id);
  try {
    const n = await kvApi.clear(id, ns, typed);
    void refreshKV(id);
    toast({ title: `Cleared ${nsLabel(ns)} in ${name}`, description: `${plural(n, "key")} deleted.`, tone: "success" });
    return true;
  } catch (e) {
    fail(`Couldn't clear ${nsLabel(ns)} in ${name}`, e);
    return false;
  }
}

/** New token generation; the dialog shows the result. */
export async function rotate(envId: ID, id: ID, typed: string, redeploy: boolean): Promise<KVRotation | null> {
  try {
    const r = await kvApi.rotate(id, typed, redeploy);
    void refreshKV(id);
    return r;
  } catch (e) {
    fail(`Couldn't rotate the tokens of ${nameOf(envId, id)}`, e);
    return null;
  }
}

/** Saves bytes as a file through a temporary link. */
export function saveBlob(blob: Blob, name: string) {
  const url = URL.createObjectURL(blob);
  const a = Object.assign(document.createElement("a"), { href: url, download: name });
  document.body.append(a);
  a.click();
  a.remove();
  setTimeout(() => URL.revokeObjectURL(url), 1000);
}

/** Downloads one namespace (or every one) as NDJSON, the same shape Import reads. */
export async function exportKeys(envId: ID, id: ID, ns?: string): Promise<boolean> {
  const name = nameOf(envId, id);
  try {
    saveBlob(await kvApi.exportFile(id, ns), exportName(name, ns));
    return true;
  } catch (e) {
    fail(`Couldn't export ${name}`, e);
    return false;
  }
}

/** Streams an NDJSON file in; the dialog shows progress and the result. */
export async function importKeys(envId: ID, id: ID, ns: string, file: Blob, progress?: (sent: number) => void): Promise<ImportResult | null> {
  try {
    const r = await kvApi.importFile(id, ns, file, progress);
    void refreshKV(id);
    return r;
  } catch (e) {
    fail(`Couldn't import into ${nameOf(envId, id)}`, e);
    return null;
  }
}

/** Copies a key's value, read inside the click (ClipboardItem keeps Safari's permission). Binary values copy as base64. */
export async function copyValue(id: ID, ns: string, key: string, known?: KVValue) {
  if (await copyLater(known ? valueText(known) : () => kvApi.value(id, ns, key).then(valueText), "value")) toast({ title: `Copied the value of “${shownKey(key)}”`, tone: "success", duration: 2000 });
}

/** Copies a key as shown: a byte that is not UTF-8 as \xNN. */
export const copyKey = (key: string) => copyText(keyText(key), "key");

/** Copies several keys, one a line. */
export const copyKeys = (keys: readonly string[]) => copyLater(keys.map(keyText).join("\n"), "keys").then((ok) => ok && toast({ title: `Copied ${plural(keys.length, "key")}`, tone: "success", duration: 2000 }));

export function downloadValue(v: KVValue) {
  saveBlob(new Blob([valueBytes(v) as BlobPart], { type: v.contentType || "application/octet-stream" }), downloadName(v.key, v.contentType));
}

/** Copies KV_URL (from the view, read now when not loaded). */
export async function copyUrl(envId: ID, id: ID) {
  try {
    copyText(kvOf(id)?.url ?? (await kvApi.view(id)).url, "KV_URL");
  } catch (e) {
    if (notFound(e)) toast({ title: `${nameOf(envId, id)} isn't deployed yet`, description: "Its address and tokens exist once it is created: deploy it first (Review in the canvas bar).", tone: "info" });
    else fail("Couldn't read the store's address", e);
  }
}

/**
 * Copies a token without showing it (a toast would put a secret on screen).
 * Read only now, inside the click. Needs manage permission; the server audits the read.
 */
export async function copyToken(envId: ID, id: ID, which: "token" | "readToken" = "token") {
  const label = which === "token" ? "KV_TOKEN" : "KV_READ_TOKEN";
  if (!(await copyLater(() => kvApi.connection(id).then((c) => c[which]), label))) return;
  toast({
    title: `Copied ${label} of ${nameOf(envId, id)}`,
    description: which === "token" ? "It can read and write. Keep it secret; Rotate tokens revokes it." : "It can only read. Rotate tokens revokes it.",
    tone: "success",
    duration: 3000,
  });
}

/** Stages <NAME>_KV_URL and <NAME>_KV_TOKEN on the service as references to the store (D42: the reference draws the wire). */
export function connectToKV(envId: ID, kvId: ID, serviceId: ID) {
  const s = resourceOf(envId, kvId);
  if (!s) return Promise.resolve(false);
  return connectTo(envId, kvId, serviceId, connectVariables(s.name));
}

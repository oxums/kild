// Object operations shared by the browser's rows, menus, toolbar and keys.
// Unlike resource edits these are not staged: objects change at once, so
// every destructive one confirms first and says so.
import { copy, errorText } from "@/panel/ops";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { buckets } from "../api";
import { bucketSetting } from "../config";
import { baseName, count, isFolderKey } from "../logic";
import { bucketOf, refreshBuckets, refreshObjects } from "../queries";
import { recent } from "./upload";

/** Re-lists the folders holding `keys` in the object browser, and the bucket's usage. */
const refresh = (envId: string, id: string, keys: string[]) => {
  refreshObjects(envId, id, keys);
  void refreshBuckets(envId);
};
const fail = (title: string, e: unknown) => void toast({ tone: "danger", title, description: errorText(e) });

export async function download(envId: string, id: string, key: string) {
  try {
    const href = await buckets.objectUrl(envId, id, key, { download: true });
    const a = document.createElement("a");
    a.href = href;
    a.download = baseName(key);
    a.rel = "noopener";
    document.body.append(a);
    a.click();
    a.remove();
    if (href.startsWith("blob:")) setTimeout(() => URL.revokeObjectURL(href), 30_000);
  } catch (e) {
    fail(`Couldn't download ${baseName(key)}`, e);
  }
}

/** `asFile`: the link makes browsers save the file instead of showing it. */
export async function copyPresigned(envId: string, id: string, key: string, seconds: number, label: string, asFile = false) {
  try {
    const p = await buckets.presign(envId, id, { key, method: "GET", expiresSeconds: seconds, download: asFile || undefined });
    await navigator.clipboard.writeText(p.url);
    toast({ tone: "success", title: asFile ? "Copied presigned download link" : "Copied presigned link", description: `Anyone with it can download ${baseName(key)} for ${label}, until ${new Date(p.expiresAt).toLocaleString()}.` });
  } catch (e) {
    fail("Couldn't make a presigned link", e);
  }
}

export const copyKey = (key: string) => copy(key, "key");

/** Deletes objects and folders after a confirmation; typed (the bucket's name) for folders and big batches. */
export async function removeKeys(envId: string, id: string, keys: string[]): Promise<boolean> {
  if (!keys.length) return false;
  const folders = keys.filter(isFolderKey);
  const files = keys.filter((k) => !isFolderKey(k));
  const name = bucketOf(envId, id)?.name ?? "";
  const big = folders.length > 0 || keys.length > bucketSetting("ui.buckets.typed_delete_threshold");
  const what = keys.length === 1 ? `“${baseName(keys[0]!)}”${folders.length ? " and everything in it" : ""}` : `${count(keys.length)} items${folders.length ? `, including ${folders.length} ${folders.length === 1 ? "folder" : "folders"} and everything in them` : ""}`;
  const ok = await confirm({
    title: keys.length === 1 ? `Delete ${folders.length ? "folder " : ""}“${baseName(keys[0]!)}”?` : `Delete ${count(keys.length)} items?`,
    body: `${what} ${keys.length === 1 && !folders.length ? "is" : "are"} erased from the bucket right away. Objects aren't staged and buckets keep no versions, so this can't be undone. Services reading them get 404 from now on.`,
    confirmLabel: "Delete",
    danger: true,
    typeToConfirm: big && name ? name : undefined,
  });
  if (!ok) return false;
  try {
    let n = 0;
    if (files.length) n += (await buckets.remove(envId, id, { keys: files })).deleted;
    // A folder is deleted s3.api.bulk_max objects per call; the server says when more remain.
    for (const f of folders)
      for (;;) {
        const r = await buckets.remove(envId, id, { prefix: f });
        n += r.deleted;
        if (!r.truncated || !r.deleted) break;
      }
    toast({ title: `Deleted ${count(n)} ${n === 1 ? "object" : "objects"}` });
    return true;
  } catch (e) {
    fail("Couldn't delete", e);
    return false;
  } finally {
    refresh(envId, id, keys);
  }
}

/** Rename or move (copy, then delete the source). Resolves to an error message for the dialog, or undefined. */
export async function move(envId: string, id: string, from: string, to: string): Promise<string | undefined> {
  if (from === to) return;
  try {
    await buckets.copy(envId, id, { from, to, move: true });
    recent.set(to, Date.now());
    refresh(envId, id, [from, to]);
  } catch (e) {
    return errorText(e);
  }
}

/** A zero-byte "name/" marker, like the S3 console's Create folder. Resolves to an error message, or undefined. */
export async function newFolder(envId: string, id: string, key: string): Promise<string | undefined> {
  try {
    await buckets.put(envId, id, key, new Blob([]), { contentType: "application/x-directory" });
    recent.set(key, Date.now());
    refresh(envId, id, [key]);
  } catch (e) {
    return errorText(e);
  }
}

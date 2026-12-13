// Uploads into a service or volume: one queue per target (outside React, so
// uploads keep going when the browser closes), reusing the bucket browser's
// UploadQueue (per-file progress, cancel, retry, byte-weighted totals). Each
// file goes up in chunks (ui.files.upload_chunk_bytes); a retry carries on
// from the last chunk the server confirmed, and a 409 Upload-Offset resumes
// from wherever the server is (tus-style, see logic.uploadChunked).
import { queryClient } from "@/app/queryClient";
import { errorText } from "@/panel/ops";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { UploadQueue } from "@/buckets/uploads";
import { files } from "./api";
import { fileSetting } from "./config";
import { baseName, clean, foldersFor, join, uploadChunked } from "./logic";

export const qkf = {
  all: (id: string) => ["files", id] as const,
  list: (id: string, replica: number | undefined, path: string) => ["files", id, replica ?? -1, path] as const,
};
const changed = new Set<(id: string) => void>();
/** Open browsers reload their loaded folders when files of `id` change. */
export function onFilesChanged(f: (id: string) => void): () => void {
  changed.add(f);
  return () => void changed.delete(f);
}
export function refreshFiles(id: string) {
  changed.forEach((f) => f(id));
  return queryClient.invalidateQueries({ queryKey: qkf.all(id) });
}

/** Paths written moments ago: their rows spring in once (your own action, not a load). */
export const recent = new Map<string, number>();
export const isRecent = (path: string, within = 1500) => Date.now() - (recent.get(path) ?? 0) < within;

const queues = new Map<string, UploadQueue>();
/** Per queued path: replace an existing file? */
const overwrite = new Map<string, boolean>();
/** Per queued path: bytes the server confirmed, for the same file, so a retry resumes. */
const confirmed = new Map<string, { file: Blob; offset: number }>();

const qid = (id: string, replica?: number) => `${id}@${replica ?? -1}`;

export function queueFor(id: string, replica: number | undefined, label = "the service"): UploadQueue {
  const k = qid(id, replica);
  let q = queues.get(k);
  if (q) return q;
  const reported = new Set<string>();
  let refresh: ReturnType<typeof setTimeout> | undefined;
  q = new UploadQueue(
    async (item, signal, onProgress) => {
      const key = `${k}:${item.key}`;
      const prev = confirmed.get(key);
      const start = prev?.file === item.file ? prev.offset : 0;
      if (start) onProgress(start);
      await uploadChunked((body, o) => files.put(id, item.key, body, o, replica), item.file, {
        chunk: fileSetting("ui.files.upload_chunk_bytes"),
        overwrite: overwrite.get(key) ?? false,
        start,
        signal,
        onOffset: (n) => {
          confirmed.set(key, { file: item.file, offset: n });
          onProgress(n);
        },
      });
      confirmed.delete(key);
      overwrite.delete(key);
      recent.set(item.key, Date.now());
    },
    () => fileSetting("ui.files.upload_concurrency"),
    () => {
      clearTimeout(refresh);
      refresh = setTimeout(() => void refreshFiles(id), 300);
      if (q!.busy) return;
      const batch = q!.items.filter((x) => (x.state === "done" || x.state === "failed") && !reported.has(x.id));
      batch.forEach((x) => reported.add(x.id));
      const done = batch.filter((x) => x.state === "done").length;
      const failed = batch.filter((x) => x.state === "failed");
      if (failed.length)
        toast({
          tone: "danger",
          title: `${failed.length} ${failed.length === 1 ? "upload" : "uploads"} to ${label} failed`,
          description: `${failed[0]!.name}: ${failed[0]!.error ?? "unknown error"}${done ? ` · ${done} uploaded` : ""}. Retry resumes from the last confirmed chunk.`,
          action: { label: "Retry failed", onClick: () => q!.retryFailed() },
          duration: Infinity,
        });
      else if (done) toast({ tone: "success", title: `Uploaded ${done} ${done === 1 ? "file" : "files"} to ${label}` });
    },
    errorText,
  );
  queues.set(k, q);
  return q;
}

/**
 * Queues files (each with its path relative to `dir`, folders kept). Names that
 * already exist in `dir` ask once whether to replace them; folders a dropped
 * tree needs are made first (mkdir -p). Files over the server's limit are
 * refused up front with the setting to raise.
 */
export async function uploadInto(o: { id: string; replica?: number; label: string; dir: string; existing: string[]; maxBytes: number; items: { file: File; rel: string }[] }) {
  if (!o.items.length) return;
  const big = o.items.filter((x) => x.file.size > o.maxBytes);
  if (big.length)
    toast({
      tone: "danger",
      title: `${big.length === 1 ? big[0]!.file.name : `${big.length} files`} too large to upload`,
      description: `The limit here is files.max_upload_bytes (${Math.round(o.maxBytes / 2 ** 20)} MiB). An admin can raise it in Settings → Config, or copy the file with kild cp.`,
    });
  let items = o.items.filter((x) => x.file.size <= o.maxBytes);
  const top = (rel: string) => clean(rel).split("/").filter(Boolean)[0] ?? rel;
  const clash = [...new Set(items.map((x) => top(x.rel)).filter((n) => o.existing.includes(n)))];
  let replace = false;
  if (clash.length) {
    replace = await confirm({
      title: clash.length === 1 ? `Replace “${clash[0]}”?` : `Replace ${clash.length} items?`,
      body: `${clash.length === 1 ? "It already exists" : `${clash.slice(0, 3).join(", ")}${clash.length > 3 ? "…" : ""} already exist`} in ${o.dir}. Replacing overwrites ${clash.length === 1 ? "it" : "them"}; files are not versioned, so the old content is gone. Cancel uploads only the new ones.`,
      confirmLabel: "Replace",
      danger: true,
    });
    if (!replace) items = items.filter((x) => !clash.includes(top(x.rel)));
  }
  if (!items.length) return;
  try {
    for (const d of foldersFor(o.dir, items.map((x) => x.rel))) await files.mkdir(o.id, d, true, o.replica);
  } catch (e) {
    return void toast({ tone: "danger", title: "Couldn't create the folders for the upload", description: errorText(e) });
  }
  const k = qid(o.id, o.replica);
  const add = items.map((x) => {
    const path = join(o.dir, x.rel);
    overwrite.set(`${k}:${path}`, replace);
    return { file: x.file as Blob, key: path, name: baseName(path) };
  });
  queueFor(o.id, o.replica, o.label).add(add);
}

/** Opens the system picker; resolves with the choice (empty when cancelled). */
export function pick(dir: boolean): Promise<{ file: File; rel: string }[]> {
  return new Promise((resolve) => {
    const input = document.createElement("input");
    input.type = "file";
    input.multiple = true;
    if (dir) input.webkitdirectory = true;
    input.addEventListener("change", () => resolve([...(input.files ?? [])].map((file) => ({ file, rel: file.webkitRelativePath || file.name }))), { once: true });
    input.addEventListener("cancel", () => resolve([]), { once: true });
    input.click();
  });
}

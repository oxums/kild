// Uploads into a bucket: one queue per bucket (outside React, so uploads keep
// going when the panel closes), the file pickers, and turning a drop of files
// and folders into keys that keep their relative paths.
import { errorText } from "@/panel/ops";
import { toast } from "@/ui/toast";
import { buckets } from "../api";
import { bucketSetting } from "../config";
import { uploadKey } from "../logic";
import { bucketOf, refreshBuckets, refreshObjects } from "../queries";
import { UploadQueue } from "../uploads";

const queues = new Map<string, UploadQueue>();
/** Keys uploaded or created moments ago, with when: their rows spring in once (your own action, not a load). */
export const recent = new Map<string, number>();
export const isRecent = (key: string, within = 1500) => Date.now() - (recent.get(key) ?? 0) < within;

export function queueFor(envId: string, bucketId: string): UploadQueue {
  const id = `${envId}/${bucketId}`;
  let q = queues.get(id);
  if (q) return q;
  const reported = new Set<string>();
  let refresh: ReturnType<typeof setTimeout> | undefined;
  const landed = new Set<string>();
  q = new UploadQueue(
    (item, signal, onProgress) =>
      buckets.put(envId, bucketId, item.key, item.file, { signal, onProgress: (sent) => onProgress(sent) }).then(() => {
        recent.set(item.key, Date.now());
        landed.add(item.key);
      }),
    () => bucketSetting("ui.buckets.upload_concurrency"),
    () => {
      // Files appear as they land, without a refetch per file.
      clearTimeout(refresh);
      refresh = setTimeout(() => {
        if (landed.size) refreshObjects(envId, bucketId, [...landed]);
        landed.clear();
        void refreshBuckets(envId);
      }, 400);
      if (q!.busy) return;
      const batch = q!.items.filter((x) => (x.state === "done" || x.state === "failed") && !reported.has(x.id));
      batch.forEach((x) => reported.add(x.id));
      const done = batch.filter((x) => x.state === "done").length;
      const failed = batch.filter((x) => x.state === "failed");
      const name = bucketOf(envId, bucketId)?.name ?? "the bucket";
      if (failed.length)
        toast({
          tone: "danger",
          title: `${failed.length} ${failed.length === 1 ? "upload" : "uploads"} to ${name} failed`,
          description: `${failed[0]!.name}: ${failed[0]!.error ?? "unknown error"}${done ? ` · ${done} uploaded` : ""}`,
          action: { label: "Retry failed", onClick: () => q!.retryFailed() },
          duration: Infinity,
        });
      else if (done) toast({ tone: "success", title: `Uploaded ${done} ${done === 1 ? "file" : "files"} to ${name}` });
    },
    errorText,
  );
  queues.set(id, q);
  return q;
}

export function uploadFiles(envId: string, bucketId: string, files: { file: File; key: string }[]) {
  if (files.length) queueFor(envId, bucketId).add(files.map((f) => ({ file: f.file, key: f.key, name: f.file.name })));
}

/** Opens the system picker; resolves once the choice is queued (or cancelled). */
function pick(dir: boolean): Promise<File[]> {
  return new Promise((resolve) => {
    const input = document.createElement("input");
    input.type = "file";
    input.multiple = true;
    if (dir) input.webkitdirectory = true;
    input.addEventListener("change", () => resolve([...(input.files ?? [])]), { once: true });
    input.addEventListener("cancel", () => resolve([]), { once: true });
    input.click();
  });
}

export async function pickFiles(envId: string, bucketId: string, prefix = ""): Promise<void> {
  uploadFiles(envId, bucketId, (await pick(false)).map((file) => ({ file, key: uploadKey(prefix, { name: file.name }) })));
}

export async function pickFolder(envId: string, bucketId: string, prefix = ""): Promise<void> {
  uploadFiles(envId, bucketId, (await pick(true)).map((file) => ({ file, key: uploadKey(prefix, file) })));
}

// ---- drops ----

type Entry = FileSystemEntry;
const isDir = (e: Entry): e is FileSystemDirectoryEntry => e.isDirectory;
const isFile = (e: Entry): e is FileSystemFileEntry => e.isFile;

/** All entries of a directory: readEntries returns them in batches until an empty one. */
async function readAll(dir: FileSystemDirectoryEntry): Promise<Entry[]> {
  const reader = dir.createReader();
  const out: Entry[] = [];
  for (;;) {
    const batch = await new Promise<Entry[]>((res, rej) => reader.readEntries(res, rej));
    if (!batch.length) return out;
    out.push(...batch);
  }
}

async function walk(e: Entry, path: string, out: { file: File; rel: string }[]) {
  if (isFile(e)) out.push({ file: await new Promise<File>((res, rej) => e.file(res, rej)), rel: path + e.name });
  else if (isDir(e)) for (const c of await readAll(e)) await walk(c, `${path}${e.name}/`, out);
}

/** Files of a drop, folders walked recursively; each keeps its path relative to what was dropped. */
export async function filesFromDrop(dt: DataTransfer): Promise<{ file: File; rel: string }[]> {
  // Entries must be taken synchronously, before the first await (the DataTransfer empties after the event).
  const entries = [...dt.items].filter((i) => i.kind === "file").map((i) => i.webkitGetAsEntry?.() ?? null);
  const plain = [...dt.files];
  if (!entries.some(Boolean)) return plain.map((file) => ({ file, rel: file.name }));
  const out: { file: File; rel: string }[] = [];
  for (const e of entries) if (e) await walk(e, "", out);
  return out;
}

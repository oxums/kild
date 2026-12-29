// Uploads of source maps, outside React: they go on when another tab or page is
// opened. One file after the other, as the server wants it, and one row for each
// deployment, however many folders are dropped.
import { useSyncExternalStore } from "react";
import { ApiError } from "@/api/api";
import { queryClient } from "@/app/queryClient";
import { fromEntry } from "@/lib/pack";
import { toast } from "@/ui/toast";
import { issuesApi } from "./api";
import { ik } from "./queries";
import { isMapFile, mapPath } from "./sdk";

export interface MapFile {
  path: string;
  file: Blob;
}
export interface Upload {
  /** Files are looked for in a folder, or sent. */
  busy: boolean;
  done: number;
  of: number;
  failed?: { what: string; error: unknown };
}
interface Job {
  queue: MapFile[];
  reading: number;
  running: boolean;
  done: number;
  of: number;
  bad: { path: string; error: unknown }[];
}

/** What is wrong with one file only; anything else would go wrong with the next one too. */
const OWN_FAULT = new Set(["not_a_source_map", "source_map_too_large"]);
/** How often one is sent again when others upload too (429). */
const TRIES = 4;

const jobs = new Map<string, Job>();
const shown = new Map<string, Upload>();
const listeners = new Set<() => void>();
const sub = (f: () => void) => {
  listeners.add(f);
  return () => void listeners.delete(f);
};
export const useUpload = (deployment: string) => useSyncExternalStore(sub, () => shown.get(deployment));

function show(deployment: string, u: Upload | undefined) {
  if (u) shown.set(deployment, u);
  else shown.delete(deployment);
  for (const f of listeners) f();
}
const progress = (j: Job): Upload => ({ busy: true, done: j.done, of: j.of });

async function sendOne(deployment: string, it: MapFile) {
  for (let n = 1; ; n++)
    try {
      return await issuesApi.uploadSourceMap(deployment, it.path, it.file);
    } catch (e) {
      if (!(e instanceof ApiError) || e.status !== 429 || n === TRIES) throw e;
      await new Promise((r) => setTimeout(r, (e.retryAfter ?? 5) * 1000));
    }
}

/** read: the files, or a promise of them while a dropped folder is read. */
export async function sendMaps(projectId: string | undefined, deployment: string, read: MapFile[] | Promise<MapFile[]>) {
  const j = jobs.get(deployment) ?? { queue: [], reading: 0, running: false, done: 0, of: 0, bad: [] };
  jobs.set(deployment, j);
  j.reading++;
  show(deployment, progress(j));
  try {
    const list = await read;
    if (!list.length) toast({ title: "No source maps in there", description: "They are the .js.map files your build writes. Turn them on in your build, and drop the folder it writes to.", tone: "danger" });
    j.queue.push(...list);
    j.of += list.length;
  } catch {
    toast({ title: "The files could not be read", description: "They were moved, deleted or locked while they were read. Drop them again.", tone: "danger" });
  }
  j.reading--;
  if (j.running) return show(deployment, progress(j)); // the one that runs takes these too
  j.running = true;
  while (j.queue.length) {
    show(deployment, progress(j));
    const it = j.queue.shift()!;
    try {
      await sendOne(deployment, it);
      j.done++;
    } catch (error) {
      j.bad.push({ path: it.path, error });
      if (!OWN_FAULT.has((error as ApiError).code ?? "")) j.queue.length = 0;
    }
  }
  j.running = false;
  if (j.reading) return show(deployment, progress(j)); // another folder comes
  jobs.delete(deployment);
  const left = j.of - j.done;
  show(deployment, left ? { busy: false, done: j.done, of: j.of, failed: { what: left === 1 ? j.bad[0]!.path : `${left} of ${j.of} were not uploaded`, error: j.bad[0]!.error } } : undefined);
  if (projectId) void queryClient.invalidateQueries({ queryKey: ik.maps(projectId, deployment) });
  if (j.done) toast({ title: j.done === 1 ? "The source map is uploaded" : `${j.done} source maps are uploaded`, description: "Errors from now on show your code.", tone: "success" });
}

/** The source maps in what was dropped. The list is empty after the first await, so it is read at once. */
export async function droppedMaps(data: DataTransfer): Promise<MapFile[]> {
  const entries = [...data.items].flatMap((i) => i.webkitGetAsEntry() ?? []);
  const out: MapFile[] = [];
  for (const entry of entries) {
    if (entry.isDirectory) {
      const { name, files } = await fromEntry(entry as FileSystemDirectoryEntry, ["node_modules", ".git"]);
      out.push(...files.filter((f) => isMapFile(f.path)).map((f) => ({ path: mapPath(name, f.path), file: f.file })));
    } else if (isMapFile(entry.name)) out.push({ path: mapPath("", entry.name), file: await new Promise<File>((ok, no) => (entry as FileSystemFileEntry).file(ok, no)) });
  }
  return out;
}

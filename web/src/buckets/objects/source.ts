// The object tree's data side, tested on its own (source.test.ts): one folder's
// listing (prefix + delimiter "/", every page) as tree rows, and which loaded
// folders to re-list after objects change.
import type { TreeItem } from "@/files/tree/FileTree";
import { parentOf, toRows, type Row } from "../logic";
import type { ObjectPage } from "../types";

export type ListPage = (q: { prefix: string; after?: string; limit: number }) => Promise<ObjectPage>;

/**
 * Every entry directly under `dir`, page by page (`pageSize` each, the
 * server's cursor in between) until the last page or `signal` aborts.
 * The folder's own "dir/" marker isn't a row, and names that would be empty
 * ("a//b" makes a folder "a//") are skipped: a tree path can't hold them.
 */
export async function listFolder(list: ListPage, dir: string, pageSize: number, signal?: AbortSignal): Promise<TreeItem<Row>[]> {
  const folders: string[] = [];
  const objects: ObjectPage["objects"] = [];
  let after: string | undefined;
  do {
    const p = await list({ prefix: dir, after, limit: pageSize });
    if (signal?.aborted) return [];
    folders.push(...p.folders);
    objects.push(...p.objects);
    if (p.next && p.next === after) throw new Error(`The listing of ${dir || "the bucket root"} repeated a page; refresh to try again.`);
    after = p.next;
  } while (after);
  return toRows(dir, folders, objects)
    .filter((r) => r.name && !(r.kind === "object" && r.key.endsWith("/")))
    .map((r) => ({ path: r.key, name: r.name, isDir: r.kind === "folder", data: r }));
}

/**
 * The folders to re-list after `keys` changed: each key's folder, or the
 * nearest one above it the tree knows (`known`; the root always is), since a
 * new nested key may sit in folders that aren't rows yet.
 */
export function reloadTargets(keys: readonly string[], known: (dir: string) => boolean): string[] {
  const out = new Set<string>();
  for (const k of keys) {
    let d = parentOf(k);
    while (d && !known(d)) d = parentOf(d);
    out.add(d);
  }
  return [...out];
}

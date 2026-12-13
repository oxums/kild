// File operations shared by the browser's rows, menus, toolbar and keys.
// Files change at once (nothing is staged), so every destructive one confirms
// first; folders with contents need their name typed (GitHub's pattern).
import { copy, errorText } from "@/panel/ops";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { files } from "./api";
import { fileSetting } from "./config";
import { baseName, codeOf, isExists, join } from "./logic";
import type { FileEntry, FileTarget } from "./types";
import { recent, refreshFiles } from "./uploads";

export interface Ctx {
  id: string;
  replica?: number;
  target?: FileTarget;
}

const fail = (title: string, e: unknown) => void toast({ tone: "danger", title, description: errorText(e) });

/** What writing here risks, said before a write the user confirms; "" when nothing. */
export function writeRisk(t: FileTarget | undefined, path: string, persistent: boolean): string {
  if (!t) return "";
  if (t.database) return ` These are ${t.name}'s database files: changing them while it runs can corrupt it. Stop it or take a snapshot first.`;
  if (t.ephemeral && !persistent) return ` ${path} isn't on a volume, so the next deploy resets it anyway.`;
  return "";
}

export async function removeEntries(c: Ctx, entries: FileEntry[]): Promise<boolean> {
  if (!entries.length) return false;
  const folders = entries.filter((e) => e.isDir);
  const one = entries.length === 1 ? entries[0]! : null;
  const typed = folders.length > 0 || entries.length > fileSetting("ui.files.typed_delete_threshold");
  const what = one ? `“${one.name}”${one.isDir ? " and everything in it" : ""}` : `${entries.length} items${folders.length ? `, including ${folders.length} ${folders.length === 1 ? "folder" : "folders"} with everything in them` : ""}`;
  const ok = await confirm({
    title: one ? `Delete ${one.isDir ? "folder " : ""}“${one.name}”?` : `Delete ${entries.length} items?`,
    body: `${what} ${one && !one.isDir ? "is" : "are"} deleted from ${c.target?.name ?? "the filesystem"} right away. There's no trash, so this can't be undone.${writeRisk(c.target, one?.path ?? "", entries.every((e) => e.persistent))}`,
    confirmLabel: "Delete",
    danger: true,
    typeToConfirm: typed ? (one ? one.name : `delete ${entries.length} items`) : undefined,
  });
  if (!ok) return false;
  let n = 0;
  try {
    for (const e of entries) {
      await files.remove(c.id, e.path, e.isDir, c.replica);
      n++;
    }
    toast({ title: one ? `Deleted ${one.name}` : `Deleted ${n} items` });
    return true;
  } catch (e) {
    fail(n ? `Deleted ${n} of ${entries.length}, then stopped` : "Couldn't delete", e);
    return false;
  } finally {
    void refreshFiles(c.id);
  }
}

/** Renames in place, or moves to a full path. Asks before replacing. Resolves to an error message, or undefined. */
export async function renameEntry(c: Ctx, e: FileEntry, to: string): Promise<string | undefined> {
  if (to === e.path) return;
  try {
    await files.rename(c.id, e.path, to, false, c.replica);
  } catch (err) {
    if (!isExists(err)) return errorText(err);
    const ok = await confirm({ title: `Replace “${baseName(to)}”?`, body: `${to} already exists. Replacing it deletes what's there now; this can't be undone.`, confirmLabel: "Replace", danger: true });
    if (!ok) return "Not renamed: pick another name.";
    try {
      await files.rename(c.id, e.path, to, true, c.replica);
    } catch (err2) {
      return errorText(err2);
    }
  }
  recent.set(to, Date.now());
  void refreshFiles(c.id);
}

export async function makeFolder(c: Ctx, dir: string, name: string): Promise<string | undefined> {
  const p = join(dir, name);
  try {
    await files.mkdir(c.id, p, name.includes("/"), c.replica);
    recent.set(p, Date.now());
    void refreshFiles(c.id);
  } catch (e) {
    return codeOf(e) === "exists" ? `“${name}” already exists here. Pick another name.` : errorText(e);
  }
}

/** A new, empty file; resolves to its entry (to open it in the editor) or an error message. */
export async function makeFile(c: Ctx, dir: string, name: string): Promise<FileEntry | string> {
  const p = join(dir, name);
  try {
    const e = await files.put(c.id, p, new Blob([]), {}, c.replica);
    recent.set(p, Date.now());
    void refreshFiles(c.id);
    return e;
  } catch (e) {
    return isExists(e) ? `“${name}” already exists here. Pick another name.` : errorText(e);
  }
}

export async function chmodEntry(c: Ctx, e: FileEntry, mode: number): Promise<string | undefined> {
  try {
    await files.chmod(c.id, e.path, mode, c.replica);
    void refreshFiles(c.id);
    toast({ title: `Permissions of ${e.name} set to ${mode.toString(8).padStart(3, "0")}`, tone: "success" });
  } catch (err) {
    return errorText(err);
  }
}

export async function download(c: Ctx, e: FileEntry) {
  try {
    await files.download(c.id, e.path, c.replica);
    if (e.isDir) toast({ title: `Packing ${e.name} as ${e.name}.tar.gz`, description: "The download starts as the archive streams. Very big folders stop at files.archive_max_bytes." });
  } catch (err) {
    fail(`Couldn't download ${e.name}`, err);
  }
}

export const copyPath = (p: string) => copy(p, "path");

// Listing entries as tree rows (tested in logic.test.ts).
import { ago, bytes } from "@/lib/format";
import { clean } from "./logic";
import type { TreeDecoration } from "./tree/FileTree";
import type { TreeItem } from "./tree/model";
import type { FileEntry } from "./types";

/** A listing entry as a tree row, its path relative to the browser's root folder. */
export function toItem(root: string, e: FileEntry): TreeItem<FileEntry> {
  const rel = clean(e.path).slice(clean(root).length).replace(/^\//, "");
  return { path: e.isDir ? `${rel}/` : rel, name: e.name, isDir: e.isDir, data: e };
}

/** The row's trailing text: badges, then size and age (the tree has one lane, so the columns become parts). */
export function decorationOf(e: FileEntry): TreeDecoration {
  const badges = [e.mount === "volume" && "volume", e.mount === "file" && "mount", e.sealed && "sealed", e.special && "special"].filter(Boolean) as string[];
  const meta = [e.isDir ? "" : bytes(e.size, 1), ago(e.modifiedMs)].filter(Boolean).join(" · ");
  const color = (b: string) => (b === "sealed" ? "var(--color-warning)" : b === "special" ? "var(--color-fg-faint)" : "var(--color-accent)");
  // No-break spaces: each part is its own flex item, where a plain space at the edge is dropped.
  const parts = [...badges.map((b) => ({ text: b, color: color(b) })), { text: meta, color: "var(--color-fg-subtle)" }].flatMap((p, i) => (i ? [{ text: "\u00a0·\u00a0", color: "var(--color-fg-faint)" }, p] : [p]));
  return {
    text: [...badges, meta].join(" · "),
    title: `${e.modeText} · uid ${e.uid} gid ${e.gid} · ${new Date(e.modifiedMs).toLocaleString()}${e.isLink ? ` · → ${e.linkTarget}` : ""}${e.persistent ? " · survives redeploys" : ""}`,
    parts,
  };
}


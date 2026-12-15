// The attachment tabs under a service card (docs/18-ui-design.md "Volume
// attachment", D46): one row per attached volume in mount order, then mounted
// files (P2), collapsing past ui.canvas.attach.max_tabs rows into one "+N"
// row. The card's height comes from this list, which arrives with the
// resource, never from loaded data, so nothing moves when usage loads.
import type { EnvironmentView, FileView, Resource, Volume } from "@/api/types";
import { bytes } from "@/lib/format";

/** "more": the rows past the limit, folded into one; `files` counts the mounted files among them (all files: "+N files"). */
export type AttachRow = { kind: "volume"; volume: Volume } | { kind: "file"; file: FileView } | { kind: "more"; count: number; files?: number };

/** Volumes first, then mounted files (D46); past maxTabs the rest fold into one "+N" row. `files` may be a bare count (no file rows). */
export function attachRows(volumes: readonly Volume[], files: readonly FileView[] | number, maxTabs: number): AttachRow[] {
  const list = typeof files === "number" ? [] : files;
  const rows: AttachRow[] = [...volumes.map((volume): AttachRow => ({ kind: "volume", volume })), ...list.map((file): AttachRow => ({ kind: "file", file }))];
  const total = volumes.length + (typeof files === "number" ? files : files.length);
  if (total <= maxTabs) return rows;
  const keep = Math.max(0, maxTabs - 1);
  const folded = total - keep;
  const fileCount = typeof files === "number" ? files : list.length;
  const foldedFiles = Math.min(folded, fileCount);
  return [...rows.slice(0, keep), { kind: "more", count: folded, ...(foldedFiles && { files: foldedFiles }) }];
}

/** The "+N" row's label: "+2 files" when only files are folded, else "+3 more". */
export const moreLabel = (row: { count: number; files?: number }) => (row.files === row.count ? `+${row.count} ${row.count === 1 ? "file" : "files"}` : `+${row.count} more`);

/** The whole node's height: the card plus one row per tab. */
export const nodeHeight = (cardH: number, tabH: number, rows: number) => cardH + rows * tabH;

/** A volume as its panel shows it: attached (with its service) or standalone (a card of kind volume). */
export function volumeIn(v: EnvironmentView | undefined, id: string): { volume: Volume; owner?: Resource } | undefined {
  for (const r of v?.resources ?? []) {
    const volume = r.volumes.find((x) => x.id === id);
    if (volume) return { volume, owner: r };
  }
  const r = v?.resources.find((x) => x.id === id);
  if (r?.kind !== "volume") return undefined;
  return { volume: { id: r.id, name: r.name, usedBytes: r.usedBytes ?? 0, usage: r.usage, sizeBytes: r.sizeBytes ?? 0, mountPath: "", ...(r.sizeGroup && { sizeGroup: r.sizeGroup }) } };
}

/** A mount path not used yet in the service: the default, then default-2, default-3… */
export function freeMountPath(taken: readonly string[], base: string): string {
  const used = new Set(taken);
  if (!used.has(base)) return base;
  for (let i = 2; ; i++) if (!used.has(`${base}-${i}`)) return `${base}-${i}`;
}

/** "/data/" → "/data": how a typed mount path is stored. */
export const cleanMountPath = (p: string) => p.trim().replace(/\/+$/, "") || "/";

/** Why a mount path can't be used in a service (`taken`: its other mounts), or undefined. */
export function mountPathError(path: string, taken: readonly string[], service: string): string | undefined {
  const p = cleanMountPath(path);
  if (!p.startsWith("/")) return "Start the path with /, e.g. /data";
  if (p === "/") return "A volume can't be mounted at /: it would hide the whole filesystem";
  if (p.split("/").includes("..")) return "Use a path without “..”";
  if (/\s/.test(p)) return "Use a path without spaces";
  if (taken.includes(p)) return `${service} already mounts a volume at ${p}`;
}

/** A volume's usage bar: in a size group the group's numbers (its volumes share one max), else its own. pct is 0..1; state is the volume's own (absent: measured). */
export function volumeUsage(volume: Pick<Volume, "usedBytes" | "sizeBytes" | "sizeGroup" | "usage">, groups: readonly { id: string; usedBytes: number; maxBytes: number }[] | undefined) {
  const g = volume.sizeGroup ? groups?.find((x) => x.id === volume.sizeGroup) : undefined;
  const used = g ? g.usedBytes : volume.usedBytes;
  const limit = g ? g.maxBytes : volume.sizeBytes;
  return { used, limit, pct: limit ? Math.min(1, used / limit) : 0, grouped: !!g, state: volume.usage ?? "measured" };
}

/**
 * A volume's usage line: `used` bright, then `rest` dimmed. `228mb/3gb`, `228mb · media` in a size group,
 * `not deployed · 10gb` before its first deployment (the limit it will get), and `used: null` while it is
 * being measured (a skeleton stands in: never a made-up number). `label` reads the line out.
 */
export function usageLine(volume: Pick<Volume, "usedBytes" | "sizeBytes" | "usage">, group?: string): { used: string | null; rest: string; label: string } {
  const size = bytes(volume.sizeBytes);
  const of = group ? ` · ${group}` : `/${size}`;
  const where = group ? `in size group ${group}` : `${size} limit`;
  if (volume.usage === "notDeployed") return { used: "not deployed", rest: group ? of : ` · ${size}`, label: `not deployed yet, ${where}` };
  if (volume.usage === "unknown") return { used: null, rest: of, label: `measuring usage, ${where}` };
  const used = bytes(volume.usedBytes);
  return { used, rest: of, label: group ? `${used} used, in size group ${group}` : `${used} of ${size} used` };
}

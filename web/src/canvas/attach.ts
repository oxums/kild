// The attachment tabs under a service card (docs/18-ui-design.md "Volume
// attachment", D46): one row per attached volume in mount order, then mounted
// files (P2), collapsing past ui.canvas.attach.max_tabs rows into one "+N"
// row. The card's height comes from this list, which arrives with the
// resource, never from loaded data, so nothing moves when usage loads.
import type { EnvironmentView, Resource, Volume } from "@/api/types";

export type AttachRow = { kind: "volume"; volume: Volume } | { kind: "more"; count: number };

export function attachRows(volumes: readonly Volume[], files: number, maxTabs: number): AttachRow[] {
  const rows: AttachRow[] = volumes.map((volume) => ({ kind: "volume", volume }));
  // shortcut: file tabs arrive in P2; they slot in after the volumes and only count towards "+N" for now.
  const total = rows.length + files;
  if (total <= maxTabs) return rows;
  const keep = Math.max(0, maxTabs - 1);
  return [...rows.slice(0, keep), { kind: "more", count: total - keep }];
}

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
  return { volume: { id: r.id, name: r.name, usedBytes: r.usedBytes ?? 0, sizeBytes: r.sizeBytes ?? 0, mountPath: "", ...(r.sizeGroup && { sizeGroup: r.sizeGroup }) } };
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

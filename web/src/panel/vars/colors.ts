// Colours of references: a reference to another service takes that service's
// brand colour (the one its wires use on the canvas), so the same thing reads
// the same everywhere.
import type { CatalogResource } from "@/api/types";
import { brandColor } from "@/canvas/brand";
import type { Analyzed } from "./refs";

export const TONE = {
  shared: "var(--color-accent)",
  own: "var(--color-building)",
  fn: "var(--color-net-out)",
  problem: "var(--color-danger)",
} as const;

// In render pass `color` from useBrandColors, so a list follows theme and logo changes.
export const resourceColor = (r: CatalogResource, color = brandColor) => color(r.icon, r.name);

export function refColor(a: Analyzed, selfId: string, color = brandColor): string {
  if (a.problem) return TONE.problem;
  if (a.token.kind === "fn") return TONE.fn;
  if (a.target?.shared) return TONE.shared;
  if (a.target?.resource && a.target.resource.id !== selfId) return resourceColor(a.target.resource, color);
  return TONE.own;
}

/** A translucent wash of a colour for chip backgrounds. */
export const wash = (c: string, pct = 16) => `color-mix(in oklab, ${c} ${pct}%, transparent)`;

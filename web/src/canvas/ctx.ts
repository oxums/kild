// Per-canvas React context and tiny per-node query slices. Each hook selects
// one primitive from the qk.env cache, so a node re-renders only when its own
// slice changes (React Query compares select results structurally).
import { useQuery } from "@tanstack/react-query";
import { createContext, useContext } from "react";
import { envQuery } from "@/api/queries";
import type { EnvironmentView, ID, Resource } from "@/api/types";
import { useSetting } from "@/settings/store";
import { NEUTRAL, useBrandColor } from "./brand";
import { colorOf, useGroup } from "./groups";

export const CanvasEnv = createContext<ID>("");
export const useCanvasEnv = () => useContext(CanvasEnv);

// Every card and both ends of every wire select from the same cache entry on
// each live patch; index it once per view object so each select is O(1),
// not a scan (hundreds of subscribers × hundreds of resources otherwise).
const byIdIndex = new WeakMap<EnvironmentView, Map<ID, Resource>>();
const stagedIndex = new WeakMap<EnvironmentView, Set<ID>>();

export function resourceIn(v: EnvironmentView, id: ID): Resource | undefined {
  let m = byIdIndex.get(v);
  if (!m) byIdIndex.set(v, (m = new Map(v.resources.map((r) => [r.id, r]))));
  return m.get(id);
}

function stagedIn(v: EnvironmentView): Set<ID> {
  let s = stagedIndex.get(v);
  if (!s) stagedIndex.set(v, (s = new Set(v.changeset?.changes.map((c) => c.resourceId) ?? [])));
  return s;
}

/** One resource's slice for a canvas card (indexed; re-renders only when that resource changes). */
export function useCanvasResource(envId: ID, id: ID): Resource | undefined {
  return useQuery({ ...envQuery(envId), select: (v: EnvironmentView) => resourceIn(v, id) }).data;
}

/** True when the resource has staged (not yet deployed) changes. */
export function useIsStaged(envId: ID, id: ID): boolean {
  return useQuery({ ...envQuery(envId), select: (v: EnvironmentView) => stagedIn(v).has(id) }).data ?? false;
}

/** The colour a resource gives its wires: its brand colour, or NEUTRAL in colour_mode "neutral". */
export function useResourceColor(envId: ID, id: ID): string {
  const r = useQuery({
    ...envQuery(envId),
    select: (v: EnvironmentView) => {
      const x = resourceIn(v, id);
      return x && { icon: x.icon, name: x.name };
    },
  }).data;
  const color = useBrandColor(r?.icon, r?.name ?? "");
  const mode = useSetting("ui.canvas.wire.colour_mode");
  const group = useGroup(envId, id).data; // the end of a wire at a closed group
  if (group && mode !== "neutral") return colorOf(group);
  return mode === "neutral" || !r ? NEUTRAL : color;
}

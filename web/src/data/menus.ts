// The Data entries the canvas adds to a database node's context menu (D32):
// Open data and Query first, then Pooling and Extensions for Postgres, and
// what its upgrade needs next (the first opening reads that, then redraws). Every
// entry is also in the palette and the panel's Data tab.
import { actionItem } from "@/actions/registry";
import { qk } from "@/api/queries";
import type { EnvironmentView } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { refreshContextMenu } from "@/ui/context-menu";
import type { MenuEntry } from "@/ui/menu-types";
import { availabilityMenu } from "./ha/menus";
import { guessEngine } from "./logic";
import { canGoBack } from "./upgrade-logic";
import { cachedUpgrade, freshenUpgrade } from "./upgrade-ops";

/** Entries for canvas id `id` (followed by a separator); empty unless it's a database. */
export function dataMenu(envId: string, id: string): MenuEntry[] {
  const r = queryClient.getQueryData<EnvironmentView>(qk.env(envId))?.resources.find((x) => x.id === id);
  if (r?.kind !== "database") return [];
  const t = { targets: [id], envId };
  const pg = guessEngine(r) === "postgres";
  if (pg && r.status) void freshenUpgrade(id)?.then(refreshContextMenu);
  return [
    actionItem("data.open", t, "Open data"),
    actionItem("data.query", t, "Query…"),
    ...(pg ? [...availabilityMenu(envId, r), actionItem("data.pooling", t, "Pooling…"), actionItem("data.extensions", t, "Extensions…"), actionItem("data.upgrade", t), ...(canGoBack(cachedUpgrade(id)) ? [actionItem("data.upgrade_back", t)] : [])] : []),
    { kind: "separator" },
  ];
}
